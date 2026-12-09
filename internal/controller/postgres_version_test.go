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
	"errors"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	zalandov1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

const (
	pgvNS  = "pgv"
	cnpg17 = cnpgImageRepo + ":17"
)

func TestCNPGClusterImage(t *testing.T) {
	old := ImageRegistry
	t.Cleanup(func() { ImageRegistry = old })
	ImageRegistry = ""
	for current, want := range map[string]string{
		// The operator's images keep their major version.
		cnpg17:                                 cnpg17,
		"ghcr.io/cloudnative-pg/postgresql:18": "ghcr.io/cloudnative-pg/postgresql:18",
		"registry.internal:5000/mirror/cloudnative-pg/postgresql:17": cnpg17,
		// The owner's images are kept as they are: none (an image catalog),
		// no tag, a minor or flavoured tag, a digest, another repository.
		"":                                  "",
		"ghcr.io/cloudnative-pg/postgresql": "ghcr.io/cloudnative-pg/postgresql",
		"ghcr.io/cloudnative-pg/postgresql:latest":                   "ghcr.io/cloudnative-pg/postgresql:latest",
		"ghcr.io/cloudnative-pg/postgresql:17.6":                     "ghcr.io/cloudnative-pg/postgresql:17.6",
		"ghcr.io/cloudnative-pg/postgresql:17-standard-trixie":       "ghcr.io/cloudnative-pg/postgresql:17-standard-trixie",
		"ghcr.io/cloudnative-pg/postgresql@sha256:0123456789abcd":    "ghcr.io/cloudnative-pg/postgresql@sha256:0123456789abcd",
		"ghcr.io/cloudnative-pg/postgresql:17@sha256:0123456789abcd": "ghcr.io/cloudnative-pg/postgresql:17@sha256:0123456789abcd",
		"ghcr.io/cloudnative-pg/postgis:18":                          "ghcr.io/cloudnative-pg/postgis:18",
	} {
		if got := cnpgClusterImage(current); got != want {
			t.Errorf("cnpgClusterImage(%q) = %q, want %q", current, got, want)
		}
	}

	ImageRegistry = "registry.internal/mirror"
	if got, want := cnpgClusterImage(cnpg17), "registry.internal/mirror/cloudnative-pg/postgresql:17"; got != want {
		t.Errorf("on a mirror: got %q, want %q", got, want)
	}
	if got, want := cnpgClusterImage("ghcr.io/cloudnative-pg/postgis:18"), "ghcr.io/cloudnative-pg/postgis:18"; got != want {
		t.Errorf("owner's image on a mirror: got %q, want %q", got, want)
	}
}

func postgresVersionEnv(t *testing.T, objs ...client.Object) (*ForgeReconciler, client.Client) {
	t.Helper()
	scheme := postgresVersionScheme(t)
	return postgresVersionEnvWith(t, scheme, fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build())
}

func postgresVersionScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme, hyperv1.AddToScheme, cnpgv1.AddToScheme, zalandov1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func postgresVersionEnvWith(t *testing.T, scheme *runtime.Scheme, c client.Client) (*ForgeReconciler, client.Client) {
	t.Helper()
	return &ForgeReconciler{Client: c, Scheme: scheme, Recorder: events.NewFakeRecorder(20)}, c
}

func pgVersionForge() *hyperv1.Forge {
	return &hyperv1.Forge{ObjectMeta: metav1.ObjectMeta{Name: "pgv", Namespace: pgvNS, UID: "pgv-uid"}}
}

// TestCNPGMajorVersion: a new CloudNativePG cluster runs the default major
// version, and an existing one keeps its own, which a new image tag would
// upgrade in place.
func TestCNPGMajorVersion(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Name: "pgv-db", Namespace: pgvNS}

	r, c := postgresVersionEnv(t)
	if err := r.upsertCNPG(ctx, pgVersionForge()); err != nil {
		t.Fatal(err)
	}
	created := &cnpgv1.Cluster{}
	if err := c.Get(ctx, key, created); err != nil {
		t.Fatal(err)
	}
	if created.Spec.ImageName != "ghcr.io/cloudnative-pg/postgresql:"+postgresMajorVersion {
		t.Errorf("new cluster runs %s, want major %s", created.Spec.ImageName, postgresMajorVersion)
	}

	existing := &cnpgv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Spec:       cnpgv1.ClusterSpec{ImageName: cnpg17},
	}
	r, c = postgresVersionEnv(t, existing)
	if err := r.upsertCNPG(ctx, pgVersionForge()); err != nil {
		t.Fatal(err)
	}
	got := &cnpgv1.Cluster{}
	if err := c.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.ImageName != cnpg17 {
		t.Errorf("existing 17 cluster moved to %s", got.Spec.ImageName)
	}

	// --image-registry still moves it, at its own major version.
	old := ImageRegistry
	t.Cleanup(func() { ImageRegistry = old })
	if err := SetImageRegistry("registry.internal/mirror"); err != nil {
		t.Fatal(err)
	}
	if err := r.upsertCNPG(ctx, pgVersionForge()); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.ImageName != "registry.internal/mirror/cloudnative-pg/postgresql:17" {
		t.Errorf("existing 17 cluster on a mirror runs %s", got.Spec.ImageName)
	}
}

// TestZalandoMajorVersion: a new Zalando cluster runs the default major
// version, and an existing one keeps its own.
func TestZalandoMajorVersion(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Name: "pgv-pgv", Namespace: pgvNS}

	r, c := postgresVersionEnv(t)
	if err := r.upsertPG(ctx, pgVersionForge()); err != nil {
		t.Fatal(err)
	}
	created := &zalandov1.Postgresql{}
	if err := c.Get(ctx, key, created); err != nil {
		t.Fatal(err)
	}
	if created.Spec.PgVersion != postgresMajorVersion {
		t.Errorf("new cluster runs %s, want %s", created.Spec.PgVersion, postgresMajorVersion)
	}

	existing := &zalandov1.Postgresql{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Spec: zalandov1.PostgresSpec{
			PostgresqlParam: zalandov1.PostgresqlParam{PgVersion: "17"},
		},
	}
	r, c = postgresVersionEnv(t, existing)
	if err := r.upsertPG(ctx, pgVersionForge()); err != nil {
		t.Fatal(err)
	}
	got := &zalandov1.Postgresql{}
	if err := c.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.PgVersion != "17" {
		t.Errorf("existing 17 cluster moved to %s", got.Spec.PgVersion)
	}
}

// TestCNPGOwnerImage: an image the cluster's owner set, such as a digest or
// another repository, survives a reconcile.
func TestCNPGOwnerImage(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Name: "pgv-db", Namespace: pgvNS}
	for _, image := range []string{
		"ghcr.io/cloudnative-pg/postgresql@sha256:0123456789abcd",
		"ghcr.io/cloudnative-pg/postgis:17-standard-trixie",
		"",
	} {
		existing := &cnpgv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec:       cnpgv1.ClusterSpec{ImageName: image},
		}
		r, c := postgresVersionEnv(t, existing)
		if err := r.upsertCNPG(ctx, pgVersionForge()); err != nil {
			t.Fatal(err)
		}
		got := &cnpgv1.Cluster{}
		if err := c.Get(ctx, key, got); err != nil {
			t.Fatal(err)
		}
		if got.Spec.ImageName != image {
			t.Errorf("owner's image %q became %q", image, got.Spec.ImageName)
		}
	}
}

// TestZalandoOperatorTooOld: when the Zalando CRD rejects the new major
// version, the Forge reports PostgresOperatorTooOld once and waits instead
// of failing the reconcile.
func TestZalandoOperatorTooOld(t *testing.T) {
	ctx := context.Background()
	scheme := postgresVersionScheme(t)
	rejected := apierrors.NewInvalid(
		schema.GroupKind{Group: "acid.zalan.do", Kind: "postgresql"}, "pgv-pgv",
		field.ErrorList{field.NotSupported(field.NewPath("spec", "postgresql", "version"), "18",
			[]string{"13", "14", "15", "16", "17"})})
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*zalandov1.Postgresql); ok {
				return rejected
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	r, _ := postgresVersionEnvWith(t, scheme, c)

	if !zalandoVersionRejected(rejected) {
		t.Fatal("the CRD's rejection isn't recognised")
	}
	if zalandoVersionRejected(apierrors.NewInvalid(schema.GroupKind{Kind: "postgresql"}, "x",
		field.ErrorList{field.Invalid(field.NewPath("spec", "volume", "size"), "x", "bad")})) {
		t.Error("an unrelated rejection is taken for the version's")
	}

	gitea := pgVersionForge()
	if err := r.upsertPG(ctx, gitea); !errors.Is(err, errPostgresOperatorTooOld) {
		t.Fatalf("upsertPG: %v, want errPostgresOperatorTooOld", err)
	}
	recorder := r.Recorder.(*events.FakeRecorder)
	for len(recorder.Events) > 0 {
		<-recorder.Events // upsertPG's Creating
	}
	for range 2 {
		r.markPostgresOperatorTooOld(gitea)
	}
	if n := len(recorder.Events); n != 1 {
		t.Errorf("%d events, want 1 for the transition", n)
	}
	for _, typ := range []string{conditionDatabaseReady, conditionReady} {
		cond := meta.FindStatusCondition(gitea.Status.Conditions, typ)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonPostgresOperatorTooOld {
			t.Errorf("%s = %+v, want False %s", typ, cond, reasonPostgresOperatorTooOld)
		}
	}
}
