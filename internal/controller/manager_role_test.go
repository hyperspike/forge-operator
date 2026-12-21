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
})
