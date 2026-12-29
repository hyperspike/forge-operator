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
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmetav1 "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	valkeyv1 "hyperspike.io/valkey-operator/api/v1"
)

// haganePostgresParameters are the settings Hagane's Postgres image runs
// with in Hagane's compose stack (deploy/graph-postgres's Dockerfile):
// pg_qualstats samples 1 statement in 100 and keeps no constants, and
// auto_explain logs plans slower than 250 ms, never their parameters.
// CloudNativePG preloads auto_explain itself once its settings are set.
// No pg_stat_statements setting is set (its default, track top, is
// Hagane's): CloudNativePG would then also create the extension in every
// database, as the superuser, and Hagane's first migration, revoking
// EXECUTE on every function in public, fails on functions it doesn't own.
var haganePostgresParameters = map[string]string{
	"pg_qualstats.sample_rate":              "0.01",
	"pg_qualstats.track_constants":          pgOff,
	"auto_explain.log_min_duration":         "250ms",
	"auto_explain.sample_rate":              "0.1",
	"auto_explain.log_analyze":              "on",
	"auto_explain.log_timing":               pgOff,
	"auto_explain.log_buffers":              "on",
	"auto_explain.log_parameter_max_length": "0",
}

// haganePreload are the libraries the image adds, preloaded besides the
// ones CloudNativePG manages, and pg_stat_statements, which
// pg_stat_kcache refuses to start without, loaded before it.
var haganePreload = []string{"graph", "pg_stat_statements", "pg_stat_kcache", "pg_qualstats"}

// gitdbCertLogins log into gitdb's database with client certificates from
// the install's Postgres client CA: gitdb's chart default, and the only way
// its nodes log in. Each certificate's common name is its login.
const gitdbCertLogins = gitdbMigratorRole + ",gitdb_router,gitdb_reconciler,gitdb_operator,+gitdb_node"

// haganePostInitSQL runs once, as the superuser, when the cluster is made.
// gitdb's migrations make its roles, but three need what only the superuser
// can give: the migrator BYPASSRLS, the reconciler pg_read_all_stats for
// its standby-lag metrics, and gitdb_owner, whose function cuts gitdb's
// restore points (gitdb's migration 0045), EXECUTE on
// pg_create_restore_point. That grant is made in template1, before gitdb's
// database is copied from it, so gitdb_owner is made here, as gitdb's
// migration would. Hagane's migrator (the database owner) needs CREATEROLE
// for hagane_app, and cuts Hagane's own restore points.
func haganePostInitSQL() (cluster, template, app []string) {
	restorePoint := "GRANT EXECUTE ON FUNCTION pg_create_restore_point(text) TO " + haganeOwnerRole + ", " + gitdbOwnerRole
	cluster = []string{
		"CREATE ROLE " + gitdbMigratorRole + " LOGIN BYPASSRLS CREATEROLE",
		"CREATE ROLE gitdb_reconciler LOGIN",
		"CREATE ROLE " + gitdbOwnerRole + " NOLOGIN",
		// gitdb's first migration grants it to the migrator, which only
		// one that has ADMIN on it may do.
		"GRANT " + gitdbOwnerRole + " TO " + gitdbMigratorRole + " WITH ADMIN OPTION",
		"GRANT pg_read_all_stats TO gitdb_reconciler",
		"ALTER ROLE " + haganeOwnerRole + " CREATEROLE",
	}
	return cluster, []string{restorePoint}, []string{restorePoint, "CREATE EXTENSION IF NOT EXISTS pg_trgm"}
}

// upsertHaganeCAs makes the install's certificate authorities:
//   - the internal CA, <name>-ca, self-signed or signed by spec.certIssuer,
//     for gitdb's mutual TLS, the router's API and Hagane's authz listener;
//   - the Postgres client CA, <name>-pg-client-ca, always self-signed and
//     used for nothing else, since the Cluster lets any certificate it
//     signs log in as its common name.
func (r *HaganeReconciler) upsertHaganeCAs(ctx context.Context, h *hyperv1.Hagane) error {
	self := &certv1.Issuer{ObjectMeta: metav1.ObjectMeta{Name: haganeSelfSigned(h), Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, self, "ca", func() error {
		self.Spec.IssuerConfig = certv1.IssuerConfig{SelfSigned: &certv1.SelfSignedIssuer{}}
		return nil
	}); err != nil {
		return err
	}
	selfRef := cmetav1.IssuerReference{Name: haganeSelfSigned(h), Kind: "Issuer", Group: certManagerGroup}
	caRef := selfRef
	if h.Spec.CertIssuer != "" {
		kind := h.Spec.CertIssuerType
		if kind == "" {
			kind = "ClusterIssuer"
		}
		caRef = cmetav1.IssuerReference{Name: h.Spec.CertIssuer, Kind: kind, Group: certManagerGroup}
	}
	for _, ca := range []struct {
		name, cn string
		ref      cmetav1.IssuerReference
	}{
		{haganeCA(h), h.Name + " internal CA", caRef},
		{haganePGClientCA(h), h.Name + " Postgres client CA", selfRef},
	} {
		cert := &certv1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: ca.name, Namespace: h.Namespace}}
		if err := r.upsert(ctx, h, cert, "ca", func() error {
			cert.Spec = certv1.CertificateSpec{
				IsCA:       true,
				CommonName: ca.cn,
				SecretName: ca.name,
				IssuerRef:  ca.ref,
				Duration:   &metav1.Duration{Duration: 10 * 365 * 24 * time.Hour},
				PrivateKey: &certv1.CertificatePrivateKey{Algorithm: certv1.ECDSAKeyAlgorithm, Size: 256},
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, iss := range []struct{ name, secret string }{
		{haganeCA(h), haganeCA(h)},
		{haganePGClient(h), haganePGClientCA(h)},
	} {
		issuer := &certv1.Issuer{ObjectMeta: metav1.ObjectMeta{Name: iss.name, Namespace: h.Namespace}}
		if err := r.upsert(ctx, h, issuer, "ca", func() error {
			issuer.Spec.IssuerConfig = certv1.IssuerConfig{CA: &certv1.CAIssuer{SecretName: iss.secret}}
			return nil
		}); err != nil {
			return err
		}
	}
	// CloudNativePG's replication login, signed by the client CA it trusts.
	return r.upsertHaganeCert(ctx, h, haganeReplicationTLS(h), "database", haganePGClient(h),
		certv1.CertificateSpec{CommonName: "streaming_replica", Usages: []certv1.KeyUsage{certv1.UsageClientAuth, certv1.UsageDigitalSignature}})
}

// upsertHaganeCert keeps a short-lived ECDSA certificate from issuer,
// rotated with a new key each time, as gitdb's chart issues them.
func (r *HaganeReconciler) upsertHaganeCert(ctx context.Context, h *hyperv1.Hagane, name, component, issuer string,
	spec certv1.CertificateSpec) error {
	cert := &certv1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	return r.upsert(ctx, h, cert, component, func() error {
		spec.SecretName = name
		spec.IssuerRef = cmetav1.IssuerReference{Name: issuer, Kind: "Issuer", Group: certManagerGroup}
		spec.Duration = &metav1.Duration{Duration: 24 * time.Hour}
		spec.RenewBefore = &metav1.Duration{Duration: 8 * time.Hour}
		spec.PrivateKey = &certv1.CertificatePrivateKey{Algorithm: certv1.ECDSAKeyAlgorithm, Size: 256,
			RotationPolicy: certv1.RotationPolicyAlways}
		cert.Spec = spec
		return nil
	})
}

// haganeCluster is the CloudNativePG Cluster: Hagane's image, its
// preloaded libraries and settings, and the client CA that gitdb's logins
// present certificates from.
func haganeCluster(h *hyperv1.Hagane) cnpgv1.ClusterSpec {
	instances := max(h.Spec.Postgres.Instances, 1)
	image := h.Spec.Postgres.Image
	if image == "" {
		image = defaultImage(haganePostgresImage)
	}
	cluster, template, app := haganePostInitSQL()
	spec := cnpgv1.ClusterSpec{
		Instances: int(instances),
		EnablePDB: new(instances > 1),
		ImageName: image,
		StorageConfiguration: cnpgv1.StorageConfiguration{
			Size: sizeString(haganeSize(h.Spec.Postgres.Size)),
		},
		Bootstrap: &cnpgv1.BootstrapConfiguration{InitDB: &cnpgv1.BootstrapInitDB{
			Database:               haganeDatabase,
			Owner:                  haganeOwnerRole,
			PostInitSQL:            cluster,
			PostInitTemplateSQL:    template,
			PostInitApplicationSQL: app,
		}},
		Managed: withGraphRoles(h, nil),
		Certificates: &cnpgv1.CertificatesConfiguration{
			ClientCASecret:       haganePGClientCA(h),
			ReplicationTLSSecret: haganeReplicationTLS(h),
		},
		PostgresConfiguration: cnpgv1.PostgresConfiguration{
			Parameters:          haganePostgresParameters,
			AdditionalLibraries: haganePreload,
			PgHBA:               []string{"hostssl " + gitdbDatabase + " " + gitdbCertLogins + " all cert"},
			Synchronous:         haganeSynchronous(instances),
		},
	}
	if h.Spec.Postgres.StorageClassName != "" {
		spec.StorageConfiguration.StorageClass = new(h.Spec.Postgres.StorageClassName)
	}
	if h.Spec.Postgres.Resources != nil {
		spec.Resources = *h.Spec.Postgres.Resources
	}
	return spec
}

// haganeSynchronous is the Cluster's synchronous replication: with a
// replica, every commit waits for one standby, since gitdb acknowledges a
// push once its transaction commits and a failover to a standby without
// it would lose the push (gitdb's design, §4.1). The failover quorum
// keeps CloudNativePG from promoting a standby that may lack a commit.
// With two instances durability is preferred: required would stop every
// write while the one standby is down, so a lost standby costs
// durability until it is back, not the forge. With three or more it is
// required, and either standby confirms.
func haganeSynchronous(instances int32) *cnpgv1.SynchronousReplicaConfiguration {
	if instances < 2 {
		return nil
	}
	durability := cnpgv1.DataDurabilityLevelRequired
	if instances == 2 {
		durability = cnpgv1.DataDurabilityLevelPreferred
	}
	return &cnpgv1.SynchronousReplicaConfiguration{
		Method:         cnpgv1.SynchronousReplicaConfigurationMethodAny,
		Number:         1,
		DataDurability: durability,
		FailoverQuorum: true,
	}
}

// upsertHaganePostgres keeps the Cluster and its databases: hagane, made
// by the bootstrap, hagane_signals, which Hagane's migrator owns too, and
// gitdb, which gitdb's does. CloudNativePG takes CONNECT from PUBLIC on
// every database it makes; each is given it back, as Postgres has it by
// default and gitdb and Hagane expect: their logins are made later, by
// their migrations, and pg_hba and their grants still say who gets in.
// ready is true once the cluster is healthy and all are applied, and
// DatabaseReady says so.
func (r *HaganeReconciler) upsertHaganePostgres(ctx context.Context, h *hyperv1.Hagane) (bool, error) {
	if haganeGraphOn(h) {
		// Before the Cluster, whose managed role reads it.
		if _, err := r.upsertGraphOwner(ctx, h); err != nil {
			return false, err
		}
	}
	cl := &cnpgv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: haganeDBCluster(h), Namespace: h.Namespace}}
	desired := haganeCluster(h)
	if err := r.upsert(ctx, h, cl, "database", func() error {
		if cl.CreationTimestamp.IsZero() {
			cl.Spec = desired
			return nil
		}
		// Bootstrap and the CAs are fixed at creation; the rest follows
		// the spec, which CloudNativePG rolls replicas first.
		cl.Spec.Instances = desired.Instances
		cl.Spec.EnablePDB = desired.EnablePDB
		cl.Spec.ImageName = desired.ImageName
		cl.Spec.Resources = desired.Resources
		cl.Spec.StorageConfiguration.Size = desired.StorageConfiguration.Size
		cl.Spec.PostgresConfiguration.Parameters = desired.PostgresConfiguration.Parameters
		cl.Spec.PostgresConfiguration.AdditionalLibraries = desired.PostgresConfiguration.AdditionalLibraries
		cl.Spec.PostgresConfiguration.PgHBA = desired.PostgresConfiguration.PgHBA
		cl.Spec.PostgresConfiguration.Synchronous = desired.PostgresConfiguration.Synchronous
		cl.Spec.Managed = withGraphRoles(h, cl.Spec.Managed)
		return nil
	}); err != nil {
		return false, err
	}
	applied := true
	dbs := []struct{ object, name, owner string }{
		{h.Name + "-hagane", haganeDatabase, haganeOwnerRole},
		{h.Name + "-hagane-signals", haganeSignalsDatabase, haganeOwnerRole},
		{h.Name + "-gitdb", gitdbDatabase, gitdbMigratorRole},
	}
	if haganeGraphOn(h) {
		dbs = append(dbs, struct{ object, name, owner string }{h.Name + "-codeboard", graphDatabase, graphOwnerRole})
	}
	for _, d := range dbs {
		db := &cnpgv1.Database{ObjectMeta: metav1.ObjectMeta{Name: d.object, Namespace: h.Namespace}}
		if err := r.upsert(ctx, h, db, "database", func() error {
			db.Spec.Name = d.name
			db.Spec.Owner = d.owner
			db.Spec.ClusterRef = corev1.LocalObjectReference{Name: haganeDBCluster(h)}
			db.Spec.ReclaimPolicy = cnpgv1.DatabaseReclaimRetain
			db.Spec.Permissions = &cnpgv1.DatabasePermissionsSpec{Connect: []cnpgv1.UsageSpec{{Name: "public"}}}
			switch d.name {
			case gitdbDatabase:
				db.Spec.Extensions = []cnpgv1.ExtensionSpec{{DatabaseObjectSpec: cnpgv1.DatabaseObjectSpec{
					Name: "pg_trgm", Ensure: cnpgv1.EnsurePresent}}}
			case graphDatabase:
				// As the superuser: graph is untrusted.
				for _, ext := range []string{"vector", "graph", "pg_trgm"} {
					db.Spec.Extensions = append(db.Spec.Extensions, cnpgv1.ExtensionSpec{
						DatabaseObjectSpec: cnpgv1.DatabaseObjectSpec{Name: ext, Ensure: cnpgv1.EnsurePresent}})
				}
			}
			return nil
		}); err != nil {
			return false, err
		}
		applied = applied && db.Status.Applied != nil && *db.Status.Applied
	}
	healthy := cl.Status.ReadyInstances >= cl.Spec.Instances && cl.Spec.Instances > 0
	switch {
	case !healthy:
		r.mark(h, conditionDatabaseReady, metav1.ConditionFalse, "Provisioning",
			fmt.Sprintf("Postgres %s has %d of %d instances ready", cl.Name, cl.Status.ReadyInstances, cl.Spec.Instances))
		return false, nil
	case !applied:
		r.mark(h, conditionDatabaseReady, metav1.ConditionFalse, "Provisioning",
			"waiting for CloudNativePG to create the databases beside Hagane's")
		return false, nil
	}
	r.mark(h, conditionDatabaseReady, metav1.ConditionTrue, "Running", "Postgres "+cl.Name+" is ready")
	return true, nil
}

// upsertHaganeValkey keeps the Valkey, standalone with AOF, which
// maintenance windows need to keep sign-ins, when spec.valkey asks for
// one, and deletes the operator's when it doesn't. It returns whether
// the Valkey is ready (false without one).
func (r *HaganeReconciler) upsertHaganeValkey(ctx context.Context, h *hyperv1.Hagane) (bool, error) {
	vk := &valkeyv1.Valkey{ObjectMeta: metav1.ObjectMeta{Name: haganeValkey(h), Namespace: h.Namespace}}
	if !haganeValkeyOn(h) {
		if err := r.deleteHaganeOwned(ctx, h, vk); err != nil {
			return false, err
		}
		msg := "no Valkey: spec.valkey is unset. Nobody new can sign in while Hagane is in maintenance"
		if haganeReplicas(h) > 1 {
			msg += ", and each of the " + strconv.Itoa(int(haganeReplicas(h))) +
				" replicas keeps its own rate-limit buckets, so a caller's budget is per replica"
		}
		r.mark(h, conditionCacheReady, metav1.ConditionFalse, reasonCacheNotConfigured, msg)
		return false, nil
	}
	if err := r.upsert(ctx, h, vk, "cache", func() error {
		vk.Spec.Standalone = true
		vk.Spec.Persistence = &valkeyv1.PersistenceSpec{Mode: valkeyv1.PersistenceAOF}
		return nil
	}); err != nil {
		return false, err
	}
	if !vk.Status.Ready || meta.IsStatusConditionTrue(vk.Status.Conditions, valkeyConditionHibernated) {
		r.mark(h, conditionCacheReady, metav1.ConditionFalse, "Provisioning", "Valkey "+vk.Name+" is starting")
		return false, nil
	}
	r.mark(h, conditionCacheReady, metav1.ConditionTrue, "Running", "Valkey "+vk.Name+" is ready")
	return true, nil
}

// upsertHaganeSecrets keeps Hagane's database Secret, <name>-db, with
// hagane_app's generated password and the DSNs Hagane uses, from the owner
// login CloudNativePG made (<cluster>-app); and without secrets.bao, the
// development key file. SecretsReady says which.
func (r *HaganeReconciler) upsertHaganeSecrets(ctx context.Context, h *hyperv1.Hagane) error {
	if h.Spec.Secrets.Bao != nil {
		r.mark(h, conditionSecretsReady, metav1.ConditionTrue, "OpenBao",
			"secrets are sealed by OpenBao at "+h.Spec.Secrets.Bao.Address)
	} else {
		if _, err := r.keepSecret(ctx, h, haganeKeySecret(h), resSecrets, func(data map[string][]byte) error {
			if len(data["secrets.key"]) > 0 {
				return nil
			}
			k := make([]byte, 32)
			if _, err := rand.Read(k); err != nil {
				return err
			}
			data["secrets.key"] = []byte(base64.StdEncoding.EncodeToString(k) + "\n")
			return nil
		}); err != nil {
			return err
		}
		r.mark(h, conditionSecretsReady, metav1.ConditionFalse, reasonDevelopmentKey,
			"secrets are sealed with the key file "+haganeKeySecret(h)+", for development only: set spec.secrets.bao")
	}

	owner := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Name: haganeDBCluster(h) + "-app", Namespace: h.Namespace}, owner)
	if apierrors.IsNotFound(err) {
		// CloudNativePG writes it when it bootstraps the cluster.
		return nil
	}
	if err != nil {
		return err
	}
	var graphPassword string
	if haganeGraphOn(h) {
		if graphPassword, err = r.upsertGraphOwner(ctx, h); err != nil {
			return err
		}
	}
	_, err = r.keepSecret(ctx, h, haganeDBSecret(h), "database", func(data map[string][]byte) error {
		if len(data["app-password"]) == 0 {
			p, err := randString(32)
			if err != nil {
				return err
			}
			data["app-password"] = []byte(p)
		}
		data["app-url"] = []byte(haganeDSN(h, haganeAppRole, string(data["app-password"])))
		data["migrate-url"] = []byte(haganeDSN(h, string(owner.Data["username"]), string(owner.Data[PASSWORD])))
		if haganeGraphOn(h) {
			return fillGraphLogins(h, data, graphPassword)
		}
		return nil
	})
	return err
}

// haganePGCAPath is where Hagane's pods find the Postgres server's CA.
const haganePGCAPath = "/etc/hagane/pg-ca/ca.crt"

// haganeDSN is a password login to Hagane's database, verifying the
// server's certificate against CloudNativePG's CA.
func haganeDSN(h *hyperv1.Hagane, user, password string) string {
	u := url.URL{Scheme: schemePostgres, User: url.UserPassword(user, password), Host: haganeDBHost(h) + ":5432",
		Path: "/" + haganeDatabase, RawQuery: "sslmode=verify-full&sslrootcert=" + haganePGCAPath}
	return u.String()
}

// gitdbDSN is a certificate login to gitdb's database: the client
// certificate's Secret is mounted at /etc/gitdb/pg and the server's CA at
// /etc/gitdb/pg-ca, as gitdb's chart mounts them.
func gitdbDSN(h *hyperv1.Hagane, login string) string {
	q := strings.Join([]string{"sslmode=verify-full", "sslrootcert=/etc/gitdb/pg-ca/ca.crt",
		"sslcert=/etc/gitdb/pg/tls.crt", "sslkey=/etc/gitdb/pg/tls.key"}, "&")
	return fmt.Sprintf("postgres://%s@%s:5432/%s?%s", login, haganeDBHost(h), gitdbDatabase, q)
}

// keepSecret creates or updates the Secret name, owned by h, letting fill
// add what's missing to its data. It returns the data.
func (r *HaganeReconciler) keepSecret(ctx context.Context, h *hyperv1.Hagane, name, component string,
	fill func(map[string][]byte) error) (map[string][]byte, error) {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	err := r.upsert(ctx, h, s, component, func() error {
		if s.Data == nil {
			s.Data = map[string][]byte{}
		}
		return fill(s.Data)
	})
	return s.Data, err
}
