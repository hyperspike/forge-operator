/*
Copyright 2026 Dan Molik.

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
	"crypto/sha1" // #nosec G505 -- OpenPGP v4 fingerprints are SHA-1 by definition (RFC 4880 §12.2)
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"golang.org/x/crypto/ssh"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// gitdb signs the commits and tags its API writes make (merges, squashes,
// web edits, cherry-picks, tags) on its nodes, with signing_keys: a
// directory of Ed25519 seeds (file:<dir>) or OpenBao Transit. The routers
// list the public keys (AdminService.ListSigningKeys) from the same
// signing_keys, which is what Hagane serves. See gitdb's
// docs/ops/keys-and-certificates.md, "Commit signing keys".

const (
	// gitdbSigningKeyName is gitdb's instance signing key: its files are
	// <name>.<version>.key, its Transit key is the name.
	gitdbSigningKeyName = "gitdb-signing"
	// gitdbSigningUID is the user ID gitdb certifies its instance key with.
	gitdbSigningUID = "gitdb"

	// The ConfigMap <name>-signing-key-public's keys.
	haganeSigningGPG         = "signing-key.gpg"
	haganeSigningSSH         = "signing-key.pub"
	haganeSigningFingerprint = "fingerprints"

	// gitdbSigningDir is where gitdb's containers find file keys, copied
	// from the Secret at gitdbSigningSrcDir with their creation time.
	gitdbSigningDir    = "/etc/gitdb/signing"
	gitdbSigningSrcDir = "/etc/gitdb/signing-key"
	gitdbSigningBaoDir = "/etc/gitdb/signing-bao"
	gitdbSigningCADir  = "/etc/gitdb/signing-bao-ca"
	// gitdbSharedDir is the NodeSet's sharedSecret, the only Secret a
	// gitdb-operator's node mounts.
	gitdbSharedDir = "/etc/gitdb/shared"

	signingVolDir   = "gitdb-signing"
	signingVolKey   = "gitdb-signing-key"
	signingVolBao   = "gitdb-signing-bao"
	signingVolBaoCA = "gitdb-signing-bao-ca"
	// signingInit copies the file keys, giving each its creation time.
	signingInit = "gitdb-signing-key"

	// The node shared Secret's copies of the Transit token and CA.
	sharedBaoToken = "signing-bao-token" // #nosec G101 -- a Secret key name, not a credential
	sharedBaoCA    = "signing-bao-ca.crt"

	// signingHashAnnotation rolls gitdb's pods when what they sign with
	// changes (a new token).
	signingHashAnnotation = "hyperspike.io/signing-hash"
	// signingKeysAnnotation on the public ConfigMap lists the key versions
	// and fingerprints it holds, so they are certified again only when the
	// keys change.
	signingKeysAnnotation = "hyperspike.io/signing-keys"
	signingSourceFile     = "file"
	signingSourceTransit  = "transit"

	reasonSigningDisabled   = "Disabled"
	reasonNeedsOpenBao      = "NeedsOpenBao"
	reasonTransitMissing    = "TransitKeyMissing"
	reasonTransitUnusable   = "TransitUnavailable"
	reasonSigningConfigured = "Configured"
)

func haganeSigningSecret(h *hyperv1.Hagane) string { return h.Name + "-signing-key" }
func haganeSigningPublic(h *hyperv1.Hagane) string { return h.Name + "-signing-key-public" }

// haganeSigningFormat is spec.signing's format, openpgp when unset.
func haganeSigningFormat(h *hyperv1.Hagane) string {
	if s := h.Spec.Signing; s != nil && s.Format != "" {
		return s.Format
	}
	return signingFormatOpenPGP
}

// gitdbSigner is what gitdb's nodes and routers sign with.
type gitdbSigner struct {
	format string
	// bao is Transit's OpenBao; nil is file keys.
	bao   *hyperv1.HaganeBaoSpec
	token corev1.SecretKeySelector
	// hash is of what the pods read, so a change rolls them.
	hash string
	// held is a Transit that answered before but not now: gitdb keeps it,
	// and SigningReady says what is wrong.
	held bool
	// msg is SigningReady's message once the pods sign.
	msg string
}

// keys is gitdb's signing_keys.
func (s *gitdbSigner) keys() string {
	if s.bao == nil {
		return "file:" + gitdbSigningDir
	}
	v := "transit:" + strings.TrimRight(s.bao.Address, "/")
	if m := s.bao.TransitMount; m != "" {
		v += "#" + m
	}
	return v
}

// nodeSetEnv is the signing env of a gitdb-operator's nodes, which read
// the file keys (ssh only) or Transit's token and CA from the shared Secret.
func (s *gitdbSigner) nodeSetEnv() []corev1.EnvVar {
	if s == nil {
		return nil
	}
	keys := "file:" + gitdbSharedDir
	env := []corev1.EnvVar{{Name: "GITDB_SIGNING_FORMAT", Value: s.format}}
	if s.bao != nil {
		keys = s.keys()
		env = append(env, corev1.EnvVar{Name: "GITDB_SIGNING_TOKEN_FILE", Value: gitdbSharedDir + "/" + sharedBaoToken})
		if s.bao.CASecret != nil {
			env = append(env, corev1.EnvVar{Name: "SSL_CERT_FILE", Value: gitdbSharedDir + "/" + sharedBaoCA})
		}
	}
	return append([]corev1.EnvVar{{Name: "GITDB_SIGNING_KEYS", Value: keys}}, env...)
}

// addGitdbSigning has the pod's node (if any) sign, and its routers list
// the keys. gitdb 0.2.4 and later read file keys from the Secret as it is,
// taking each key's OpenPGP creation time from its .created file. Before,
// gitdb took it from the key file's mtime, and a Secret volume's files are
// as new as the pod, which would give the key a new fingerprint each
// restart: so an init container from image copies them into an emptyDir
// with their creation time as their mtime.
func addGitdbSigning(pod *corev1.PodSpec, s *gitdbSigner, h *hyperv1.Hagane, image, node string, routers ...string) {
	if s == nil {
		return
	}
	var mounts []corev1.VolumeMount
	env := []corev1.EnvVar{{Name: "GITDB_SIGNING_KEYS", Value: s.keys()}}
	switch {
	case s.bao == nil && gitdbReadsCreated(h.Spec.Gitdb.Version):
		// gitdb reads each key's creation time from its .created file.
		pod.Volumes = append(pod.Volumes, secretVolume(signingVolKey, haganeSigningSecret(h)))
		mounts = append(mounts, corev1.VolumeMount{Name: signingVolKey, MountPath: gitdbSigningDir, ReadOnly: true})
	case s.bao == nil:
		pod.Volumes = append(pod.Volumes,
			corev1.Volume{Name: signingVolDir, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium: corev1.StorageMediumMemory, SizeLimit: new(resource.MustParse("1Mi"))}}},
			secretVolume(signingVolKey, haganeSigningSecret(h)))
		mounts = append(mounts, corev1.VolumeMount{Name: signingVolDir, MountPath: gitdbSigningDir, ReadOnly: true})
		sec := gitdbContainerSecurity()
		sec.RunAsUser = new(int64(gitdbUID))
		sec.RunAsGroup = new(int64(gitdbUID))
		pod.InitContainers = append(pod.InitContainers, corev1.Container{
			Name:  signingInit,
			Image: image,
			Command: []string{"sh", "-c", `set -eu
for f in ` + gitdbSigningSrcDir + `/*.key; do
	n="` + gitdbSigningDir + `/${f##*/}"
	rm -f "$n"
	cp "$f" "$n"
	chmod 0400 "$n"
	touch -d "@$(cat "${f%.key}.created")" "$n"
done`},
			SecurityContext: sec,
			VolumeMounts: []corev1.VolumeMount{
				{Name: signingVolKey, MountPath: gitdbSigningSrcDir, ReadOnly: true},
				{Name: signingVolDir, MountPath: gitdbSigningDir},
			},
		})
	default:
		pod.Volumes = append(pod.Volumes, secretKeyVolume(signingVolBao, s.token.Name, s.token.Key, fieldToken))
		mounts = append(mounts, corev1.VolumeMount{Name: signingVolBao, MountPath: gitdbSigningBaoDir, ReadOnly: true})
		env = append(env, corev1.EnvVar{Name: "GITDB_SIGNING_TOKEN_FILE", Value: gitdbSigningBaoDir + "/" + fieldToken})
		if ca := s.bao.CASecret; ca != nil {
			// Beside the image's roots, which Go still reads from /etc/ssl/certs.
			pod.Volumes = append(pod.Volumes, secretKeyVolume(signingVolBaoCA, ca.Name, ca.Key, caCertKey))
			mounts = append(mounts, corev1.VolumeMount{Name: signingVolBaoCA, MountPath: gitdbSigningCADir, ReadOnly: true})
			env = append(env, corev1.EnvVar{Name: "SSL_CERT_FILE", Value: gitdbSigningCADir + "/" + caCertKey})
		}
	}
	for i := range pod.Containers {
		c := &pod.Containers[i]
		if c.Name != node && !slices.Contains(routers, c.Name) {
			continue
		}
		c.VolumeMounts = append(c.VolumeMounts, mounts...)
		for _, e := range env {
			c.Env = setEnv(c.Env, e.Name, e.Value)
		}
		if c.Name == node {
			c.Env = setEnv(c.Env, "GITDB_SIGNING_FORMAT", s.format)
		}
	}
}

// reconcileSigning decides what gitdb signs with, keeping the key or
// checking Transit, and writes the public key's ConfigMap. It returns nil
// when gitdb writes unsigned, with SigningReady saying why; otherwise
// markSigning says whether the pods sign yet.
func (r *HaganeReconciler) reconcileSigning(ctx context.Context, h *hyperv1.Hagane) (*gitdbSigner, error) {
	if s := h.Spec.Signing; s != nil && s.Disabled {
		if err := r.shareSigning(ctx, h, nil); err != nil {
			return nil, err
		}
		r.mark(h, conditionSigningReady, metav1.ConditionFalse, reasonSigningDisabled,
			"spec.signing.disabled: gitdb writes merges, squashes and web edits unsigned")
		return nil, nil
	}
	format := haganeSigningFormat(h)
	if h.Spec.Secrets.Bao != nil {
		return r.transitSigning(ctx, h, format)
	}
	if !haganePod(h) && format == signingFormatOpenPGP && !gitdbReadsCreated(h.Spec.Gitdb.Version) {
		if err := r.shareSigning(ctx, h, nil); err != nil {
			return nil, err
		}
		r.mark(h, conditionSigningReady, metav1.ConditionFalse, reasonNeedsOpenBao,
			"gitdb "+h.Spec.Gitdb.Version+"'s nodes in a cell take a file key's OpenPGP creation time from the file, "+
				"which is as new as each pod, so each would sign as a different key: run gitdb 0.2.4 or later, "+
				"set spec.secrets.bao to sign with Transit, or set spec.signing.format ssh; gitdb writes unsigned until then")
		return nil, nil
	}
	return r.fileSigning(ctx, h, format)
}

// fileSigning keeps the operator's key in <name>-signing-key, made once:
// gitdb-signing.<version>.key, the Ed25519 seed gitdb reads, and
// gitdb-signing.<version>.created, its creation time in Unix seconds.
func (r *HaganeReconciler) fileSigning(ctx context.Context, h *hyperv1.Hagane, format string) (*gitdbSigner, error) {
	data, err := r.keepSecret(ctx, h, haganeSigningSecret(h), "gitdb", func(d map[string][]byte) error {
		if len(fileSigningVersions(d)) > 0 {
			return nil
		}
		seed := make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(seed); err != nil {
			return err
		}
		d[gitdbSigningKeyName+".1.key"] = seed
		d[gitdbSigningKeyName+".1.created"] = []byte(strconv.FormatInt(time.Now().Unix(), 10))
		return nil
	})
	if err != nil {
		return nil, err
	}
	keys, err := fileSigningKeys(data)
	if err != nil {
		r.mark(h, conditionSigningReady, metav1.ConditionFalse, reasonSigningKeyInvalid,
			fmt.Sprintf("the Secret %s: %v; delete it to make a new key", haganeSigningSecret(h), err))
		return nil, nil
	}
	seeds := map[int][]byte{}
	for _, v := range fileSigningVersions(data) {
		seeds[v] = data[fmt.Sprintf("%s.%d.key", gitdbSigningKeyName, v)]
	}
	fps, err := r.publishSigningKeys(ctx, h, signingSourceFile, keys, func(k gitdbKey, digest []byte) ([]byte, error) {
		return ed25519.Sign(ed25519.NewKeyFromSeed(seeds[k.version]), digest), nil
	})
	if err != nil {
		return nil, err
	}
	s := &gitdbSigner{format: format, hash: hashSecretData(data)}
	shared := map[string][]byte{}
	if !haganePod(h) {
		// Cell nodes: the shared Secret is all they mount. gitdb 0.2.4
		// reads each key's creation time from its .created file; before,
		// only format ssh, which doesn't need it, gets here.
		for _, v := range fileSigningVersions(data) {
			for _, ext := range []string{".key", ".created"} {
				name := fmt.Sprintf("%s.%d%s", gitdbSigningKeyName, v, ext)
				shared[name] = data[name]
			}
		}
	}
	if err := r.shareSigning(ctx, h, shared); err != nil {
		return nil, err
	}
	s.msg = fmt.Sprintf("gitdb signs merges, squashes and web edits (%s) with the key in the Secret %s, %s; "+
		"its public key is in the ConfigMap %s", format, haganeSigningSecret(h), fps, haganeSigningPublic(h))
	return s, nil
}

// isFileSigningName is whether k is one of the instance key's files.
func isFileSigningName(k string) bool {
	rest, ok := strings.CutPrefix(k, gitdbSigningKeyName+".")
	if !ok {
		return false
	}
	for _, ext := range []string{".key", ".created"} {
		if n, ok := strings.CutSuffix(rest, ext); ok {
			if v, err := strconv.Atoi(n); err == nil && v > 0 {
				return true
			}
		}
	}
	return false
}

// minGitdbCreatedFiles is the first gitdb that reads a file key's
// creation time from <name>.<version>.created, not the file's mtime.
var minGitdbCreatedFiles = forgeVersion{0, 2, 4}

// gitdbReadsCreated is whether gitdb release version reads .created
// files. A version that isn't a release, such as a custom build, is taken
// to be new.
func gitdbReadsCreated(version string) bool {
	v, ok := parseVersion(version)
	return !ok || !v.less(minGitdbCreatedFiles)
}

// fileSigningVersions are the versions of the instance key in d, oldest
// first.
func fileSigningVersions(d map[string][]byte) []int {
	var vs []int
	for k := range d {
		rest, ok := strings.CutPrefix(k, gitdbSigningKeyName+".")
		if !ok {
			continue
		}
		if n, ok := strings.CutSuffix(rest, ".key"); ok {
			if v, err := strconv.Atoi(n); err == nil && v > 0 {
				vs = append(vs, v)
			}
		}
	}
	slices.Sort(vs)
	return vs
}

// gitdbKey is one version of gitdb's instance signing key.
type gitdbKey struct {
	version int
	public  ed25519.PublicKey
	created time.Time
}

func fileSigningKeys(d map[string][]byte) ([]gitdbKey, error) {
	var out []gitdbKey
	for _, v := range fileSigningVersions(d) {
		seed := d[fmt.Sprintf("%s.%d.key", gitdbSigningKeyName, v)]
		if len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("version %d is not an Ed25519 seed", v)
		}
		created, err := strconv.ParseInt(strings.TrimSpace(string(d[fmt.Sprintf("%s.%d.created", gitdbSigningKeyName, v)])), 10, 64)
		if err != nil || created <= 0 || created > 1<<32-1 {
			return nil, fmt.Errorf("version %d has no creation time in Unix seconds", v)
		}
		pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
		out = append(out, gitdbKey{version: v, public: pub, created: time.Unix(created, 0)})
	}
	return out, nil
}

// shareSigning keeps the signing files Cell nodes read in the NodeSet's
// shared Secret, <name>-gitdb-node: files, and no others of theirs.
func (r *HaganeReconciler) shareSigning(ctx context.Context, h *hyperv1.Hagane, files map[string][]byte) error {
	name := gitdbName(h, "node")
	s := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: h.Namespace}, s); err != nil {
		return client.IgnoreNotFound(err)
	}
	changed := false
	for k := range s.Data {
		if _, keep := files[k]; !keep && (k == sharedBaoToken || k == sharedBaoCA || isFileSigningName(k)) {
			delete(s.Data, k)
			changed = true
		}
	}
	for k, v := range files {
		if !bytes.Equal(s.Data[k], v) {
			if s.Data == nil {
				s.Data = map[string][]byte{}
			}
			s.Data[k] = v
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return r.Update(ctx, s)
}

// errTransitDenied is a Transit that refuses the token.
var errTransitDenied = errors.New("denied")

// transitSigning has gitdb sign with the Transit key gitdb-signing, which
// the operator makes, as an ed25519 key, when the token may; otherwise it
// must be made by hand. Once Transit has answered, gitdb keeps signing
// with it while it doesn't, as its pods would only roll for nothing.
func (r *HaganeReconciler) transitSigning(ctx context.Context, h *hyperv1.Hagane, format string) (*gitdbSigner, error) {
	bao := h.Spec.Secrets.Bao
	tokRef := bao.TokenSecret
	if s := h.Spec.Signing; s != nil && s.TokenSecret != nil {
		tokRef = *s.TokenSecret
	}
	s := &gitdbSigner{format: format, bao: bao, token: tokRef}
	held, err := r.signingPublished(ctx, h, signingSourceTransit)
	if err != nil {
		return nil, err
	}
	fail := func(reason, msg string) (*gitdbSigner, error) {
		if held {
			msg += "; gitdb goes on signing with Transit"
		} else {
			msg += "; gitdb writes unsigned until then"
		}
		r.mark(h, conditionSigningReady, metav1.ConditionFalse, reason, msg)
		if !held {
			return nil, r.shareSigning(ctx, h, nil)
		}
		s.held = true
		return s, nil
	}
	token, ok, err := r.secretKey(ctx, h, &tokRef)
	if err != nil {
		return nil, err
	}
	if !ok || strings.TrimSpace(token) == "" {
		return fail(reasonTransitUnusable, fmt.Sprintf("the Secret %s has no key %s with gitdb's OpenBao token", tokRef.Name, tokRef.Key))
	}
	var ca string
	if bao.CASecret != nil {
		if ca, ok, err = r.secretKey(ctx, h, bao.CASecret); err != nil {
			return nil, err
		} else if !ok {
			return fail(reasonTransitUnusable, fmt.Sprintf("the Secret %s has no key %s with OpenBao's CA", bao.CASecret.Name, bao.CASecret.Key))
		}
	}
	t := &transitClient{base: strings.TrimRight(bao.Address, "/") + "/v1/" + transitMount(bao) + "/",
		token: strings.TrimSpace(token), http: r.baoClient([]byte(ca))}
	keys, err := t.keys(ctx)
	if errors.Is(err, errTransitNotFound) {
		if err = t.call(ctx, http.MethodPost, "keys/"+gitdbSigningKeyName, map[string]any{"type": "ed25519"}, nil); err == nil {
			keys, err = t.keys(ctx)
		} else if errors.Is(err, errTransitDenied) {
			return fail(reasonTransitMissing, fmt.Sprintf("OpenBao has no Transit key %s/%s, and gitdb's token may not create it: "+
				"create it of type ed25519, or let the token create on %s/keys/%s", transitMount(bao), gitdbSigningKeyName,
				transitMount(bao), gitdbSigningKeyName))
		}
	}
	if err != nil {
		return fail(reasonTransitUnusable, fmt.Sprintf("OpenBao's Transit at %s: %v", bao.Address, err))
	}
	fps, err := r.publishSigningKeys(ctx, h, signingSourceTransit, keys, func(k gitdbKey, digest []byte) ([]byte, error) {
		return t.signVersion(ctx, k, digest)
	})
	if err != nil {
		if errors.Is(err, errTransitDenied) || errors.Is(err, errTransitNotFound) || errors.Is(err, errTransitCall) {
			return fail(reasonTransitUnusable, fmt.Sprintf("certifying the public key with Transit at %s: %v", bao.Address, err))
		}
		return nil, err
	}
	shared := map[string][]byte{}
	if !haganePod(h) {
		shared[sharedBaoToken] = []byte(strings.TrimSpace(token) + "\n")
		if bao.CASecret != nil {
			shared[sharedBaoCA] = []byte(ca)
		}
	}
	if err := r.shareSigning(ctx, h, shared); err != nil {
		return nil, err
	}
	s.hash = shortHash([]byte(token + "\x00" + ca))
	s.msg = fmt.Sprintf("gitdb signs merges, squashes and web edits (%s) with the Transit key %s/%s at %s, %s; "+
		"its public key is in the ConfigMap %s", format, transitMount(bao), gitdbSigningKeyName, bao.Address, fps,
		haganeSigningPublic(h))
	return s, nil
}

func transitMount(bao *hyperv1.HaganeBaoSpec) string {
	if bao.TransitMount != "" {
		return strings.Trim(bao.TransitMount, "/")
	}
	return "transit"
}

// baoClient trusts ca for OpenBao, or the system roots without one.
func (r *HaganeReconciler) baoClient(ca []byte) *http.Client {
	if r.HTTP != nil {
		return r.HTTP(ca)
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if len(ca) > 0 {
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(ca)
		cfg.RootCAs = pool
	}
	return &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
}

// signingPublished is whether the public ConfigMap is there from source.
func (r *HaganeReconciler) signingPublished(ctx context.Context, h *hyperv1.Hagane, source string) (bool, error) {
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, client.ObjectKey{Name: haganeSigningPublic(h), Namespace: h.Namespace}, cm)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return cm.Annotations[signingSourceKey] == source && cm.Data[haganeSigningGPG] != "", nil
}

// publishSigningKeys writes the keys' public halves to the ConfigMap
// <name>-signing-key-public: armored OpenPGP keys certified as gitdb
// certifies them (signing the digest with sign), SSH keys, and their
// fingerprints. It returns the fingerprints, for SigningReady.
func (r *HaganeReconciler) publishSigningKeys(ctx context.Context, h *hyperv1.Hagane, source string, keys []gitdbKey,
	sign func(gitdbKey, []byte) ([]byte, error)) (string, error) {
	ids, fps := make([]string, 0, len(keys)), make([]string, 0, len(keys))
	for _, k := range keys {
		fp := pgpFingerprintHex(k)
		ids = append(ids, fmt.Sprintf("v%d:%s", k.version, fp))
		fps = append(fps, "OpenPGP "+fp)
	}
	summary := strings.Join(fps, ", ")
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: haganeSigningPublic(h), Namespace: h.Namespace}}
	err := r.Get(ctx, client.ObjectKeyFromObject(cm), cm)
	if client.IgnoreNotFound(err) != nil {
		return "", err
	}
	if err == nil && cm.Annotations[signingSourceKey] == source && cm.Annotations[signingKeysAnnotation] == strings.Join(ids, ",") &&
		cm.Data[haganeSigningGPG] != "" {
		return summary, nil
	}
	var gpg, pub, fpLines strings.Builder
	for _, k := range keys {
		armored, err := pgpPublicKey(k, gitdbSigningUID, func(digest []byte) ([]byte, error) { return sign(k, digest) })
		if err != nil {
			return "", err
		}
		gpg.Write(armored)
		sk, err := ssh.NewPublicKey(k.public)
		if err != nil {
			return "", err
		}
		pub.WriteString(strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sk))) + " " + gitdbSigningKeyName + "-v" + strconv.Itoa(k.version) + "\n")
		fmt.Fprintf(&fpLines, "%s v%d openpgp %s ssh %s\n", gitdbSigningKeyName, k.version, pgpFingerprintHex(k), ssh.FingerprintSHA256(sk))
	}
	cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: haganeSigningPublic(h), Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, cm, "gitdb", func() error {
		if cm.Annotations == nil {
			cm.Annotations = map[string]string{}
		}
		cm.Annotations[signingSourceKey] = source
		cm.Annotations[signingKeysAnnotation] = strings.Join(ids, ",")
		cm.Data = map[string]string{
			haganeSigningGPG:         gpg.String(),
			haganeSigningSSH:         pub.String(),
			haganeSigningFingerprint: fpLines.String(),
		}
		return nil
	}); err != nil {
		return "", err
	}
	return summary, nil
}

// markSigning says whether gitdb's pods sign yet, once reconcileSigning
// has configured them.
func (r *HaganeReconciler) markSigning(ctx context.Context, h *hyperv1.Hagane, s *gitdbSigner) {
	if s == nil || s.held {
		return
	}
	if r.signingRolled(ctx, h, s) {
		r.mark(h, conditionSigningReady, metav1.ConditionTrue, reasonSigningConfigured, s.msg)
		return
	}
	r.mark(h, conditionSigningReady, metav1.ConditionFalse, reasonProgressing,
		"gitdb is configured to sign; waiting for its pods to restart with "+s.keys())
}

// signingRolled is whether the pods that sign run with s.
func (r *HaganeReconciler) signingRolled(ctx context.Context, h *hyperv1.Hagane, s *gitdbSigner) bool {
	signs := func(t corev1.PodTemplateSpec, container string) bool {
		c := containerNamed(t.Spec.Containers, container)
		if c == nil {
			return false
		}
		for _, e := range c.Env {
			if e.Name == "GITDB_SIGNING_KEYS" {
				return e.Value == s.keys() && t.Annotations[signingHashAnnotation] == s.hash
			}
		}
		return false
	}
	if haganePod(h) {
		sts := &appsv1.StatefulSet{}
		if r.Get(ctx, client.ObjectKey{Name: h.Name, Namespace: h.Namespace}, sts) != nil {
			return false
		}
		return signs(sts.Spec.Template, "node") && podRolledOut(sts)
	}
	dep := &appsv1.Deployment{}
	if r.Get(ctx, client.ObjectKey{Name: gitdbName(h, "router"), Namespace: h.Namespace}, dep) != nil ||
		!signs(dep.Spec.Template, "router") || !deploymentRolledOut(dep) || dep.Status.AvailableReplicas < 1 {
		return false
	}
	ns := &unstructured.Unstructured{}
	ns.SetGroupVersionKind(nodeSetGVK)
	if r.Get(ctx, client.ObjectKey{Name: gitdbName(h, "node"), Namespace: h.Namespace}, ns) != nil {
		return false
	}
	if v, _, _ := unstructured.NestedString(ns.Object, "spec", "pod", "annotations", signingHashAnnotation); v != s.hash {
		return false
	}
	observed, _, _ := unstructured.NestedInt64(ns.Object, "status", "observedGeneration")
	ready, _, _ := unstructured.NestedInt64(ns.Object, "status", "readyNodes")
	return observed >= ns.GetGeneration() && ready >= int64(gitdbNodes(h))
}

// transitClient is the part of OpenBao's Transit the operator uses.
type transitClient struct {
	base, token string
	http        *http.Client
}

var (
	errTransitNotFound = errors.New("not found")
	errTransitCall     = errors.New("transit")
)

func (t *transitClient) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, t.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-Vault-Token", t.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %s %s: %v", errTransitCall, method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusNotFound,
		resp.StatusCode == http.StatusBadRequest && bytes.Contains(b, []byte("key not found")):
		return fmt.Errorf("%w: %s", errTransitNotFound, path)
	case resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: %s %s: the token may not", errTransitDenied, method, path)
	case resp.StatusCode/100 != 2:
		return fmt.Errorf("%w: %s %s: %s: %s", errTransitCall, method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

// keys are gitdb-signing's versions, oldest first.
func (t *transitClient) keys(ctx context.Context) ([]gitdbKey, error) {
	var out struct {
		Data struct {
			Type string `json:"type"`
			Keys map[string]struct {
				PublicKey    string    `json:"public_key"`
				CreationTime time.Time `json:"creation_time"`
			} `json:"keys"`
		} `json:"data"`
	}
	if err := t.call(ctx, http.MethodGet, "keys/"+gitdbSigningKeyName, nil, &out); err != nil {
		return nil, err
	}
	if out.Data.Type != "ed25519" {
		return nil, fmt.Errorf("the Transit key %s is %s, not ed25519", gitdbSigningKeyName, out.Data.Type)
	}
	var ks []gitdbKey
	for vs, e := range out.Data.Keys {
		v, err := strconv.Atoi(vs)
		if err != nil {
			continue
		}
		pub, err := base64.StdEncoding.DecodeString(e.PublicKey)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("the Transit key %s v%d has a bad public key", gitdbSigningKeyName, v)
		}
		ks = append(ks, gitdbKey{version: v, public: pub, created: e.CreationTime})
	}
	if len(ks) == 0 {
		return nil, fmt.Errorf("the Transit key %s has no versions", gitdbSigningKeyName)
	}
	slices.SortFunc(ks, func(a, b gitdbKey) int { return a.version - b.version })
	return ks, nil
}

// signVersion signs msg with version k of gitdb-signing, as gitdb does to
// certify it.
func (t *transitClient) signVersion(ctx context.Context, k gitdbKey, msg []byte) ([]byte, error) {
	var out struct {
		Data struct {
			Signature string `json:"signature"`
		} `json:"data"`
	}
	if err := t.call(ctx, http.MethodPost, "sign/"+gitdbSigningKeyName, map[string]any{
		"input": base64.StdEncoding.EncodeToString(msg), "key_version": k.version}, &out); err != nil {
		return nil, err
	}
	// "vault:v<version>:<base64>"
	parts := strings.SplitN(out.Data.Signature, ":", 3)
	if len(parts) != 3 || parts[1] != "v"+strconv.Itoa(k.version) {
		return nil, fmt.Errorf("%w: sign %s: unexpected signature %q", errTransitCall, gitdbSigningKeyName, out.Data.Signature)
	}
	sig, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("%w: sign %s: %v", errTransitCall, gitdbSigningKeyName, err)
	}
	return sig, nil
}

// pgpFingerprintHex is k's OpenPGP v4 fingerprint, as gitdb computes it.
func pgpFingerprintHex(k gitdbKey) string {
	return strings.ToUpper(hex.EncodeToString(pgpFingerprint(k)))
}

// OpenPGP as gitdb's internal/keys/openpgp.go makes it: an Ed25519 key is
// a v4 EdDSA key (RFC 4880, with the curve of RFC 4880bis that GnuPG
// uses) created at its version's creation time, so its fingerprint is the
// same wherever it is computed, and Ed25519 being deterministic, its
// self-certification is the same bytes.

const (
	pgpAlgoEdDSA  = 22
	pgpHashSHA512 = 10
	// pgpEd25519OIDLen is the OID's length, in its array type.
	pgpEd25519OIDLen = 9
)

// pgpEd25519OID is the curve's OID, 1.3.6.1.4.1.11591.15.1.
var pgpEd25519OID = [pgpEd25519OIDLen]byte{0x2b, 0x06, 0x01, 0x04, 0x01, 0xda, 0x47, 0x0f, 0x01}

func pgpKeyBody(k gitdbKey) []byte {
	var b bytes.Buffer
	b.WriteByte(4)
	_ = binary.Write(&b, binary.BigEndian, uint32(k.created.Unix())) // #nosec G115 -- times after 1970, checked
	b.WriteByte(pgpAlgoEdDSA)
	b.WriteByte(pgpEd25519OIDLen)
	b.Write(pgpEd25519OID[:])
	b.Write(pgpMPI(append([]byte{0x40}, k.public...)))
	return b.Bytes()
}

func pgpFingerprint(k gitdbKey) []byte {
	body := pgpKeyBody(k)
	h := sha1.New() // #nosec G401 -- the v4 fingerprint's definition
	h.Write([]byte{0x99})
	h.Write(pgpBE16(len(body)))
	h.Write(body)
	return h.Sum(nil)
}

func pgpBE16(n int) []byte {
	return []byte{byte(n >> 8), byte(n)} // #nosec G115 -- truncation to the low byte is the encoding
}

func pgpMPI(b []byte) []byte {
	b = bytes.TrimLeft(b, "\x00")
	bits := len(b) * 8
	if len(b) > 0 {
		for m := byte(0x80); m > 0 && b[0]&m == 0; m >>= 1 {
			bits--
		}
	}
	return append(pgpBE16(bits), b...)
}

func pgpPacket(tag byte, body []byte) []byte {
	out := []byte{0xc0 | tag}
	switch n := len(body); {
	case n < 192:
		out = append(out, byte(n))
	case n < 8384:
		n -= 192
		out = append(out, byte(n>>8)+192, byte(n)) // #nosec G115 -- truncation to the low byte is the encoding
	default:
		out = append(out, 0xff, byte(n>>24), byte(n>>16), byte(n>>8), byte(n)) // #nosec G115 -- truncation to the low byte is the encoding
	}
	return append(out, body...)
}

func pgpSubpacket(typ byte, data []byte) []byte {
	return append([]byte{byte(len(data) + 1), typ}, data...) // #nosec G115 -- small
}

// pgpPublicKey is k, armored, with user ID uid certified by sign, which
// signs a SHA-512 digest with k's private half.
func pgpPublicKey(k gitdbKey, uid string, sign func([]byte) ([]byte, error)) ([]byte, error) {
	body := pgpKeyBody(k)
	fp := pgpFingerprint(k)
	var prefix bytes.Buffer
	prefix.WriteByte(0x99)
	prefix.Write(pgpBE16(len(body)))
	prefix.Write(body)
	prefix.WriteByte(0xb4)
	_ = binary.Write(&prefix, binary.BigEndian, uint32(len(uid))) // #nosec G115 -- small
	prefix.WriteString(uid)

	ts := make([]byte, 4)
	binary.BigEndian.PutUint32(ts, uint32(k.created.Unix())) // #nosec G115 -- times after 1970, checked
	hashed := make([]byte, 0, 40)
	hashed = append(hashed, pgpSubpacket(2, ts)...)
	hashed = append(hashed, pgpSubpacket(33, append([]byte{4}, fp...))...)
	hashed = append(hashed, pgpSubpacket(27, []byte{0x03})...)          // certify and sign
	hashed = append(hashed, pgpSubpacket(21, []byte{pgpHashSHA512})...) // SHA-512
	head := append([]byte{4, 0x13, pgpAlgoEdDSA, pgpHashSHA512}, pgpBE16(len(hashed))...)
	head = append(head, hashed...)
	d := sha512.New()
	d.Write(prefix.Bytes())
	d.Write(head)
	trailer := []byte{4, 0xff, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(trailer[2:], uint32(len(head))) // #nosec G115 -- small
	d.Write(trailer)
	digest := d.Sum(nil)
	sig, err := sign(digest)
	if err != nil {
		return nil, err
	}
	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(k.public, digest, sig) {
		return nil, fmt.Errorf("%w: the certification of %s v%d doesn't verify", errTransitCall, gitdbSigningKeyName, k.version)
	}
	sigBody := append([]byte(nil), head...)
	unhashed := pgpSubpacket(16, fp[12:])
	sigBody = append(sigBody, pgpBE16(len(unhashed))...)
	sigBody = append(sigBody, unhashed...)
	sigBody = append(sigBody, digest[0], digest[1])
	sigBody = append(sigBody, pgpMPI(sig[:32])...)
	sigBody = append(sigBody, pgpMPI(sig[32:])...)

	packets := append(pgpPacket(6, body), pgpPacket(13, []byte(uid))...)
	packets = append(packets, pgpPacket(2, sigBody)...)
	var out bytes.Buffer
	w, err := armor.Encode(&out, "PGP PUBLIC KEY BLOCK", nil)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(packets); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}
