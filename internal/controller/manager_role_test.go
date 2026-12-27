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
	"context"
	"os"
	"path/filepath"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	zalandov1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	hyperspikeiov1 "hyperspike.io/forge-operator/api/v1"
)

// envtest's own client is cluster-admin, so the other specs can't tell when
// the generated role lacks a verb a reconciler uses. These run the
// reconciler as a user bound to config/rbac/role.yaml instead.
var _ = Describe("Manager role", func() {
	ctx := context.Background()
	const (
		name = "manager-role-test"
		user = "manager-role-test"
	)
	key := types.NamespacedName{Name: name, Namespace: DEFAULT}
	var (
		r     *ForgeReconciler
		gitea *hyperspikeiov1.Forge
	)

	BeforeEach(func() {
		raw, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
		Expect(err).NotTo(HaveOccurred())
		role := &rbacv1.ClusterRole{}
		Expect(yaml.Unmarshal(raw, role)).To(Succeed())
		role.ObjectMeta = metav1.ObjectMeta{Name: name}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
		})).To(Succeed())

		as := rest.CopyConfig(cfg)
		as.Impersonate = rest.ImpersonationConfig{UserName: user}
		c, err := client.New(as, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		r = &ForgeReconciler{Client: c, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(20)}

		newGitea(ctx, name)
		gitea = &hyperspikeiov1.Forge{}
		Expect(k8sClient.Get(ctx, key, gitea)).To(Succeed())
	})
	AfterEach(func() {
		cleanup(ctx, &cnpgv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name + "-db", Namespace: DEFAULT}})
		cleanup(ctx, &zalandov1.Postgresql{ObjectMeta: metav1.ObjectMeta{Name: name + "-" + name, Namespace: DEFAULT}})
		cleanup(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name + "-" + postgresPod, Namespace: DEFAULT}})
		cleanup(ctx, &hyperspikeiov1.Forge{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DEFAULT}})
		cleanup(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}})
		cleanup(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}})
	})

	// growAndResize grows the database volume, changes its resources and
	// scales it, all of which update the existing database CR.
	growAndResize := func() {
		size := resource.MustParse("30Gi")
		gitea.Spec.Storage = &hyperspikeiov1.GiteaStorageSpec{DatabaseSize: &size}
		gitea.Spec.Postgres.Resources = &corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
		}
		gitea.Spec.Postgres.Instances = 3
	}

	It("creates and updates a CNPG Cluster", func() {
		gitea.Spec.Postgres.Provider = Cnpg
		Expect(r.upsertCNPG(ctx, gitea)).To(Succeed())

		growAndResize()
		Expect(r.upsertCNPG(ctx, gitea)).To(Succeed())

		cluster := &cnpgv1.Cluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-db", Namespace: DEFAULT}, cluster)).To(Succeed())
		Expect(cluster.Spec.StorageConfiguration.Size).To(Equal("30Gi"))
		Expect(cluster.Spec.Resources.Limits.Memory().String()).To(Equal("1Gi"))
		Expect(cluster.Spec.Instances).To(Equal(3))
		Expect(cluster.Spec.EnablePDB).To(HaveValue(BeTrue()))

		gitea.Spec.Postgres.Instances = 1
		Expect(r.upsertCNPG(ctx, gitea)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-db", Namespace: DEFAULT}, cluster)).To(Succeed())
		Expect(cluster.Spec.Instances).To(Equal(1))
		Expect(cluster.Spec.EnablePDB).To(HaveValue(BeFalse()), "a single instance mustn't block node drains")
	})

	It("creates and updates a Zalando Postgresql", func() {
		// Binding the postgres-pod ClusterRole needs the role to exist for
		// the API server's escalation check, and the Zalando operator, which
		// installs it, isn't here; bind it as admin so upsertPG finds it.
		Expect(k8sClient.Create(ctx, postgresPodBinding(gitea))).To(Succeed())
		Expect(r.upsertPG(ctx, gitea)).To(Succeed())

		growAndResize()
		Expect(r.upsertPG(ctx, gitea)).To(Succeed())

		pg := &zalandov1.Postgresql{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-" + name, Namespace: DEFAULT}, pg)).To(Succeed())
		Expect(pg.Spec.Size).To(Equal("30Gi"))
		Expect(pg.Spec.Resources.ResourceLimits.Memory).To(HaveValue(Equal("1Gi")))
		Expect(pg.Spec.NumberOfInstances).To(Equal(int32(3)))
	})

	// auditOn turns spec.audit on for a Forgejo, whose audit log is
	// anvil's change feed.
	auditOn := func() {
		gitea.Spec.Image = "codeberg.org/forgejo/forgejo:17.0.5-rootless"
		keep := resource.MustParse("1Gi")
		gitea.Spec.Audit = &hyperspikeiov1.AuditSpec{Enabled: true, WalKeepSize: &keep}
	}

	It("gives a CNPG Cluster the audit change feed's role, and takes it away", func() {
		gitea.Spec.Postgres.Provider = Cnpg
		Expect(r.upsertCNPG(ctx, gitea)).To(Succeed())
		auditOn()
		Expect(r.upsertAuditCredentials(ctx, gitea)).To(Succeed())
		Expect(r.upsertAuditStatus(ctx, gitea)).To(Succeed())
		Expect(r.upsertCNPG(ctx, gitea)).To(Succeed())

		cluster := &cnpgv1.Cluster{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-db", Namespace: DEFAULT}, cluster)).To(Succeed())
		Expect(cluster.Spec.PostgresConfiguration.Parameters).To(HaveKeyWithValue("max_slot_wal_keep_size", "1024MB"))
		// CloudNativePG's webhook refuses synchronizeLogicalDecoding without them.
		Expect(cluster.Spec.PostgresConfiguration.Parameters).To(HaveKeyWithValue("hot_standby_feedback", "on"))
		Expect(cluster.Spec.PostgresConfiguration.Parameters).To(HaveKeyWithValue("sync_replication_slots", "on"))
		Expect(cluster.Spec.Managed.Roles).To(ContainElement(SatisfyAll(
			HaveField("Name", name+"_audit"), HaveField("Replication", true), HaveField("Login", true),
			HaveField("PasswordSecret.Name", name+"-db-audit"))))
		Expect(cluster.Spec.ReplicationSlots.HighAvailability.SynchronizeLogicalDecoding).To(BeTrue())

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-db-audit", Namespace: DEFAULT}, secret)).To(Succeed())
		Expect(secret.Type).To(Equal(corev1.SecretTypeBasicAuth))
		Expect(string(secret.Data[USERNAME])).To(Equal(name + "_audit"))
		password := secret.Data[PASSWORD]
		Expect(password).NotTo(BeEmpty())
		Expect(r.upsertAuditCredentials(ctx, gitea)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-db-audit", Namespace: DEFAULT}, secret)).To(Succeed())
		Expect(secret.Data[PASSWORD]).To(Equal(password), "the password is made once")
		status := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-audit-status", Namespace: DEFAULT}, status)).To(Succeed())
		Expect(status.Data).To(HaveKeyWithValue("bots", ""))

		// A bot User in the forge is listed for anvil's actor_kind.
		bot := &hyperspikeiov1.User{
			ObjectMeta: metav1.ObjectMeta{Name: "triage-bot", Namespace: DEFAULT},
			Spec: hyperspikeiov1.UserSpec{Bot: true, Email: "triage-bot@example.invalid",
				Instance: hyperspikeiov1.InstanceType{Name: name}},
		}
		Expect(k8sClient.Create(ctx, bot)).To(Succeed())
		Expect(r.upsertAuditStatus(ctx, gitea)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-audit-status", Namespace: DEFAULT}, status)).To(Succeed())
		Expect(status.Data).To(HaveKeyWithValue("bots", "triage-bot"))
		cleanup(ctx, bot)

		gitea.Spec.Audit.Enabled = false
		Expect(r.upsertCNPG(ctx, gitea)).To(Succeed())
		Expect(r.upsertAuditStatus(ctx, gitea)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-db", Namespace: DEFAULT}, cluster)).To(Succeed())
		Expect(cluster.Spec.Managed.Roles).NotTo(ContainElement(HaveField("Name", name+"_audit")))
		Expect(cluster.Spec.PostgresConfiguration.Parameters).To(HaveKey("max_slot_wal_keep_size"),
			"a slot left behind stays bounded")
		Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-audit-status", Namespace: DEFAULT},
			&corev1.ConfigMap{}))).To(BeTrue())
		cleanup(ctx, secret)
	})

	It("gives a Zalando Postgresql the audit change feed's slot and role, and takes them away", func() {
		Expect(k8sClient.Create(ctx, postgresPodBinding(gitea))).To(Succeed())
		Expect(r.upsertPG(ctx, gitea)).To(Succeed())
		auditOn()
		Expect(r.upsertPG(ctx, gitea)).To(Succeed())

		pg := &zalandov1.Postgresql{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-" + name, Namespace: DEFAULT}, pg)).To(Succeed())
		Expect(pg.Spec.Parameters).To(HaveKeyWithValue("wal_level", "logical"))
		Expect(pg.Spec.Parameters).To(HaveKeyWithValue("max_slot_wal_keep_size", "1024MB"))
		Expect(pg.Spec.Parameters).To(HaveKey("shared_preload_libraries"), "the other parameters stay")
		Expect(pg.Spec.Users).To(HaveKeyWithValue(name+"_audit", ConsistOf("login", "replication")))
		Expect(pg.Spec.Slots).To(HaveKey("anvil_audit"))
		Expect(pg.Spec.Slots["anvil_audit"]).To(SatisfyAll(HaveKeyWithValue("plugin", "pgoutput"),
			HaveKeyWithValue("database", name), HaveLen(3)))

		gitea.Spec.Audit = nil
		Expect(r.upsertPG(ctx, gitea)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-" + name, Namespace: DEFAULT}, pg)).To(Succeed())
		Expect(pg.Spec.Users).NotTo(HaveKey(name + "_audit"))
		Expect(pg.Spec.Slots).NotTo(HaveKey("anvil_audit"))
		Expect(pg.Spec.Parameters).To(HaveKeyWithValue("wal_level", "logical"), "turning audit off doesn't restart Postgres")
	})
})
