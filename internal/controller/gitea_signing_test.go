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
	"os"
	"os/exec"
	"path/filepath"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

const (
	signingName  = "Forge Bot"
	signingEmail = "bot@example.com"
	forgejoImage = "codeberg.org/forgejo/forgejo:17.0.2"
)

var _ = Describe("Gitea signing", func() {
	Describe("keys", func() {
		It("generates an SSH key it can parse", func() {
			private, err := generateSigningKey(signingFormatSSH, signingName, signingEmail)
			Expect(err).NotTo(HaveOccurred())
			p, err := parseSigningKey(signingFormatSSH, private)
			Expect(err).NotTo(HaveOccurred())
			Expect(p.keyID).To(Equal("/etc/forge/signing/key.pub"))
			Expect(string(p.data[signingPubFile])).To(HavePrefix("ssh-ed25519 "))
			Expect(p.data[signingKeyFile]).To(Equal(private))
		})

		It("generates an OpenPGP key with the identity as its user ID", func() {
			private, err := generateSigningKey(signingFormatOpenPGP, signingName, signingEmail)
			Expect(err).NotTo(HaveOccurred())
			p, err := parseSigningKey(signingFormatOpenPGP, private)
			Expect(err).NotTo(HaveOccurred())
			Expect(p.keyID).To(MatchRegexp(`^[0-9A-F]{40}$`))
			Expect(p.name).To(Equal(signingName))
			Expect(p.email).To(Equal(signingEmail))
			Expect(p.data).To(HaveKey(signingKeyFile))
			Expect(p.data).NotTo(HaveKey(signingPubFile))
		})

		It("rejects an OpenPGP identity a user ID can't hold as the user's to fix", func() {
			_, err := generateSigningKey(signingFormatOpenPGP, "Forge (bot)", signingEmail)
			Expect(err).To(MatchError(errUserInput))
		})

		It("rejects an SSH key with a passphrase", func() {
			_, priv, err := ed25519.GenerateKey(rand.Reader)
			Expect(err).NotTo(HaveOccurred())
			block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("hunter2"))
			Expect(err).NotTo(HaveOccurred())
			_, err = parseSigningKey(signingFormatSSH, pem.EncodeToMemory(block))
			Expect(err).To(MatchError(errUserInput))
			Expect(err.Error()).To(ContainSubstring("passphrase"))
		})

		It("rejects an OpenPGP public key", func() {
			private, err := generateSigningKey(signingFormatOpenPGP, signingName, signingEmail)
			Expect(err).NotTo(HaveOccurred())
			keys, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(private))
			Expect(err).NotTo(HaveOccurred())
			var buf bytes.Buffer
			w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(keys[0].Serialize(w)).To(Succeed())
			Expect(w.Close()).To(Succeed())
			_, err = parseSigningKey(signingFormatOpenPGP, buf.Bytes())
			Expect(err).To(MatchError(errUserInput))
			Expect(err.Error()).To(ContainSubstring("public key"))
		})

		DescribeTable("rejects keys of the other format",
			func(generated, want string) {
				private, err := generateSigningKey(generated, signingName, signingEmail)
				Expect(err).NotTo(HaveOccurred())
				_, err = parseSigningKey(want, private)
				Expect(err).To(MatchError(errUserInput))
			},
			Entry("OpenPGP as SSH", signingFormatOpenPGP, signingFormatSSH),
			Entry("SSH as OpenPGP", signingFormatSSH, signingFormatOpenPGP),
		)

		// The forge signs with the images' ssh-keygen and gpg; check the
		// generated keys work with them where the tools are installed.
		It("generates an SSH key ssh-keygen signs with from the public key's path", func() {
			keygen, err := exec.LookPath("ssh-keygen")
			if err != nil {
				Skip("no ssh-keygen")
			}
			private, err := generateSigningKey(signingFormatSSH, signingName, signingEmail)
			Expect(err).NotTo(HaveOccurred())
			p, err := parseSigningKey(signingFormatSSH, private)
			Expect(err).NotTo(HaveOccurred())
			dir := GinkgoT().TempDir()
			Expect(os.WriteFile(filepath.Join(dir, signingKeyFile), p.data[signingKeyFile], 0o600)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, signingPubFile), p.data[signingPubFile], 0o600)).To(Succeed())
			msg := filepath.Join(dir, "commit")
			Expect(os.WriteFile(msg, []byte("tree 0\n"), 0o600)).To(Succeed())
			cmd := exec.Command(keygen, "-Y", "sign", "-n", "git", "-f", filepath.Join(dir, signingPubFile), msg) // #nosec G204 -- test
			cmd.Env = append(os.Environ(), "SSH_AUTH_SOCK=")
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
			Expect(filepath.Join(dir, "commit.sig")).To(BeAnExistingFile())
		})

		It("generates an OpenPGP key gpg imports and signs with", func() {
			gpg, err := exec.LookPath("gpg")
			if err != nil {
				Skip("no gpg")
			}
			private, err := generateSigningKey(signingFormatOpenPGP, signingName, signingEmail)
			Expect(err).NotTo(HaveOccurred())
			p, err := parseSigningKey(signingFormatOpenPGP, private)
			Expect(err).NotTo(HaveOccurred())
			// gpg-agent's socket path must be short.
			home, err := os.MkdirTemp("/tmp", "gpg")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				_ = exec.Command("gpgconf", "--homedir", home, "--kill", "gpg-agent").Run()
				_ = os.RemoveAll(home)
			})
			key := filepath.Join(home, "key.asc")
			Expect(os.WriteFile(key, private, 0o600)).To(Succeed())
			run := func(args ...string) {
				GinkgoHelper()
				cmd := exec.Command(gpg, append([]string{"--homedir", home, "--batch"}, args...)...) // #nosec G204 -- test
				cmd.Stdin = bytes.NewReader([]byte("tree 0\n"))
				out, err := cmd.CombinedOutput()
				Expect(err).NotTo(HaveOccurred(), string(out))
			}
			run("--import", key)
			run("-u", p.keyID, "--detach-sign", "-o", filepath.Join(home, "sig"))
		})
	})

	Describe("signingSvc", func() {
		key := &signingKey{format: signingFormatSSH, keyID: "/etc/forge/signing/key.pub", name: signingName, email: signingEmail}
		It("names the format as each forge reads it", func() {
			gitea := &hyperspikeiov1.Forge{}
			Expect(signingSvc(gitea, key)).To(Equal("SIGNING_KEY=/etc/forge/signing/key.pub\n" +
				"SIGNING_NAME=Forge Bot\nSIGNING_EMAIL=bot@example.com\nSIGNING_FORMAT=ssh"))
			forgejo := &hyperspikeiov1.Forge{Spec: hyperspikeiov1.ForgeSpec{Image: forgejoImage}}
			Expect(signingSvc(forgejo, key)).To(HaveSuffix("\nFORMAT=ssh"))
		})
		It("leaves OpenPGP, the forges' default format, unnamed", func() {
			pgp := &signingKey{format: signingFormatOpenPGP, keyID: "ABCD", name: signingName, email: signingEmail}
			Expect(signingSvc(&hyperspikeiov1.Forge{}, pgp)).To(Equal(
				"SIGNING_KEY=ABCD\nSIGNING_NAME=Forge Bot\nSIGNING_EMAIL=bot@example.com"))
		})
	})

	Describe("signingSupported", func() {
		DescribeTable("needs Gitea 1.25 for SSH",
			func(img, format string, ok bool) {
				g := &hyperspikeiov1.Forge{Spec: hyperspikeiov1.ForgeSpec{Image: img}}
				if ok {
					Expect(signingSupported(g, format)).To(Succeed())
				} else {
					Expect(signingSupported(g, format)).To(MatchError(errUserInput))
				}
			},
			Entry("Gitea 1.24 SSH", "gitea/gitea:1.24.6", signingFormatSSH, false),
			Entry("Gitea 1.24 OpenPGP", "gitea/gitea:1.24.6", signingFormatOpenPGP, true),
			Entry("Gitea 1.25 SSH", "gitea/gitea:1.25.0", signingFormatSSH, true),
			Entry("the default image", "", signingFormatSSH, true),
			Entry("Forgejo", forgejoImage, signingFormatSSH, true),
			Entry("an unknown release", "gitea/gitea:nightly", signingFormatSSH, true),
		)
	})

	Describe("signingIdentity", func() {
		It("prefers the spec, then the key, then the forge", func() {
			g := &hyperspikeiov1.Forge{Spec: hyperspikeiov1.ForgeSpec{
				Signing: &hyperspikeiov1.SigningSpec{}, Ingress: hyperspikeiov1.IngressSpec{Host: "git.test"},
			}}
			name, email := signingIdentity(g, "", "")
			Expect(name).To(Equal("Gitea"))
			Expect(email).To(Equal("noreply@git.test"))
			name, email = signingIdentity(g, "Key", "key@k")
			Expect([]string{name, email}).To(Equal([]string{"Key", "key@k"}))
			g.Spec.Signing = &hyperspikeiov1.SigningSpec{Name: signingName, Email: signingEmail}
			name, email = signingIdentity(g, "Key", "key@k")
			Expect([]string{name, email}).To(Equal([]string{signingName, signingEmail}))
			g.Spec.Signing = &hyperspikeiov1.SigningSpec{}
			g.Spec.Image = forgejoImage
			name, _ = signingIdentity(g, "", "")
			Expect(name).To(Equal("Forgejo"))
		})
	})

	Describe("addSigning", func() {
		pod := func() *corev1.PodSpec {
			return &corev1.PodSpec{
				InitContainers: initContainers(&hyperspikeiov1.Forge{}),
				Containers:     []corev1.Container{{Name: Gitea}, {Name: anvilContainer}},
			}
		}
		mounted := func(c *corev1.Container) bool {
			for _, m := range c.VolumeMounts {
				if m.Name == signingVolume {
					return true
				}
			}
			return false
		}
		names := func(cs []corev1.Container) []string {
			out := make([]string, 0, len(cs))
			for _, c := range cs {
				out = append(out, c.Name)
			}
			return out
		}

		It("leaves the pod alone without a key", func() {
			p := pod()
			addSigning(&hyperspikeiov1.Forge{}, p, nil)
			Expect(p).To(Equal(pod()))
		})

		It("mounts an SSH key into every container, as Forgejo reads it with its settings", func() {
			p := pod()
			addSigning(&hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: "g"}}, p, &signingKey{format: signingFormatSSH})
			for _, c := range append(p.InitContainers, p.Containers...) {
				Expect(mounted(&c)).To(BeTrue(), c.Name)
			}
			Expect(names(p.InitContainers)).To(Equal(names(pod().InitContainers)))
			vol := p.Volumes[len(p.Volumes)-1]
			Expect(vol.Secret.SecretName).To(Equal("g-signing"))
			Expect(*vol.Secret.DefaultMode).To(Equal(int32(0o444)))
			Expect(vol.Secret.Items).To(HaveLen(2))
		})

		It("imports an OpenPGP key before migrate and points the forge at the keyring", func() {
			p := pod()
			g := &hyperspikeiov1.Forge{Spec: hyperspikeiov1.ForgeSpec{Rootless: true}}
			addSigning(g, p, &signingKey{format: signingFormatOpenPGP})
			Expect(names(p.InitContainers)).To(Equal([]string{
				initDirsContainer, initAppIniContainer, importSigningContainer, migrateContainer, configureContainer,
			}))
			imp := containerNamed(p.InitContainers, importSigningContainer)
			Expect(imp.Image).To(Equal(image(g)))
			Expect(imp.Command).To(Equal([]string{"gpg", "--batch", "--import", "/etc/forge/signing/key"}))
			Expect(imp.Env).To(ContainElement(corev1.EnvVar{Name: "GNUPGHOME", Value: signingGnupgHome}))
			Expect(mounted(imp)).To(BeTrue())
			forge := containerNamed(p.Containers, Gitea)
			Expect(forge.Env).To(ContainElement(corev1.EnvVar{Name: "GNUPGHOME", Value: signingGnupgHome}))
			Expect(mounted(forge)).To(BeFalse())
			Expect(*p.Volumes[len(p.Volumes)-1].Secret.DefaultMode).To(Equal(int32(0o440)))
		})
	})

	Describe("ownedKey", func() {
		It("owns the key and identity with spec.signing", func() {
			g := &hyperspikeiov1.Forge{}
			Expect(ownedKey(g, signingSection, "SIGNING_KEY")).To(BeEmpty())
			g.Spec.Signing = &hyperspikeiov1.SigningSpec{}
			for _, k := range signingOwnedKeys {
				Expect(ownedKey(g, signingSection, k)).To(ContainSubstring("spec.signing"))
			}
			Expect(ownedKey(g, signingSection, "MERGES")).To(BeEmpty())
		})
	})

	Describe("CEL", func() {
		ctx := context.Background()
		const name = "signing-cel"
		key := types.NamespacedName{Name: name, Namespace: DEFAULT}
		BeforeEach(func() { newGitea(ctx, name) })
		AfterEach(func() {
			cleanup(ctx, &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}})
		})
		update := func(mutate func(*hyperspikeiov1.ForgeSpec)) error {
			g := &hyperspikeiov1.Forge{}
			Expect(k8sClient.Get(ctx, key, g)).To(Succeed())
			mutate(&g.Spec)
			return k8sClient.Update(ctx, g)
		}

		It("rejects the owned keys in config and configFrom with signing set", func() {
			ref := corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "s"}, Key: "k"}
			for _, k := range signingOwnedKeys {
				Expect(update(func(s *hyperspikeiov1.ForgeSpec) {
					s.Signing = &hyperspikeiov1.SigningSpec{}
					s.Config = []hyperspikeiov1.ConfigSection{{Section: "Repository.Signing", Settings: map[string]string{k: "x"}}}
				})).NotTo(Succeed(), k)
				Expect(update(func(s *hyperspikeiov1.ForgeSpec) {
					s.Signing = &hyperspikeiov1.SigningSpec{}
					s.ConfigFrom = []hyperspikeiov1.ConfigFromSource{{Section: signingSection, Key: k, SecretKeyRef: ref}}
				})).NotTo(Succeed(), k)
			}
			Expect(update(func(s *hyperspikeiov1.ForgeSpec) {
				s.Signing = &hyperspikeiov1.SigningSpec{}
				s.Config = []hyperspikeiov1.ConfigSection{{Section: signingSection, Settings: map[string]string{"MERGES": "always"}}}
			})).To(Succeed())
			Expect(update(func(s *hyperspikeiov1.ForgeSpec) {
				s.Signing = nil
				s.Config = []hyperspikeiov1.ConfigSection{{Section: signingSection, Settings: map[string]string{"SIGNING_KEY": "none"}}}
			})).To(Succeed())
		})

		It("defaults the format to ssh and checks the identity", func() {
			Expect(update(func(s *hyperspikeiov1.ForgeSpec) { s.Signing = &hyperspikeiov1.SigningSpec{} })).To(Succeed())
			g := &hyperspikeiov1.Forge{}
			Expect(k8sClient.Get(ctx, key, g)).To(Succeed())
			Expect(g.Spec.Signing.Format).To(Equal(signingFormatSSH))
			Expect(update(func(s *hyperspikeiov1.ForgeSpec) { s.Signing.Format = "x509" })).NotTo(Succeed())
			Expect(update(func(s *hyperspikeiov1.ForgeSpec) { s.Signing.Email = "not an email" })).NotTo(Succeed())
			Expect(update(func(s *hyperspikeiov1.ForgeSpec) { s.Signing.Name = "two\nlines" })).NotTo(Succeed())
			Expect(update(func(s *hyperspikeiov1.ForgeSpec) {
				s.Signing.Name, s.Signing.Email = signingName, signingEmail
			})).To(Succeed())
		})
	})

	Describe("signing", func() {
		ctx := context.Background()
		const name = "signing-test"
		key := types.NamespacedName{Name: name, Namespace: DEFAULT}
		secretKey := types.NamespacedName{Name: name + "-signing", Namespace: DEFAULT}
		userKey := types.NamespacedName{Name: name + "-user-key", Namespace: DEFAULT}
		var (
			r        *ForgeReconciler
			recorder *events.FakeRecorder
			gitea    *hyperspikeiov1.Forge
		)
		withSigning := func(spec *hyperspikeiov1.SigningSpec) {
			status := gitea.Status.DeepCopy()
			Expect(k8sClient.Get(ctx, key, gitea)).To(Succeed())
			gitea.Spec.Signing = spec
			Expect(k8sClient.Update(ctx, gitea)).To(Succeed())
			gitea.Status = *status
		}
		condition := func() *metav1.Condition {
			return meta.FindStatusCondition(gitea.Status.Conditions, conditionSigningReady)
		}
		stored := func() *corev1.Secret {
			s := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, secretKey, s)).To(Succeed())
			return s
		}
		ref := &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: userKey.Name}, Key: "id"}
		writeUserKey := func(private []byte) {
			s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: userKey.Name, Namespace: DEFAULT}}
			if err := k8sClient.Get(ctx, userKey, s); err == nil {
				s.Data = map[string][]byte{"id": private}
				Expect(k8sClient.Update(ctx, s)).To(Succeed())
				return
			}
			s.Data = map[string][]byte{"id": private}
			Expect(k8sClient.Create(ctx, s)).To(Succeed())
		}

		BeforeEach(func() {
			recorder = events.NewFakeRecorder(10)
			r = &ForgeReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: recorder}
			newGitea(ctx, name)
			gitea = &hyperspikeiov1.Forge{}
			Expect(k8sClient.Get(ctx, key, gitea)).To(Succeed())
		})
		AfterEach(func() {
			cleanup(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretKey.Name, Namespace: DEFAULT}})
			cleanup(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: userKey.Name, Namespace: DEFAULT}})
			cleanup(ctx, &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}})
		})

		It("is a no-op without spec.signing", func() {
			k, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(k).To(BeNil())
			Expect(condition()).To(BeNil())
		})

		It("generates a key once and keeps it", func() {
			withSigning(&hyperspikeiov1.SigningSpec{})
			first, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(first.format).To(Equal(signingFormatSSH))
			Expect(first.name).To(Equal("Gitea"))
			s := stored()
			Expect(s.Annotations).To(HaveKeyWithValue(signingSourceKey, signingGenerated))
			Expect(s.Annotations).To(HaveKeyWithValue(signingFormatKey, signingFormatSSH))
			Expect(metav1.IsControlledBy(s, gitea)).To(BeTrue())
			Expect(condition().Status).To(Equal(metav1.ConditionTrue))

			again, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(again.data).To(Equal(first.data))
		})

		It("generates a new key when the format changes", func() {
			withSigning(&hyperspikeiov1.SigningSpec{})
			sshKey, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			withSigning(&hyperspikeiov1.SigningSpec{Format: signingFormatOpenPGP, Name: signingName, Email: signingEmail})
			pgp, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(pgp.keyID).To(MatchRegexp(`^[0-9A-F]{40}$`))
			Expect(pgp.data).NotTo(Equal(sshKey.data))
			Expect(stored().Annotations).To(HaveKeyWithValue(signingFormatKey, signingFormatOpenPGP))
		})

		It("copies a referenced key and takes the identity from it", func() {
			private, err := generateSigningKey(signingFormatOpenPGP, "Key Owner", "owner@example.com")
			Expect(err).NotTo(HaveOccurred())
			writeUserKey(private)
			withSigning(&hyperspikeiov1.SigningSpec{Format: signingFormatOpenPGP, SecretRef: ref})
			k, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect([]string{k.name, k.email}).To(Equal([]string{"Key Owner", "owner@example.com"}))
			Expect(stored().Data[signingKeyFile]).To(Equal(private))
			Expect(stored().Annotations).To(HaveKeyWithValue(signingSourceKey, "secret:"+userKey.Name+"/id"))
			Expect(condition().Message).To(ContainSubstring(userKey.Name))
		})

		It("signs without a key until the referenced one exists", func() {
			withSigning(&hyperspikeiov1.SigningSpec{SecretRef: ref})
			k, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(k).To(BeNil())
			Expect(condition().Status).To(Equal(metav1.ConditionFalse))
			Expect(condition().Reason).To(Equal(reasonSigningKeyInvalid))
			Expect(condition().Message).To(ContainSubstring("not found"))
			Expect(recorder.Events).To(Receive(ContainSubstring("Warning " + reasonSigningKeyInvalid)))
		})

		It("holds the key it signs with while the referenced one can't be used", func() {
			private, err := generateSigningKey(signingFormatSSH, signingName, signingEmail)
			Expect(err).NotTo(HaveOccurred())
			writeUserKey(private)
			withSigning(&hyperspikeiov1.SigningSpec{SecretRef: ref})
			good, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())

			writeUserKey([]byte("not a key"))
			held, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(held.data).To(Equal(good.data))
			Expect(condition().Status).To(Equal(metav1.ConditionFalse))
			Expect(condition().Message).To(ContainSubstring("not an OpenSSH private key"))
			Expect(stored().Data[signingKeyFile]).To(Equal(private))
		})

		It("reports an identity a generated OpenPGP key can't hold instead of failing the reconcile", func() {
			withSigning(&hyperspikeiov1.SigningSpec{Format: signingFormatOpenPGP, Name: "Forge (bot)"})
			k, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(k).To(BeNil())
			Expect(condition().Status).To(Equal(metav1.ConditionFalse))
			Expect(condition().Reason).To(Equal(reasonSigningKeyInvalid))
		})

		It("doesn't hold an identity it just rejected", func() {
			private, err := generateSigningKey(signingFormatOpenPGP, "Key\nOWNER=x", "owner@example.com")
			Expect(err).NotTo(HaveOccurred())
			writeUserKey(private)
			withSigning(&hyperspikeiov1.SigningSpec{Format: signingFormatOpenPGP, SecretRef: ref, Name: signingName})
			good, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(good.name).To(Equal(signingName))

			// The key's own name, with its line break, now applies.
			withSigning(&hyperspikeiov1.SigningSpec{Format: signingFormatOpenPGP, SecretRef: ref})
			held, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(held).To(BeNil())
			Expect(condition().Message).To(ContainSubstring("line break"))
		})

		It("refuses SSH on a Gitea without SIGNING_FORMAT", func() {
			Expect(k8sClient.Get(ctx, key, gitea)).To(Succeed())
			gitea.Spec.Image = "gitea/gitea:1.24.6"
			gitea.Spec.Signing = &hyperspikeiov1.SigningSpec{}
			Expect(k8sClient.Update(ctx, gitea)).To(Succeed())
			k, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(k).To(BeNil())
			Expect(condition().Message).To(ContainSubstring("Gitea 1.25"))
		})

		It("clears its condition when spec.signing is removed", func() {
			withSigning(&hyperspikeiov1.SigningSpec{})
			_, err := r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(condition()).NotTo(BeNil())
			withSigning(nil)
			_, err = r.signing(ctx, gitea)
			Expect(err).NotTo(HaveOccurred())
			Expect(condition()).To(BeNil())
		})
	})
})
