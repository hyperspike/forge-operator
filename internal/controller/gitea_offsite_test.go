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
	"strconv"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

var offsiteSeq atomic.Int32

// offsiteMock is the mock as a B2 client: it makes bare users, and hands
// out a new key ID each time, as B2 does.
type offsiteMock struct {
	*mockObjectClient
	keys *atomic.Int32
}

func (m offsiteMock) EnsureUser(user string) error { return m.record("EnsureUser " + user) }

func (m offsiteMock) NewKey(user, current string) (string, string, error) {
	if err := m.record("NewKey " + user + " " + current); err != nil {
		return "", "", err
	}
	n := strconv.Itoa(int(m.keys.Add(1)))
	return "B2KEY" + n, "b2secret" + n, nil
}

var _ = Describe("Offsite backups", func() {
	ctx := context.Background()

	var (
		name  string
		mock  *mockObjectClient
		r     *ForgeReconciler
		clock *clocktesting.FakePassiveClock
		keys  atomic.Int32
	)

	BeforeEach(func() {
		name = fmt.Sprintf("offsite-%d", offsiteSeq.Add(1))
		keys.Store(0)
		mock = newMockObjectClient(S3)
		clock = clocktesting.NewFakePassiveClock(time.Now())
		r = &ForgeReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(100), Clock: clock,
			NewObjectClient: func(ctx context.Context, opts *hclient.ObjectOpts) (hclient.ObjectClient, error) {
				c, err := mock.factory(ctx, opts)
				if err != nil || opts.CloudProvider != B2 {
					return c, err
				}
				return offsiteMock{c.(*mockObjectClient), &keys}, nil
			},
		}
	})

	AfterEach(func() {
		list := &hyperv1.BackupList{}
		Expect(k8sClient.List(ctx, list, client.InNamespace(DEFAULT))).To(Succeed())
		for i := range list.Items {
			b := &list.Items[i]
			controllerutil.RemoveFinalizer(b, backupFinalizer)
			_ = k8sClient.Update(ctx, b)
			_ = k8sClient.Delete(ctx, b)
		}
	})

	newForge := func(backup *hyperv1.GiteaBackupSpec, restore *hyperv1.GiteaRestoreSpec) *hyperv1.Forge {
		GinkgoHelper()
		g := &hyperv1.Forge{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT},
			Spec: hyperv1.ForgeSpec{
				Ingress:       hyperv1.IngressSpec{Host: "offsite.example.com"},
				ObjectStorage: &hyperv1.ObjectSpec{Type: S3, Region: "eu-west-1"},
				Backup:        backup,
				Restore:       restore,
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
			for _, s := range []string{name + "-object", offsiteKeySecret(g)} {
				_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: s, Namespace: DEFAULT}})
			}
		})
		return g
	}

	offsiteSpec := func() *hyperv1.OffsiteBackupSpec {
		return &hyperv1.OffsiteBackupSpec{Type: B2, Region: b2Region, Keep: 7}
	}

	keySecret := func(g *hyperv1.Forge) map[string]string {
		GinkgoHelper()
		s := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: offsiteKeySecret(g), Namespace: DEFAULT}, s)).To(Succeed())
		out := map[string]string{}
		for k, v := range s.Data {
			out[k] = string(v)
		}
		return out
	}

	It("makes the offsite bucket, and an identity that may only write it", func() {
		g := newForge(&hyperv1.GiteaBackupSpec{Offsite: offsiteSpec()}, nil)
		requeue, err := r.upsertOffsite(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(Equal(keyRotation))

		user, bucket := offsiteUserName(g), backupBucketName(g)
		Expect(mock.recorded()).To(Equal([]string{
			"EnsureUser " + user, "ListBuckets", "CreateBucket " + bucket,
			"GrantBackup " + user + " " + bucket, "RevokeRestore " + user + " ",
			"NewKey " + user + " ",
		}))
		Expect(mock.builtWith()).To(ContainElement(HaveField("CloudProvider", B2)))
		Expect(mock.builtWith()).To(ContainElement(HaveField("Region", b2Region)))
		Expect(keySecret(g)).To(Equal(map[string]string{
			offsiteAccessKey: "B2KEY1", offsiteSecretKey: "b2secret1",
			offsiteRotatedKey: clock.Now().UTC().Format(time.RFC3339),
			offsiteTypeKey:    B2, offsiteRegionKey: b2Region,
			offsiteBackupBucketKey: bucket, offsiteRestoreBucketKey: "",
		}))
		Expect(g.Status.Backup.Offsite.Bucket).To(Equal(bucket))

		By("leaving it be until the key is due")
		calls := len(mock.recorded())
		_, err = r.upsertOffsite(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.recorded()[calls:]).To(BeEmpty())
	})

	It("rotates the key weekly, deleting the replaced one a day later", func() {
		g := newForge(&hyperv1.GiteaBackupSpec{Offsite: offsiteSpec()}, nil)
		_, err := r.upsertOffsite(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		user := offsiteUserName(g)

		clock.SetTime(clock.Now().Add(keyRotation + time.Minute))
		requeue, err := r.upsertOffsite(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(Equal(keyGrace))
		Expect(mock.recorded()).To(ContainElement("NewKey " + user + " B2KEY1"))
		Expect(keySecret(g)).To(And(
			HaveKeyWithValue(offsiteAccessKey, "B2KEY2"), HaveKeyWithValue(offsitePreviousKey, "B2KEY1")))

		clock.SetTime(clock.Now().Add(keyGrace))
		requeue, err = r.upsertOffsite(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(requeue).To(BeNumerically("~", keyRotation-keyGrace, time.Second))
		Expect(mock.recorded()).To(ContainElement("DeleteKey " + user + " B2KEY1"))
		Expect(keySecret(g)).NotTo(HaveKey(offsitePreviousKey))
		Expect(keySecret(g)).To(HaveKeyWithValue(offsiteAccessKey, "B2KEY2"))
	})

	It("deletes the identity, keeping the bucket, when offsite is turned off or the forge deleted", func() {
		g := newForge(&hyperv1.GiteaBackupSpec{Offsite: offsiteSpec()}, nil)
		_, err := r.upsertOffsite(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		user := offsiteUserName(g)

		g.Spec.Backup.Offsite = nil
		_, err = r.upsertOffsite(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.recorded()).To(ContainElement("DeleteUser " + user))
		Expect(mock.recorded()).NotTo(ContainElement(HavePrefix("DeleteBucket")))
		Expect(g.Status.Backup.Offsite).To(BeNil())
		err = k8sClient.Get(ctx, types.NamespacedName{Name: offsiteKeySecret(g), Namespace: DEFAULT}, &corev1.Secret{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		g.Spec.Backup.Offsite = offsiteSpec()
		_, err = r.upsertOffsite(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.cleanupOffsite(ctx, g)).To(Succeed())
		Expect(mock.recorded()).To(HaveEach(Not(HavePrefix("DeleteBucket"))))
		deletes := 0
		for _, c := range mock.recorded() {
			if c == "DeleteUser "+user {
				deletes++
			}
		}
		Expect(deletes).To(Equal(2))
	})

	It("runs the offsite series beside the regular one", func() {
		g := newForge(&hyperv1.GiteaBackupSpec{
			Schedule: "30 1 * * *", Keep: 7,
			Offsite: &hyperv1.OffsiteBackupSpec{Type: B2, Region: b2Region, Keep: 1},
		}, nil)
		g.Status.Backup = &hyperv1.GiteaBackupStatus{
			Bucket:  backupBucketName(g),
			Offsite: &hyperv1.GiteaOffsiteBackupStatus{Bucket: backupBucketName(g)},
		}
		created := g.CreationTimestamp.UTC()
		due := time.Date(created.Year(), created.Month(), created.Day()+1, 1, 30, 0, 0, time.UTC)
		clock.SetTime(due.Add(time.Minute))
		_, err := r.scheduleBackups(ctx, g)
		Expect(err).NotTo(HaveOccurred())

		list := &hyperv1.BackupList{}
		Expect(k8sClient.List(ctx, list, client.InNamespace(DEFAULT), client.MatchingLabels{backupInstanceLabel: name})).To(Succeed())
		offsite := map[string]bool{}
		for _, b := range list.Items {
			offsite[b.Name] = b.Spec.Offsite
		}
		stamp := due.Format("20060102-1504")
		Expect(offsite).To(Equal(map[string]bool{name + "-" + stamp: false, name + "-offsite-" + stamp: true}),
			"the offsite schedule defaults to the regular one's")
		Expect(g.Status.Backup.Offsite.LastScheduleTime.Time).To(BeTemporally("==", due))

		By("keeping each series apart")
		for i := range list.Items {
			b := &list.Items[i]
			b.Status.Phase = hyperv1.BackupCompleted
			b.Status.CompletedAt = &metav1.Time{Time: time.Now()}
			Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		}
		older := &hyperv1.Backup{
			ObjectMeta: metav1.ObjectMeta{
				Name: name + "-offsite-20200101-0300", Namespace: DEFAULT,
				Labels: map[string]string{backupInstanceLabel: name, backupScheduledLabel: labelTrue},
			},
			Spec: hyperv1.BackupSpec{Instance: hyperv1.InstanceType{Name: name}, Offsite: true},
		}
		Expect(k8sClient.Create(ctx, older)).To(Succeed())
		older.Status.Phase = hyperv1.BackupCompleted
		Expect(k8sClient.Status().Update(ctx, older)).To(Succeed())

		_, err = r.scheduleBackups(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		Expect(g.Status.Backup.LastSuccessfulBackup).To(Equal(name + "-" + stamp))
		Expect(g.Status.Backup.Offsite.LastSuccessfulBackup).To(Equal(name + "-offsite-" + stamp))
		err = k8sClient.Get(ctx, client.ObjectKeyFromObject(older), older)
		Expect(apierrors.IsNotFound(err) || !older.DeletionTimestamp.IsZero()).To(BeTrue(), "offsite keep is 1")
		regular := &hyperv1.Backup{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-" + stamp, Namespace: DEFAULT}, regular)).To(Succeed())
		Expect(regular.DeletionTimestamp.IsZero()).To(BeTrue())
	})

	It("writes an offsite Backup to the offsite bucket, at the provider's endpoint", func() {
		g := newForge(&hyperv1.GiteaBackupSpec{Offsite: offsiteSpec()}, nil)
		br := &BackupReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}
		b := &hyperv1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-off", Namespace: DEFAULT},
			Spec:       hyperv1.BackupSpec{Instance: hyperv1.InstanceType{Name: name}, Offsite: true},
		}
		Expect(k8sClient.Create(ctx, b)).To(Succeed())
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(b)}

		By("waiting for the offsite bucket")
		g.Status.Backup = &hyperv1.GiteaBackupStatus{Bucket: backupBucketName(g)}
		Expect(k8sClient.Status().Update(ctx, g)).To(Succeed())
		res, err := br.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))

		g.Status.Backup.Offsite = &hyperv1.GiteaOffsiteBackupStatus{Bucket: "offsite-bucket"}
		Expect(k8sClient.Status().Update(ctx, g)).To(Succeed())
		_, err = br.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, b)).To(Succeed())
		Expect(b.Status.Destination).To(Equal(&hyperv1.BackupDestination{
			Type: B2, Endpoint: hclient.B2S3Host(b2Region), Region: b2Region,
			Bucket: "offsite-bucket", Path: name + "-off/",
		}))

		By("refusing it once the forge has no offsite storage")
		g.Spec.Backup.Offsite = nil
		Expect(k8sClient.Update(ctx, g)).To(Succeed())
		other := &hyperv1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-off2", Namespace: DEFAULT},
			Spec:       hyperv1.BackupSpec{Instance: hyperv1.InstanceType{Name: name}, Offsite: true},
		}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		_, err = br.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(other)})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), other)).To(Succeed())
		Expect(other.Status.Phase).To(Equal(hyperv1.BackupFailed))
	})

	It("restores a B2 backup into storage elsewhere with the offsite key", func() {
		src := &hyperv1.BackupDestination{
			Type: B2, Endpoint: hclient.B2S3Host(b2Region), Region: b2Region,
			Bucket: "forge-operator-backup-old", Path: "old-offsite-20261201-0300/",
		}
		g := newForge(nil, &hyperv1.GiteaRestoreSpec{Source: src})
		Expect(r.upsertRestoreAccess(ctx, g, mock)).To(Succeed(), "the forge's own identity isn't granted it")
		Expect(mock.recorded()).NotTo(ContainElement(HavePrefix("GrantRestore")))

		_, err := r.upsertOffsite(ctx, g)
		Expect(err).NotTo(HaveOccurred())
		user := offsiteUserName(g)
		Expect(mock.recorded()).To(ContainElement("GrantRestore " + user + " " + src.Bucket))
		Expect(mock.recorded()).NotTo(ContainElement(HavePrefix("CreateBucket")))
		Expect(keySecret(g)).To(HaveKeyWithValue(offsiteRestoreBucketKey, src.Bucket))

		pod := &corev1.PodSpec{}
		addRestoreContainer(g, pod, src)
		restore := containerNamed(pod.InitContainers, restoreContainer)
		Expect(restore).NotTo(BeNil())
		Expect(restore.Env).To(ContainElements(
			HaveField("Name", "ANVIL_RESTORE_ACCESS_KEY"),
			HaveField("Name", "ANVIL_RESTORE_SECRET_KEY"),
			corev1.EnvVar{Name: "ANVIL_RESTORE_ENDPOINT", Value: hclient.B2S3Host(b2Region)},
		))
		for _, e := range restore.Env {
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
				Expect(e.ValueFrom.SecretKeyRef.Name).To(Equal(offsiteKeySecret(g)))
			}
		}
	})

	DescribeTable("validates offsite settings",
		func(spec hyperv1.ForgeSpec, message string) {
			g := &hyperv1.Forge{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}, Spec: spec}
			err := k8sClient.Create(ctx, g)
			if message == "" {
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Delete(ctx, g)).To(Succeed())
				return
			}
			Expect(err).To(MatchError(ContainSubstring(message)))
		},
		Entry("rook with b2 offsite", hyperv1.ForgeSpec{
			ObjectStorage: &hyperv1.ObjectSpec{Type: Rook, StorageClassName: rookStorageClass},
			Backup:        &hyperv1.GiteaBackupSpec{Offsite: &hyperv1.OffsiteBackupSpec{Type: B2, Region: b2Region}},
		}, ""),
		Entry("b2 with b2 offsite", hyperv1.ForgeSpec{
			ObjectStorage: &hyperv1.ObjectSpec{Type: B2, Region: b2Region},
			Backup:        &hyperv1.GiteaBackupSpec{Offsite: &hyperv1.OffsiteBackupSpec{Type: B2, Region: b2Region}},
		}, "backup.offsite is for another provider"),
		Entry("offsite without a region", hyperv1.ForgeSpec{
			ObjectStorage: &hyperv1.ObjectSpec{Type: S3},
			Backup:        &hyperv1.GiteaBackupSpec{Offsite: &hyperv1.OffsiteBackupSpec{Type: B2}},
		}, "region"),
	)

	It("keeps a Backup's offsite fixed", func() {
		b := &hyperv1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-fixed", Namespace: DEFAULT},
			Spec:       hyperv1.BackupSpec{Instance: hyperv1.InstanceType{Name: name}},
		}
		Expect(k8sClient.Create(ctx, b)).To(Succeed())
		b.Spec.Offsite = true
		Expect(k8sClient.Update(ctx, b)).To(MatchError(ContainSubstring("offsite is immutable")))
	})
})
