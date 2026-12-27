/*
Copyright 2026.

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
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

// b2Region is a B2 account's region.
const b2Region = "us-west-004"

var b2Seq atomic.Int32

// b2Mock adds the B2 client's roles to the mock.
type b2Mock struct{ *mockObjectClient }

func (m b2Mock) EnsureRole(opts *hclient.RoleOpts) (string, error) {
	if err := m.record("EnsureRole " + opts.Name + " " + opts.OIDCIssuer); err != nil {
		return "", err
	}
	return "arn:aws:iam::000000000000:role/" + opts.Name, nil
}

func (m b2Mock) DeleteRole(opts *hclient.RoleOpts) error { return m.record("DeleteRole " + opts.Name) }

var _ = Describe("Gitea object storage on B2", func() {
	ctx := context.Background()

	var (
		name string
		mock *mockObjectClient
		r    *ForgeReconciler
	)

	BeforeEach(func() {
		name = fmt.Sprintf("b2-%d", b2Seq.Add(1))
		mock = newMockObjectClient(B2)
		r = &ForgeReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(50),
			NewObjectClient: func(ctx context.Context, opts *hclient.ObjectOpts) (hclient.ObjectClient, error) {
				c, err := mock.factory(ctx, opts)
				if err != nil {
					return nil, err
				}
				return b2Mock{c.(*mockObjectClient)}, nil
			},
			OIDCIssuer: "https://oidc.example.com/cluster",
		}
	})

	newGitea := func(credentials string) *hyperv1.Forge {
		GinkgoHelper()
		g := &hyperv1.Forge{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
			Spec: hyperv1.ForgeSpec{
				Ingress:       hyperv1.IngressSpec{Host: "b2.example.com"},
				ObjectStorage: &hyperv1.ObjectSpec{Type: B2, Region: b2Region, Credentials: credentials},
			},
		}
		Expect(k8sClient.Create(ctx, g)).To(Succeed())
		sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}}
		Expect(k8sClient.Create(ctx, sa)).To(Succeed())
		DeferCleanup(func() {
			fetched := &hyperv1.Forge{}
			if k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: DEFAULT}, fetched) == nil {
				controllerutil.RemoveFinalizer(fetched, objectFinalizer)
				_ = k8sClient.Update(ctx, fetched)
				_ = k8sClient.Delete(ctx, fetched)
			}
			_ = k8sClient.Delete(ctx, sa)
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-object", Namespace: DEFAULT}})
			_ = k8sClient.Delete(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}})
		})
		return g
	}

	It("gives Gitea a rotated IAM user key, at the region's S3 endpoint", func() {
		g := newGitea("")
		object, err := r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		user := objectUserName(g)
		Expect(mock.recorded()).To(ContainElement("Credentials " + user + " " + objectBucketName(g)))
		Expect(object.requeue).To(BeNumerically(">", 0), "B2 keys are rotated like the clouds'")
		Expect(strings.Split(storageSvc(g, object), "\n")).To(ContainElements(
			"MINIO_ENDPOINT=s3."+b2Region+".backblazeb2.com",
			"MINIO_LOCATION="+b2Region,
			"MINIO_ACCESS_KEY_ID=AKIA-"+user,
			"MINIO_USE_SSL=true",
		))
		Expect(storageSvc(g, object)).NotTo(ContainSubstring("MINIO_IAM_ENDPOINT"))
		Expect(objectBucketName(g)).NotTo(ContainSubstring("."), "B2 advises against dotted bucket names")
	})

	It("lets Gitea's ServiceAccount assume a B2 role with webIdentity", func() {
		g := newGitea(credentialsWebIdentity)
		object, err := r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(object.role).NotTo(BeEmpty())
		Expect(mock.recorded()).To(ContainElement(HavePrefix("EnsureRole ")))
		Expect(mock.recorded()).NotTo(ContainElement(HavePrefix("Credentials")))

		sa := &corev1.ServiceAccount{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: DEFAULT}, sa)).To(Succeed())
		Expect(sa.Annotations).To(HaveKeyWithValue(objectRoleAnnotation, object.role))
		Expect(sa.Annotations).NotTo(HaveKey(irsaRoleAnnotation), "EKS's webhook isn't involved")

		Expect(strings.Split(storageSvc(g, object), "\n")).To(ContainElements(
			"MINIO_ACCESS_KEY_ID=", "MINIO_IAM_ENDPOINT="+hclient.B2STSEndpoint(),
		))

		Expect(r.upsertGiteaSts(ctx, g, "", nil)).To(Succeed())
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: DEFAULT}, sts)).To(Succeed())
		pod := sts.Spec.Template.Spec
		Expect(pod.Volumes).To(ContainElement(And(
			HaveField("Name", webIdentityVolume),
			HaveField("Projected.Sources", ContainElement(HaveField("ServiceAccountToken.Audience", hclient.B2Audience))),
		)))
		for _, c := range []string{Gitea, anvilContainer} {
			container := containerNamed(pod.Containers, c)
			Expect(container).NotTo(BeNil())
			Expect(container.Env).To(ContainElements(
				corev1.EnvVar{Name: "AWS_ROLE_ARN", Value: object.role},
				corev1.EnvVar{Name: "AWS_WEB_IDENTITY_TOKEN_FILE", Value: webIdentityDir + "/" + webIdentityFile},
			), c)
			Expect(container.VolumeMounts).To(ContainElement(HaveField("Name", webIdentityVolume)), c)
		}
	})

	It("refuses webIdentity for Forgejo, which can't reach B2's STS", func() {
		g := newGitea(credentialsWebIdentity)
		g.Spec.Image = "codeberg.org/forgejo/forgejo:17.0.2"
		_, err := r.upsertObject(ctx, g)
		Expect(err).To(MatchError(ContainSubstring("forgejo can't use object storage credentials webIdentity")))
	})

	DescribeTable("validates b2's settings",
		func(spec hyperv1.ObjectSpec, image, message string) {
			g := &hyperv1.Forge{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
				Spec:       hyperv1.ForgeSpec{ObjectStorage: &spec, Image: image},
			}
			err := k8sClient.Create(ctx, g)
			if message == "" {
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Delete(ctx, g)).To(Succeed())
				return
			}
			Expect(err).To(MatchError(ContainSubstring(message)))
		},
		Entry("keys", hyperv1.ObjectSpec{Type: B2, Region: b2Region}, "", ""),
		Entry("webIdentity", hyperv1.ObjectSpec{Type: B2, Region: b2Region, Credentials: credentialsWebIdentity}, "", ""),
		Entry("no region", hyperv1.ObjectSpec{Type: B2}, "", "b2 needs a region"),
		Entry("a KMS key", hyperv1.ObjectSpec{Type: B2, Region: b2Region, KMSKey: "k"}, "", "kmsKey isn't supported"),
		Entry("irsa", hyperv1.ObjectSpec{Type: B2, Region: b2Region, Credentials: credentialsIRSA}, "", "irsa and podIdentity need type s3"),
		Entry("webIdentity on s3", hyperv1.ObjectSpec{Type: S3, Credentials: credentialsWebIdentity}, "", "webIdentity type b2"),
		Entry("webIdentity on Forgejo", hyperv1.ObjectSpec{Type: B2, Region: b2Region, Credentials: credentialsWebIdentity},
			"codeberg.org/forgejo/forgejo:17.0.2", "Forgejo can't use objectStorage credentials webIdentity"),
	)
})
