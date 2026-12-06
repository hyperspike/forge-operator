/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// conditionSigningReady reports whether spec.signing has been applied.
const conditionSigningReady = "SigningReady"

// reasonSigningKeyInvalid is SigningReady's reason while the key spec.signing
// names can't be used.
const reasonSigningKeyInvalid = "SigningKeyInvalid"

const (
	signingFormatSSH     = "ssh"
	signingFormatOpenPGP = "openpgp"
	// signingSection is the app.ini section the signing settings are in.
	signingSection = "repository.signing"
	// signingVolume mounts the <gitea>-signing Secret at signingMountPath.
	signingVolume    = "signing"
	signingMountPath = "/etc/forge/signing"
	// signingKeyFile holds the private key in the <gitea>-signing Secret,
	// and signingPubFile the SSH public key next to it, which the forges
	// take as SIGNING_KEY. ssh-keygen, given the public key's path, signs
	// with the private key of the same name without .pub.
	signingKeyFile = "key"
	signingPubFile = "key.pub"
	// signingGnupgHome is the OpenPGP keyring, on the data volume. gpg
	// creates a home directory only when its name ends in .gnupg, and
	// init-dirs creates its parent.
	signingGnupgHome = "/data/git/.gnupg"
	// importSigningContainer imports an OpenPGP key into signingGnupgHome
	// with the forge image's gpg, as the forge signs with that gpg.
	importSigningContainer = "import-signing-key"
	// signingSourceKey and signingFormatKey annotate the <gitea>-signing
	// Secret with where its key came from (signingGenerated, or the
	// referenced Secret and key) and its format, so a change of either
	// replaces the key.
	signingSourceKey = "hyperspike.io/signing-source"
	signingFormatKey = "hyperspike.io/signing-format"
	signingGenerated = "generated"
)

// minGiteaSSHSigning is the first Gitea release with SIGNING_FORMAT.
var minGiteaSSHSigning = forgeVersion{1, 25, 0}

// signingOwnedKeys are the [repository.signing] keys spec.signing sets.
// Gitea reads the format from SIGNING_FORMAT, Forgejo from FORMAT.
var signingOwnedKeys = []string{"SIGNING_KEY", "SIGNING_NAME", "SIGNING_EMAIL", "SIGNING_FORMAT", "FORMAT"}

func signingSecretName(gitea *hyperv1.Forge) string {
	return gitea.Name + "-signing"
}

// signingFormat is spec.signing's format, ssh when unset.
func signingFormat(spec *hyperv1.SigningSpec) string {
	if spec.Format == "" {
		return signingFormatSSH
	}
	return spec.Format
}

// signingKey is the key the forge pod signs with, as kept in the
// <gitea>-signing Secret.
type signingKey struct {
	format string
	// data is the Secret's data: signingKeyFile, and for SSH signingPubFile.
	data map[string][]byte
	// keyID is SIGNING_KEY: the public key's path for SSH, the key's
	// fingerprint for OpenPGP.
	keyID string
	// name and email are the forge's committer identity.
	name, email string
}

// parsedKey is what parseSigningKey reads from a private key.
type parsedKey struct {
	data  map[string][]byte
	keyID string
	// name and email are the OpenPGP key's primary user ID, if it has one.
	name, email string
}

// parseSigningKey checks that private is a key of format the forge can sign
// with: unencrypted and able to sign. Errors wrap errUserInput.
func parseSigningKey(format string, private []byte) (parsedKey, error) {
	if format == signingFormatOpenPGP {
		return parseOpenPGPKey(private)
	}
	raw, err := ssh.ParseRawPrivateKey(private)
	if _, ok := errors.AsType[*ssh.PassphraseMissingError](err); ok {
		return parsedKey{}, fmt.Errorf("%w: the SSH key has a passphrase", errUserInput)
	}
	if err != nil {
		return parsedKey{}, fmt.Errorf("%w: not an OpenSSH private key: %v", errUserInput, err)
	}
	signer, err := ssh.NewSignerFromKey(raw)
	if err != nil {
		return parsedKey{}, fmt.Errorf("%w: unusable SSH key: %v", errUserInput, err)
	}
	return parsedKey{
		data: map[string][]byte{
			signingKeyFile: withNewline(private),
			signingPubFile: ssh.MarshalAuthorizedKey(signer.PublicKey()),
		},
		keyID: signingMountPath + "/" + signingPubFile,
	}, nil
}

func parseOpenPGPKey(private []byte) (parsedKey, error) {
	keys, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(private))
	if err != nil {
		return parsedKey{}, fmt.Errorf("%w: not an armored OpenPGP key: %v", errUserInput, err)
	}
	if len(keys) != 1 {
		return parsedKey{}, fmt.Errorf("%w: want one OpenPGP key, found %d", errUserInput, len(keys))
	}
	e := keys[0]
	if e.PrivateKey == nil {
		return parsedKey{}, fmt.Errorf("%w: the OpenPGP key is a public key", errUserInput)
	}
	sk, ok := e.SigningKey(time.Now())
	if !ok || sk.PrivateKey == nil {
		return parsedKey{}, fmt.Errorf("%w: the OpenPGP key has no valid signing key", errUserInput)
	}
	if sk.PrivateKey.Encrypted {
		return parsedKey{}, fmt.Errorf("%w: the OpenPGP key has a passphrase", errUserInput)
	}
	p := parsedKey{
		data:  map[string][]byte{signingKeyFile: withNewline(private)},
		keyID: fmt.Sprintf("%X", e.PrimaryKey.Fingerprint),
	}
	if id := e.PrimaryIdentity(); id != nil && id.UserId != nil {
		p.name, p.email = id.UserId.Name, id.UserId.Email
	}
	return p, nil
}

func withNewline(b []byte) []byte {
	if len(b) > 0 && b[len(b)-1] != '\n' {
		return append(bytes.Clone(b), '\n')
	}
	return b
}

// openPGPUserIDChars can't be in an OpenPGP user ID's name or email:
// go-crypto, like gpg, refuses them, as they delimit its parts.
const openPGPUserIDChars = "()<>\x00"

// generateSigningKey makes an Ed25519 key of format, an OpenPGP one with
// name and email as its user ID. A name or email an OpenPGP user ID can't
// hold is an error wrapping errUserInput.
func generateSigningKey(format, name, email string) ([]byte, error) {
	if format == signingFormatOpenPGP {
		if strings.ContainsAny(name, openPGPUserIDChars) || strings.ContainsAny(email, openPGPUserIDChars) {
			return nil, fmt.Errorf("%w: an OpenPGP user ID can't have ( ) < > in its name or email: %q <%s>",
				errUserInput, name, email)
		}
		e, err := openpgp.NewEntity(name, "", email, &packet.Config{
			Algorithm: packet.PubKeyAlgoEdDSA,
			Curve:     packet.Curve25519,
		})
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		w, err := armor.Encode(&buf, openpgp.PrivateKeyType, nil)
		if err != nil {
			return nil, err
		}
		if err := e.SerializePrivate(w, nil); err != nil {
			return nil, err
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		buf.WriteByte('\n')
		return buf.Bytes(), nil
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, email)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(block), nil
}

// signingIdentity is the name and email the forge commits as: spec.signing's,
// else the key's user ID, else the forge's name and noreply@ its host.
func signingIdentity(gitea *hyperv1.Forge, keyName, keyEmail string) (name, email string) {
	spec := gitea.Spec.Signing
	name, email = spec.Name, spec.Email
	if name == "" {
		name = keyName
	}
	if name == "" {
		name = "Gitea"
		if isForgejo(forgeImage(gitea)) {
			name = "Forgejo"
		}
	}
	if email == "" {
		email = keyEmail
	}
	if email == "" {
		email = "noreply@" + externalHost(gitea)
	}
	return name, email
}

// signingSourceFor names where spec.signing's key comes from, as the
// <gitea>-signing Secret's signingSourceKey annotation records it.
func signingSourceFor(spec *hyperv1.SigningSpec) string {
	if spec.SecretRef == nil {
		return signingGenerated
	}
	return "secret:" + spec.SecretRef.Name + "/" + spec.SecretRef.Key
}

// signingSupported returns a user error when the forge can't sign in
// format: Gitea reads SIGNING_FORMAT from 1.25. An image whose release
// can't be told is assumed to support it.
func signingSupported(gitea *hyperv1.Forge, format string) error {
	if format != signingFormatSSH || isForgejo(forgeImage(gitea)) {
		return nil
	}
	if v, ok := imageVersion(forgeImage(gitea)); ok && v.less(minGiteaSSHSigning) {
		return fmt.Errorf("%w: SSH signing needs Gitea %s or later, the image is %s; use format openpgp",
			errUserInput, minGiteaSSHSigning, v)
	}
	return nil
}

// signing returns the key the forge pod signs with, writing it to the
// <gitea>-signing Secret, and records the SigningReady condition. With no
// secretRef the key is generated once and kept. It returns nil without
// spec.signing, or when no key can be used yet. While the referenced key
// or the identity can't be used, the key the Secret already holds in the
// same format is kept, so the pod goes on signing with it. A forge that
// can't sign in the format at all signs with nothing: the key it has is
// of that format. Other errors are returned.
func (r *ForgeReconciler) signing(ctx context.Context, gitea *hyperv1.Forge) (*signingKey, error) {
	spec := gitea.Spec.Signing
	if spec == nil {
		// The Secret is kept, so turning signing back on keeps a
		// generated key; it goes with the Gitea.
		meta.RemoveStatusCondition(&gitea.Status.Conditions, conditionSigningReady)
		return nil, nil
	}
	format := signingFormat(spec)
	if err := signingSupported(gitea, format); err != nil {
		r.markSigningInvalid(gitea, err)
		return nil, nil
	}

	existing := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: signingSecretName(gitea), Namespace: gitea.Namespace}, existing)
	switch {
	case apierrors.IsNotFound(err):
		existing = nil
	case err != nil:
		return nil, err
	}
	source := signingSourceFor(spec)
	current := existing != nil && existing.Annotations[signingFormatKey] == format &&
		len(existing.Data[signingKeyFile]) > 0

	var private []byte
	switch {
	case spec.SecretRef != nil:
		var v string
		v, err = r.secretValue(ctx, gitea.Namespace, spec.SecretRef)
		private = []byte(v)
	case current && existing.Annotations[signingSourceKey] == signingGenerated:
		private = existing.Data[signingKeyFile]
	default:
		name, email := signingIdentity(gitea, "", "")
		// A user error here is held like an unusable referenced key.
		private, err = generateSigningKey(format, name, email)
	}
	var parsed parsedKey
	if err == nil {
		parsed, err = parseSigningKey(format, private)
	}
	if err == nil {
		name, email := signingIdentity(gitea, parsed.name, parsed.email)
		if err = configValue("spec.signing name", name); err == nil {
			err = configValue("spec.signing email", email)
		}
	}
	if errors.Is(err, errUserInput) {
		r.markSigningInvalid(gitea, err)
		if !current {
			return nil, nil
		}
		// Hold the key the pod signs with.
		held, herr := parseSigningKey(format, existing.Data[signingKeyFile])
		if herr != nil {
			return nil, nil
		}
		// The identity can be the one just rejected, e.g. the key's user ID
		// once a spec.signing name that overrode it is removed; a line break
		// in it would add settings to app.ini.
		name, email := signingIdentity(gitea, held.name, held.email)
		if configValue("name", name) != nil || configValue("email", email) != nil {
			return nil, nil
		}
		return &signingKey{format: format, data: held.data, keyID: held.keyID, name: name, email: email}, nil
	}
	if err != nil {
		return nil, err
	}

	if err := r.upsertSigningSecret(ctx, gitea, parsed.data, source, format); err != nil {
		return nil, err
	}
	name, email := signingIdentity(gitea, parsed.name, parsed.email)
	from := "the generated key"
	if spec.SecretRef != nil {
		from = fmt.Sprintf("the key in secret %q", spec.SecretRef.Name)
	}
	markGitea(gitea, conditionSigningReady, metav1.ConditionTrue, "Configured",
		fmt.Sprintf("signing as %s <%s> with %s (%s)", name, email, from, format))
	return &signingKey{format: format, data: parsed.data, keyID: parsed.keyID, name: name, email: email}, nil
}

func (r *ForgeReconciler) markSigningInvalid(gitea *hyperv1.Forge, err error) {
	msg := err.Error()
	if c := meta.FindStatusCondition(gitea.Status.Conditions, conditionSigningReady); c == nil ||
		c.Status != metav1.ConditionFalse || c.Message != msg {
		r.Recorder.Eventf(gitea, nil, corev1.EventTypeWarning, reasonSigningKeyInvalid, "Configure", "%s", msg)
	}
	markGitea(gitea, conditionSigningReady, metav1.ConditionFalse, reasonSigningKeyInvalid, msg)
}

// upsertSigningSecret writes the key to the <gitea>-signing Secret, which the
// pod mounts, recording where it came from.
func (r *ForgeReconciler) upsertSigningSecret(ctx context.Context, gitea *hyperv1.Forge,
	data map[string][]byte, source, format string) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: signingSecretName(gitea), Namespace: gitea.Namespace}}
	op, err := controllerutil.CreateOrPatch(ctx, r.Client, secret, func() error {
		if secret.Labels == nil {
			secret.Labels = map[string]string{}
		}
		maps.Copy(secret.Labels, labels(gitea.Name))
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		secret.Annotations[signingSourceKey] = source
		secret.Annotations[signingFormatKey] = format
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = data
		return controllerutil.SetControllerReference(gitea, secret, r.Scheme)
	})
	if err != nil {
		return err
	}
	if op != controllerutil.OperationResultNone {
		r.Recorder.Eventf(gitea, secret, corev1.EventTypeNormal, string(op),
			"SigningKey", "Secret %s %s with the %s signing key", secret.Name, op, format)
	}
	return nil
}

// signingSvc renders the [repository.signing] settings for key.
func signingSvc(gitea *hyperv1.Forge, key *signingKey) string {
	lines := []string{
		"SIGNING_KEY=" + key.keyID,
		"SIGNING_NAME=" + key.name,
		"SIGNING_EMAIL=" + key.email,
	}
	if key.format == signingFormatSSH {
		if isForgejo(forgeImage(gitea)) {
			lines = append(lines, "FORMAT=ssh")
		} else {
			lines = append(lines, "SIGNING_FORMAT=ssh")
		}
	}
	return strings.Join(lines, "\n")
}

// addSigning gives the forge pod key. An SSH key is mounted into every
// container: Forgejo reads the public key whenever its settings are loaded,
// which migrate and anvil (the admin, backups, restores) do too. An OpenPGP
// key is imported into a keyring on the data volume before the
// forge starts. It runs before applyRestricted, which sets the import
// container's security context in a rootless pod.
func addSigning(gitea *hyperv1.Forge, pod *corev1.PodSpec, key *signingKey) {
	if key == nil {
		return
	}
	// The forge reads the key as the git user. A rootless pod's fsGroup
	// grants the group; a rootful one has none, so others read it, as
	// root owns the files. ssh-keygen only refuses keys others can read
	// when it owns them.
	mode := int32(0o444)
	if gitea.Spec.Rootless {
		mode = 0o440
	}
	items := []corev1.KeyToPath{{Key: signingKeyFile, Path: signingKeyFile}}
	if key.format == signingFormatSSH {
		items = append(items, corev1.KeyToPath{Key: signingPubFile, Path: signingPubFile})
	}
	pod.Volumes = append(pod.Volumes, corev1.Volume{
		Name: signingVolume,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  signingSecretName(gitea),
			Items:       items,
			DefaultMode: &mode,
		}},
	})
	mount := corev1.VolumeMount{Name: signingVolume, MountPath: signingMountPath, ReadOnly: true}
	forge := containerNamed(pod.Containers, Gitea)
	if key.format == signingFormatSSH {
		for _, list := range [][]corev1.Container{pod.InitContainers, pod.Containers} {
			for i := range list {
				list[i].VolumeMounts = append(list[i].VolumeMounts, mount)
			}
		}
		return
	}
	gnupg := corev1.EnvVar{Name: "GNUPGHOME", Value: signingGnupgHome}
	forge.Env = envUpsert(forge.Env, gnupg)
	imp := corev1.Container{
		Name:  importSigningContainer,
		Env:   env(map[string]string{homeEnv: gitHome, "GNUPGHOME": signingGnupgHome}),
		Image: image(gitea),
		// Importing a key the keyring already has changes nothing, so
		// every start imports it again; a rotated key is added alongside.
		Command:         []string{"gpg", "--batch", "--import", signingMountPath + "/" + signingKeyFile},
		VolumeMounts:    append(volumes(nil), mount),
		SecurityContext: &corev1.SecurityContext{RunAsUser: nonRootID()},
	}
	// After init-dirs gives the data volume to the git user.
	var inits []corev1.Container
	for _, c := range pod.InitContainers {
		if c.Name == migrateContainer {
			inits = append(inits, imp)
		}
		inits = append(inits, c)
	}
	pod.InitContainers = inits
}

// stringData converts Secret data for configHash.
func stringData(data map[string][]byte) map[string]string {
	out := make(map[string]string, len(data))
	for k, v := range data {
		out[k] = string(v)
	}
	return out
}
