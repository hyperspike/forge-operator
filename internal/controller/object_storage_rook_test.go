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
	"sync"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

// fakeRGW records the gateway calls of every client it makes, as
// "<call> <access key> <args>": the access key says which claim's owner
// the call was made as.
type fakeRGW struct {
	mu    sync.Mutex
	calls []string
}

type fakeRGWClient struct {
	f    *fakeRGW
	opts hclient.RGWOpts
}

func (f *fakeRGW) factory(_ context.Context, opts hclient.RGWOpts) hclient.RGW {
	return &fakeRGWClient{f: f, opts: opts}
}

func (f *fakeRGW) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeRGW) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

func (c *fakeRGWClient) record(call string, args ...string) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.calls = append(c.f.calls, strings.Join(append([]string{call, c.opts.AccessKey}, args...), " "))
}

// Owner names a claim's gateway user after its access key.
func (c *fakeRGWClient) Owner() (string, error) {
	c.record("Owner")
	return "user-" + c.opts.AccessKey, nil
}

func (c *fakeRGWClient) Secure(bucket string) error {
	c.record("Secure", bucket)
	return nil
}

func (c *fakeRGWClient) Grant(bucket, user string, access hclient.RGWAccess) error {
	c.record("Grant", bucket, user, map[hclient.RGWAccess]string{
		hclient.RGWNone: "none", hclient.RGWBackup: "backup", hclient.RGWRestore: "restore",
	}[access])
	return nil
}

func (c *fakeRGWClient) DeletePrefix(bucket, prefix string) error {
	c.record("DeletePrefix", bucket, prefix)
	return nil
}

var rookSeq atomic.Int32

// rookOperatorNamespace stands in for the operator's namespace, where
// backup buckets are claimed.
const rookOperatorNamespace = "rook-operator"

// rookStorageClass is the StorageClass of the claims.
const rookStorageClass = "rook-ceph-bucket"

// newClaimNamed is a claim in namespace, as a backup bucket's claim made for
// another Gitea would be.
func newClaimNamed(namespace, name string) *unstructured.Unstructured {
	c := newClaim()
	c.SetName(name)
	c.SetNamespace(namespace)
	c.Object["spec"] = map[string]any{"bucketName": name, "storageClassName": rookStorageClass}
	return c
}

var _ = Describe("rook object storage", func() {
	ctx := context.Background()

	var (
		name string
		rgw  *fakeRGW
		r    *ForgeReconciler
	)

	BeforeEach(func() {
		name = fmt.Sprintf("rook-%d", rookSeq.Add(1))
		rgw = &fakeRGW{}
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: rookOperatorNamespace}}
		if err := k8sClient.Create(ctx, ns); !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
		r = &ForgeReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(50),
			NewRGW: rgw.factory, OperatorNamespace: rookOperatorNamespace,
			NewObjectClient: func(context.Context, *hclient.ObjectOpts) (hclient.ObjectClient, error) {
				Fail("a rook Gitea built a cloud client")
				return nil, nil
			},
		}
	})

	claimIn := func(namespace, bucket string) *unstructured.Unstructured {
		GinkgoHelper()
		c := newClaim()
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: bucket, Namespace: namespace}, c)).To(Succeed())
		return c
	}
	claim := func(bucket string) *unstructured.Unstructured {
		GinkgoHelper()
		return claimIn(DEFAULT, bucket)
	}

	// bind does what Rook does for a claim: writes its ConfigMap and
	// Secret, with keys named for the bucket, and marks it Bound.
	bindIn := func(namespace, bucket, port string) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: bucket, Namespace: namespace},
			Data: map[string]string{
				obcHostKey: "rook-ceph-rgw-store.rook-ceph.svc", obcPortKey: port,
				obcRegionKey: "us-east-1", "BUCKET_NAME": bucket,
			},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: bucket, Namespace: namespace},
			Data: map[string][]byte{
				obcAccessKeyKey: []byte("key-" + bucket), obcSecretKeyKey: []byte("secret-" + bucket),
			},
		})).To(Succeed())
		c := claimIn(namespace, bucket)
		Expect(unstructured.SetNestedField(c.Object, obcBound, "status", "phase")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, c)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: bucket, Namespace: namespace}})
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: bucket, Namespace: namespace}})
		})
	}

	bind := func(bucket, port string) {
		GinkgoHelper()
		bindIn(DEFAULT, bucket, port)
	}

	newGitea := func(backup *hyperv1.GiteaBackupSpec) *hyperv1.Forge {
		GinkgoHelper()
		g := &hyperv1.Forge{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
			Spec: hyperv1.ForgeSpec{
				Ingress:       hyperv1.IngressSpec{Host: "rook.example.com"},
				ObjectStorage: &hyperv1.ObjectSpec{Type: Rook, StorageClassName: rookStorageClass},
				Backup:        backup,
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
			for _, ns := range []string{DEFAULT, rookOperatorNamespace} {
				list := newClaimList()
				_ = k8sClient.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{instanceLabel: name})
				for i := range list.Items {
					_ = k8sClient.Delete(ctx, &list.Items[i])
				}
			}
		})
		return g
	}

	It("claims the bucket, waits for Rook to bind it, then gives Gitea the claim's keys", func() {
		g := newGitea(nil)
		object, err := r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(object.pending).To(ContainSubstring("isn't bound yet"))

		bucket := objectBucketName(g)
		c := claim(bucket)
		Expect(c.Object["spec"]).To(Equal(map[string]any{"bucketName": bucket, "storageClassName": rookStorageClass}))
		Expect(metav1.IsControlledBy(c, g)).To(BeTrue(), "the Gitea's own bucket's claim goes with it")
		Expect(c.GetLabels()).To(HaveKeyWithValue(instanceLabel, name))
		Expect(controllerutil.ContainsFinalizer(g, objectFinalizer)).To(BeTrue())

		bind(bucket, "80")
		object, err = r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(object.pending).To(BeEmpty())
		Expect(object.access).To(Equal("key-" + bucket))
		Expect(rgw.recorded()).To(Equal([]string{
			"Secure key-" + bucket + " " + bucket,
			"Owner key-" + bucket,
		}))
		Expect(claim(bucket).GetAnnotations()).To(And(
			HaveKeyWithValue(rookConfigAnnotation, hclient.BucketConfigVersion),
			HaveKeyWithValue(rookUserAnnotation, "user-key-"+bucket),
		))

		Expect(strings.Split(storageSvc(g, object), "\n")).To(ContainElements(
			"MINIO_ENDPOINT=rook-ceph-rgw-store.rook-ceph.svc:80",
			"MINIO_ACCESS_KEY_ID=key-"+bucket,
			"MINIO_SECRET_ACCESS_KEY=secret-"+bucket,
			"MINIO_LOCATION=us-east-1",
			"MINIO_USE_SSL=false",
			"MINIO_BUCKET="+bucket,
		))

		rgw.reset()
		_, err = r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(rgw.recorded()).To(BeEmpty(), "a secured bucket and a known user cost no gateway calls")
	})

	It("uses TLS for a gateway Rook gives port 443", func() {
		g := newGitea(nil)
		_, err := r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		bind(objectBucketName(g), "443")
		object, err := r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Split(storageSvc(g, object), "\n")).To(ContainElements(
			"MINIO_ENDPOINT=rook-ceph-rgw-store.rook-ceph.svc:443", "MINIO_USE_SSL=true"))
	})

	It("claims a backup bucket the Gitea doesn't own, and grants Gitea's gateway user it", func() {
		g := newGitea(&hyperv1.GiteaBackupSpec{})
		bucket := objectBucketName(g)
		_, err := r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		bind(bucket, "80")

		object, err := r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		backupBucket := backupBucketName(g)
		Expect(object.pending).To(ContainSubstring(backupBucket), "Gitea waits for its backup bucket")
		bc := claimIn(rookOperatorNamespace, backupBucket)
		Expect(bc.GetOwnerReferences()).To(BeEmpty(), "backups outlive the Gitea")
		Expect(bc.GetLabels()).To(And(HaveKeyWithValue(instanceLabel, name), HaveKeyWithValue(instanceNamespaceLabel, DEFAULT)))
		err = k8sClient.Get(ctx, types.NamespacedName{Name: backupBucket, Namespace: DEFAULT}, newClaim())
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the backup bucket's owner keys stay out of the Gitea's namespace")

		bindIn(rookOperatorNamespace, backupBucket, "80")
		rgw.reset()
		object, err = r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(object.pending).To(BeEmpty())
		user := "user-key-" + bucket
		Expect(rgw.recorded()).To(Equal([]string{
			"Secure key-" + backupBucket + " " + backupBucket,
			"Grant key-" + backupBucket + " " + backupBucket + " " + user + " backup",
		}), "the grant is made as the backup bucket's owner")
		Expect(g.Status.Backup).NotTo(BeNil())
		Expect(g.Status.Backup.Bucket).To(Equal(backupBucket))

		rgw.reset()
		_, err = r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(rgw.recorded()).To(BeEmpty(), "an unchanged grant costs no gateway calls")

		By("turning backups off")
		g.Spec.Backup = nil
		_, err = r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(rgw.recorded()).To(Equal([]string{"Grant key-" + backupBucket + " " + backupBucket + " " + user + " none"}))
		Expect(claimIn(rookOperatorNamespace, backupBucket).GetDeletionTimestamp()).To(BeNil(), "the backup bucket is kept")
	})

	It("revokes the backup grant and deletes its own claim when the Gitea is deleted", func() {
		g := newGitea(&hyperv1.GiteaBackupSpec{})
		bucket, backupBucket := objectBucketName(g), backupBucketName(g)
		_, err := r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		bind(bucket, "80")
		_, err = r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		bindIn(rookOperatorNamespace, backupBucket, "80")
		_, err = r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())

		rgw.reset()
		Expect(r.deleteObject(ctx, g)).To(Succeed())
		Expect(rgw.recorded()).To(ContainElement("Grant key-" + backupBucket + " " + backupBucket + " user-key-" + bucket + " none"))
		err = k8sClient.Get(ctx, types.NamespacedName{Name: bucket, Namespace: DEFAULT}, newClaim())
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the Gitea's own claim is deleted")
		Expect(claimIn(rookOperatorNamespace, backupBucket).GetDeletionTimestamp()).To(BeNil(), "the backup bucket's claim is kept")

		Expect(r.deleteObject(ctx, g)).To(Succeed(), "a second cleanup finds nothing left to do")
	})

	It("writes Backups where the backup claim says, and deletes their files as its owner", func() {
		g := newGitea(&hyperv1.GiteaBackupSpec{})
		_, err := r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		bind(objectBucketName(g), "80")
		_, err = r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		backupBucket := backupBucketName(g)
		bindIn(rookOperatorNamespace, backupBucket, "80")
		_, err = r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Status().Update(ctx, g)).To(Succeed())

		br := &BackupReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(10),
			NewRGW: rgw.factory, OperatorNamespace: rookOperatorNamespace,
		}
		b := &hyperv1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-manual", Namespace: DEFAULT},
			Spec:       hyperv1.BackupSpec{Instance: hyperv1.InstanceType{Name: name}},
		}
		Expect(k8sClient.Create(ctx, b)).To(Succeed())
		DeferCleanup(func() {
			fetched := &hyperv1.Backup{}
			if k8sClient.Get(ctx, client.ObjectKeyFromObject(b), fetched) == nil {
				controllerutil.RemoveFinalizer(fetched, backupFinalizer)
				_ = k8sClient.Update(ctx, fetched)
				_ = k8sClient.Delete(ctx, fetched)
			}
		})
		_, err = br.accept(ctx, b)
		Expect(err).NotTo(HaveOccurred())
		Expect(b.Status.Destination).To(Equal(&hyperv1.BackupDestination{
			Type: Rook, Endpoint: "rook-ceph-rgw-store.rook-ceph.svc:80", Region: "us-east-1",
			Bucket: backupBucket, Path: b.Name + "/",
		}))

		rgw.reset()
		Expect(br.deleteFiles(ctx, b.Status.Destination)).To(Succeed())
		Expect(rgw.recorded()).To(Equal([]string{"DeletePrefix key-" + backupBucket + " " + backupBucket + " " + b.Name + "/"}))

		By("the claim being gone")
		rgw.reset()
		gone := *b.Status.Destination
		gone.Bucket = "no-such-claim"
		Expect(br.deleteFiles(ctx, &gone)).To(Succeed())
		Expect(rgw.recorded()).To(BeEmpty())
	})

	It("grants the bucket it's restored from while the restore is pending, as that bucket's owner", func() {
		source := "forge-operator-backup-old"
		g := &hyperv1.Forge{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
			Spec: hyperv1.ForgeSpec{
				Ingress:       hyperv1.IngressSpec{Host: "rook.example.com"},
				ObjectStorage: &hyperv1.ObjectSpec{Type: Rook, StorageClassName: rookStorageClass},
				Restore: &hyperv1.GiteaRestoreSpec{Source: &hyperv1.BackupDestination{
					Type: Rook, Endpoint: "rook-ceph-rgw-store.rook-ceph.svc:80", Bucket: source, Path: "old-1/",
				}},
			},
		}
		Expect(k8sClient.Create(ctx, g)).To(Succeed())
		sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}}
		Expect(k8sClient.Create(ctx, sa)).To(Succeed())
		DeferCleanup(func() {
			controllerutil.RemoveFinalizer(g, objectFinalizer)
			_ = k8sClient.Update(ctx, g)
			_ = k8sClient.Delete(ctx, g)
			_ = k8sClient.Delete(ctx, sa)
			_ = k8sClient.Delete(ctx, newClaimNamed(DEFAULT, objectBucketName(g)))
		})
		bucket := objectBucketName(g)
		_, err := r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		bind(bucket, "80")

		By("the source's claim not being in the operator's namespace")
		_, err = r.upsertObject(ctx, g)
		Expect(err).To(MatchError(ContainSubstring("ObjectBucketClaim " + source + " not found")))

		By("its claim being there")
		Expect(k8sClient.Create(ctx, newClaimNamed(rookOperatorNamespace, source))).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, newClaimNamed(rookOperatorNamespace, source)) })
		bindIn(rookOperatorNamespace, source, "80")
		rgw.reset()
		_, err = r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		user := "user-key-" + bucket
		Expect(rgw.recorded()).To(ContainElement("Grant key-" + source + " " + source + " " + user + " restore"))

		By("finishing")
		r.markRestored(g)
		rgw.reset()
		_, err = r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(rgw.recorded()).To(Equal([]string{"Grant key-" + source + " " + source + " " + user + " none"}))
	})

	It("won't take over a claim of its bucket's name that it didn't make", func() {
		g := newGitea(nil)
		other := newClaimNamed(DEFAULT, objectBucketName(g))
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		_, err := r.upsertObject(ctx, g)
		Expect(err).To(MatchError(ContainSubstring("wasn't made for this Gitea")))
	})

	It("maps a claim to its Gitea, in another namespace for a backup bucket's", func() {
		backup := newClaimNamed(rookOperatorNamespace, "b")
		forge := types.NamespacedName{Name: "code", Namespace: "forges"}
		backup.SetLabels(map[string]string{instanceLabel: forge.Name, instanceNamespaceLabel: forge.Namespace})
		Expect(claimGitea(backup)).To(ConsistOf(HaveField("NamespacedName", forge)))
		own := newClaimNamed(forge.Namespace, "b")
		own.SetLabels(map[string]string{instanceLabel: forge.Name})
		Expect(claimGitea(own)).To(ConsistOf(HaveField("NamespacedName", forge)))
		Expect(claimGitea(newClaimNamed(forge.Namespace, "someone-elses"))).To(BeEmpty())
	})

	It("refuses rook backups when it doesn't know its own namespace", func() {
		r.OperatorNamespace = ""
		g := newGitea(&hyperv1.GiteaBackupSpec{})
		_, err := r.upsertObject(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		bind(objectBucketName(g), "80")
		_, err = r.upsertObject(ctx, g)
		Expect(err).To(MatchError(ContainSubstring("set POD_NAMESPACE")))
	})

	DescribeTable("validates rook's settings",
		func(spec hyperv1.ObjectSpec, message string) {
			g := &hyperv1.Forge{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
				Spec:       hyperv1.ForgeSpec{ObjectStorage: &spec},
			}
			err := k8sClient.Create(ctx, g)
			if message == "" {
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Delete(ctx, g)).To(Succeed())
				return
			}
			Expect(err).To(MatchError(ContainSubstring(message)))
		},
		Entry("a storage class", hyperv1.ObjectSpec{Type: Rook, StorageClassName: rookStorageClass}, ""),
		Entry("no storage class", hyperv1.ObjectSpec{Type: Rook}, "type rook needs a storageClassName"),
		Entry("a storage class for s3", hyperv1.ObjectSpec{Type: S3, StorageClassName: "x"}, "only rook takes one"),
		Entry("an endpoint", hyperv1.ObjectSpec{Type: Rook, StorageClassName: "x", Endpoint: "rgw:80"}, "rook takes its endpoint"),
		Entry("a KMS key", hyperv1.ObjectSpec{Type: Rook, StorageClassName: "x", KMSKey: "k"}, "rook buckets aren't encrypted with kmsKey"),
		Entry("irsa", hyperv1.ObjectSpec{Type: Rook, StorageClassName: "x", Credentials: credentialsIRSA}, "irsa and podIdentity need type s3"),
	)
})
