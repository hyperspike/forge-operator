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
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"strconv"
	"time"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// gitdbUID runs gitdb's services, as its images and chart do.
const gitdbUID = 10001

// gitdbForge is Hagane's gitdb service account (forge/hagane): its token
// and principal id, from the Secret <name>-gitdb-forge.
type gitdbForge struct {
	secret string
	// signer is what gitdb signs with; nil writes unsigned.
	signer *gitdbSigner
}

// reconcileGitdb deploys gitdb as its chart does, for this install: its
// keys and certificates, the migration, the NodeSet, the routers, the
// reconcilers and a gitdb-operator; then sets up Hagane's service account.
// forge is nil until gitdb is ready for Hagane, with GitdbReady saying why.
func (r *HaganeReconciler) reconcileGitdb(ctx context.Context, h *hyperv1.Hagane) (*gitdbForge, ctrl.Result, error) {
	if err := r.upsertGitdbKeys(ctx, h); err != nil {
		return nil, ctrl.Result{}, err
	}
	signer, err := r.reconcileSigning(ctx, h)
	if err != nil {
		return nil, ctrl.Result{}, err
	}
	defer r.markSigning(ctx, h, signer)
	if err := r.upsertGitdbCerts(ctx, h); err != nil {
		return nil, ctrl.Result{}, err
	}
	done, err := r.runJob(ctx, h, gitdbName(h, "migrate-"+haganeVersionSuffix(gitdbImage(h, "admin"))), "gitdb",
		gitdbMigrateJob(h))
	if err != nil {
		return nil, ctrl.Result{}, err
	}
	switch done {
	case jobFailed:
		r.mark(h, conditionGitdbReady, metav1.ConditionFalse, "MigrationFailed",
			"gitdb's migration failed; see the Job's log, and delete the Job to retry")
		return nil, ctrl.Result{}, nil
	case jobRunning:
		r.mark(h, conditionGitdbReady, metav1.ConditionFalse, reasonProgressing, "migrating gitdb's database")
		return nil, ctrl.Result{}, nil
	}
	forgeSecret := &corev1.Secret{}
	err = r.Get(ctx, client.ObjectKey{Name: gitdbName(h, "forge"), Namespace: h.Namespace}, forgeSecret)
	if client.IgnoreNotFound(err) != nil {
		return nil, ctrl.Result{}, err
	}
	bootstrapped := err == nil && len(forgeSecret.Data[fieldToken]) > 0
	if haganePod(h) {
		ready, err := r.reconcileGitdbPod(ctx, h, bootstrapped, signer)
		if err != nil || !ready {
			return nil, ctrl.Result{}, err
		}
	} else if routers, err := r.upsertGitdbCell(ctx, h, bootstrapped, signer); err != nil {
		return nil, ctrl.Result{}, err
	} else if routers < 1 {
		r.mark(h, conditionGitdbReady, metav1.ConditionFalse, reasonProgressing,
			"waiting for gitdb's nodes, then its routers (gitdb-operator starts the routers once the nodes are up)")
		return nil, ctrl.Result{}, nil
	}
	if !bootstrapped {
		res, err := r.bootstrapGitdb(ctx, h)
		return nil, res, err
	}
	r.mark(h, conditionGitdbReady, metav1.ConditionTrue, "Running", "gitdb is up and Hagane's service account is set up")
	return &gitdbForge{secret: forgeSecret.Name, signer: signer}, ctrl.Result{}, nil
}

// upsertGitdbCell is gitdb's cell: the gitdb-operator, the NodeSet, the
// reconcilers and the routers. It returns the routers available.
func (r *HaganeReconciler) upsertGitdbCell(ctx context.Context, h *hyperv1.Hagane, bootstrapped bool,
	signer *gitdbSigner) (int32, error) {
	if err := r.upsertGitdbOperator(ctx, h); err != nil {
		return 0, err
	}
	if err := r.upsertNodeSet(ctx, h, signer); err != nil {
		return 0, err
	}
	if err := r.upsertGitdbReconciler(ctx, h); err != nil {
		return 0, err
	}
	return r.upsertGitdbRouter(ctx, h, bootstrapped, signer)
}

// upsertGitdbKeys keeps the keys gitdb's chart expects the deployer to
// provide: the routers' SSH host keys and platform KEK (the reconciler
// needs the KEK too), and the nodes' secret-finding key.
func (r *HaganeReconciler) upsertGitdbKeys(ctx context.Context, h *hyperv1.Hagane) error {
	router, err := r.keepSecret(ctx, h, gitdbName(h, "router"), "gitdb", func(d map[string][]byte) error {
		if len(d["platform.kek"]) == 0 {
			k := make([]byte, 32)
			if _, err := rand.Read(k); err != nil {
				return err
			}
			d["platform.kek"] = []byte("v1 " + base64.StdEncoding.EncodeToString(k) + "\n")
		}
		if len(d["ssh_host_ed25519_key"]) == 0 {
			_, key, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				return err
			}
			if d["ssh_host_ed25519_key"], err = pkcs8PEM(key); err != nil {
				return err
			}
		}
		if len(d["ssh_host_ecdsa_key"]) == 0 {
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				return err
			}
			if d["ssh_host_ecdsa_key"], err = pkcs8PEM(key); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if _, err := r.keepSecret(ctx, h, gitdbName(h, "reconciler"), "gitdb", func(d map[string][]byte) error {
		d["platform.kek"] = router["platform.kek"]
		return nil
	}); err != nil {
		return err
	}
	_, err = r.keepSecret(ctx, h, gitdbName(h, "node"), "gitdb", func(d map[string][]byte) error {
		if len(d["secret-finding.key"]) == 0 {
			k := make([]byte, 32)
			if _, err := rand.Read(k); err != nil {
				return err
			}
			d["secret-finding.key"] = []byte(base64.StdEncoding.EncodeToString(k) + "\n")
		}
		return nil
	})
	return err
}

func pkcs8PEM(key any) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// gitdbServiceDNS are the names a Service of the install is reached by.
func gitdbServiceDNS(h *hyperv1.Hagane, svc string) []string {
	return []string{svc, svc + "." + h.Namespace, svc + "." + h.Namespace + ".svc",
		svc + "." + h.Namespace + ".svc.cluster.local"}
}

// upsertGitdbCerts keeps each service's mutual TLS certificate (its
// spiffe:// identity) and Postgres client certificate, and the routers'
// HTTPS and API certificate, all from the install's CAs.
func (r *HaganeReconciler) upsertGitdbCerts(ctx context.Context, h *hyperv1.Hagane) error {
	mtls := []certv1.KeyUsage{certv1.UsageServerAuth, certv1.UsageClientAuth, certv1.UsageDigitalSignature}
	clientAuth := []certv1.KeyUsage{certv1.UsageClientAuth, certv1.UsageDigitalSignature}
	for _, role := range []string{"router", "reconciler"} {
		name := gitdbName(h, role)
		if err := r.upsertHaganeCert(ctx, h, name+"-mtls", "gitdb", haganeCA(h), certv1.CertificateSpec{
			CommonName: name,
			URIs:       []string{fmt.Sprintf("spiffe://%s/%s/%s", gitdbTrustDomain, role, name)},
			Usages:     mtls,
		}); err != nil {
			return err
		}
	}
	for part, login := range map[string]string{"router": "gitdb_router", "reconciler": "gitdb_reconciler",
		gitdbOperatorPart: "gitdb_operator", "migrator": gitdbMigratorRole} {
		if err := r.upsertHaganeCert(ctx, h, gitdbName(h, part)+"-pg", "gitdb", haganePGClient(h),
			certv1.CertificateSpec{CommonName: login, Usages: clientAuth}); err != nil {
			return err
		}
	}
	return r.upsertHaganeCert(ctx, h, gitdbName(h, "router")+"-https", "gitdb", haganeCA(h), certv1.CertificateSpec{
		DNSNames: gitdbServiceDNS(h, gitdbName(h, "router")),
		Usages:   []certv1.KeyUsage{certv1.UsageServerAuth, certv1.UsageDigitalSignature},
	})
}

// gitdbPodSecurity is gitdb's chart's: uid 10001, secrets readable by the
// group through fsGroup and never by others.
func gitdbPodSecurity() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot:        new(true),
		RunAsUser:           new(int64(gitdbUID)),
		RunAsGroup:          new(int64(gitdbUID)),
		FSGroup:             new(int64(gitdbUID)),
		FSGroupChangePolicy: new(corev1.FSGroupChangeOnRootMismatch),
		SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

func gitdbContainerSecurity() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		ReadOnlyRootFilesystem:   new(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

func secretVolume(name, secret string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: secret, DefaultMode: new(int32(0o440))}}}
}

// gitdbService is one of gitdb's services as its chart runs them: its
// mTLS certificate, its Postgres certificate, its secrets and /tmp.
type gitdbService struct {
	part, login string
	mtls        bool
	secret      string
}

func (s gitdbService) volumes(h *hyperv1.Hagane) []corev1.Volume {
	v := []corev1.Volume{
		secretVolume("pg", gitdbName(h, s.part)+"-pg"),
		secretKeyVolume("pg-ca", haganeDBServerCA(h), caCertKey, caCertKey),
		{Name: tmpVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	if s.mtls {
		v = append(v, secretVolume("tls", gitdbName(h, s.part)+"-mtls"))
	}
	if s.secret != "" {
		v = append(v, secretVolume(resSecrets, s.secret))
	}
	return v
}

func (s gitdbService) mounts() []corev1.VolumeMount {
	m := []corev1.VolumeMount{
		{Name: "pg", MountPath: "/etc/gitdb/pg", ReadOnly: true},
		{Name: "pg-ca", MountPath: "/etc/gitdb/pg-ca", ReadOnly: true},
		{Name: tmpVolume, MountPath: tmpDir},
	}
	if s.mtls {
		m = append(m, corev1.VolumeMount{Name: "tls", MountPath: "/etc/gitdb/tls", ReadOnly: true})
	}
	if s.secret != "" {
		m = append(m, corev1.VolumeMount{Name: resSecrets, MountPath: "/etc/gitdb/secrets", ReadOnly: true})
	}
	return m
}

// env is the chart's common env: the instance, metrics, mTLS and the
// Postgres login, and the single-node profile on one node.
func (s gitdbService) env(h *hyperv1.Hagane) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "GITDB_INSTANCE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: fieldPodName}}},
		{Name: "GITDB_TELEMETRY_METRICS_ADDR", Value: ":" + strconv.Itoa(gitdbMetricsPort)},
		{Name: "GITDB_PG_DSN", Value: gitdbDSN(h, s.login)},
	}
	if s.mtls {
		env = append(env,
			corev1.EnvVar{Name: "GITDB_TLS_CA_FILE", Value: "/etc/gitdb/tls/ca.crt"},
			corev1.EnvVar{Name: "GITDB_TLS_CERT_FILE", Value: "/etc/gitdb/tls/tls.crt"},
			corev1.EnvVar{Name: "GITDB_TLS_KEY_FILE", Value: "/etc/gitdb/tls/tls.key"},
			corev1.EnvVar{Name: "GITDB_TLS_TRUST_DOMAIN", Value: gitdbTrustDomain})
	}
	return append(env, gitdbProfileEnv(h)...)
}

func gitdbProfileEnv(h *hyperv1.Hagane) []corev1.EnvVar {
	if gitdbNodes(h) == 1 {
		return []corev1.EnvVar{{Name: "GITDB_PROFILE", Value: "single-node"}}
	}
	return nil
}

func gitdbProbes(c *corev1.Container, period, failures int32) {
	c.ReadinessProbe = &corev1.Probe{
		ProbeHandler:     corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/readyz", Port: intstr.FromString(portMetrics)}},
		PeriodSeconds:    period,
		FailureThreshold: failures,
	}
	c.LivenessProbe = &corev1.Probe{
		ProbeHandler:     corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/livez", Port: intstr.FromString(portMetrics)}},
		PeriodSeconds:    10,
		FailureThreshold: 6,
	}
}

// gitdbMigrateJob runs gitdb-admin migrate up, as gitdb's migrator.
func gitdbMigrateJob(h *hyperv1.Hagane) batchv1.JobSpec {
	s := gitdbService{part: "migrator", login: gitdbMigratorRole}
	return gitdbAdminJob(h, s, []string{"migrate", "up"}, nil, 3)
}

// gitdbAdminJob is a Job running gitdb-admin as login.
func gitdbAdminJob(h *hyperv1.Hagane, s gitdbService, args, command []string, backoff int32) batchv1.JobSpec {
	c := corev1.Container{
		Name:            "gitdb-admin",
		Image:           gitdbImage(h, "admin"),
		Command:         command,
		Args:            args,
		Env:             []corev1.EnvVar{{Name: "GITDB_ADMIN_DSN", Value: gitdbDSN(h, s.login)}},
		SecurityContext: gitdbContainerSecurity(),
		VolumeMounts:    s.mounts(),
	}
	return batchv1.JobSpec{
		BackoffLimit: new(backoff),
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: haganeSelector(h, "gitdb-admin")},
			Spec: corev1.PodSpec{
				RestartPolicy:                corev1.RestartPolicyNever,
				AutomountServiceAccountToken: new(false),
				SecurityContext:              gitdbPodSecurity(),
				ImagePullSecrets:             h.Spec.ImagePullSecrets,
				Containers:                   []corev1.Container{c},
				Volumes:                      s.volumes(h),
			},
		},
	}
}

// upsertNodeSet keeps the NodeSet gitdb-operator runs, as gitdb's chart
// writes it, with the headless Service the nodes reach each other by and
// their PodDisruptionBudget. With signer, the nodes sign.
func (r *HaganeReconciler) upsertNodeSet(ctx context.Context, h *hyperv1.Hagane, signer *gitdbSigner) error {
	name := gitdbName(h, "node")
	sel := map[string]string{appNameLabel: "gitdb-node", "gitdb.hyperspike.io/nodeset": name}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, svc, "gitdb-node", func() error {
		svc.Spec.ClusterIP = corev1.ClusterIPNone
		svc.Spec.PublishNotReadyAddresses = true
		svc.Spec.Selector = sel
		svc.Spec.Ports = []corev1.ServicePort{
			{Name: "control", Port: 7001, TargetPort: intstr.FromInt32(7001)},
			{Name: "bulk", Port: 7002, TargetPort: intstr.FromInt32(7002)},
			{Name: "read", Port: 7003, TargetPort: intstr.FromInt32(7003)},
			{Name: portMetrics, Port: gitdbMetricsPort, TargetPort: intstr.FromInt32(gitdbMetricsPort)},
		}
		return nil
	}); err != nil {
		return err
	}
	if err := r.upsertPDB(ctx, h, name, "gitdb-node", sel); err != nil {
		return err
	}
	quorum := int64(2)
	if gitdbNodes(h) == 1 {
		quorum = 1
	}
	env := []any{map[string]any{fieldName: "GITDB_SECRET_FINDING_KEY_FILE", "value": "/etc/gitdb/shared/secret-finding.key"}}
	for _, e := range append(gitdbProfileEnv(h), signer.nodeSetEnv()...) {
		env = append(env, map[string]any{fieldName: e.Name, "value": e.Value})
	}
	storage := map[string]any{"size": sizeString(haganeSize(h.Spec.Gitdb.Storage.Size))}
	if c := h.Spec.Gitdb.Storage.StorageClassName; c != "" {
		storage["storageClassName"] = c
	}
	pod := map[string]any{
		"labels": map[string]any{appInstanceLabel: h.Name, appPartOfLabel: haganeApp},
	}
	if signer != nil {
		// The nodes read the token at start; a new one rolls them.
		pod["annotations"] = map[string]any{signingHashAnnotation: signer.hash}
	}
	if gitdbNodes(h) > 1 {
		pod["affinity"] = map[string]any{"podAntiAffinity": map[string]any{
			"requiredDuringSchedulingIgnoredDuringExecution": []any{map[string]any{
				"topologyKey":   "kubernetes.io/hostname",
				"labelSelector": map[string]any{"matchLabels": map[string]any{appNameLabel: "gitdb-node", "gitdb.hyperspike.io/nodeset": name}},
			}},
		}}
	}
	if res := h.Spec.Gitdb.Resources; res != nil {
		u, err := runtimeToUnstructured(res)
		if err != nil {
			return err
		}
		pod["resources"] = u
	}
	issuer := func(n string) map[string]any {
		return map[string]any{fieldName: n, "kind": "Issuer", "group": certManagerGroup}
	}
	spec := map[string]any{
		"replicas":    int64(gitdbNodes(h)),
		"version":     h.Spec.Gitdb.Version,
		"image":       gitdbImage(h, "node"),
		"serviceName": name,
		fieldStorage:  storage,
		schemePostgres: map[string]any{
			"hosts":    haganeDBHost(h) + ":5432",
			"database": gitdbDatabase,
			"rootCA":   map[string]any{fieldName: haganeDBServerCA(h), fieldKey: caCertKey},
		},
		"certificates": map[string]any{
			"issuer":       issuer(haganeCA(h)),
			schemePostgres: issuer(haganePGClient(h)),
			"trustDomain":  gitdbTrustDomain,
			"duration":     "24h0m0s",
			"renewBefore":  "8h0m0s",
		},
		"sharedSecret": name,
		"env":          env,
		"gates": map[string]any{
			"before": gitdbName(h, "reconciler"),
			"after":  []any{gitdbName(h, "router")},
			"quorum": quorum,
		},
		"pod": pod,
	}
	if len(h.Spec.ImagePullSecrets) > 0 {
		var ps []any
		for _, s := range h.Spec.ImagePullSecrets {
			ps = append(ps, map[string]any{fieldName: s.Name})
		}
		spec["imagePullSecrets"] = ps
	}
	ns := &unstructured.Unstructured{}
	ns.SetGroupVersionKind(nodeSetGVK)
	ns.SetName(name)
	ns.SetNamespace(h.Namespace)
	if err := r.upsert(ctx, h, ns, "gitdb-node", func() error {
		// gitdb-operator keeps retire in the spec; the rest is the chart's.
		if retire, ok, _ := unstructured.NestedSlice(ns.Object, "spec", "retire"); ok {
			spec["retire"] = retire
		}
		ns.Object["spec"] = spec
		return nil
	}); err != nil {
		return err
	}
	if v, _, _ := unstructured.NestedString(ns.Object, "status", "currentVersion"); v != "" {
		h.Status.GitdbVersion = v
	}
	return nil
}

// runtimeToUnstructured turns a typed value into its JSON form.
func runtimeToUnstructured(v any) (map[string]any, error) {
	return runtime.DefaultUnstructuredConverter.ToUnstructured(v)
}

// gitdbReconcilerContainer is the reconciler's container and its volumes.
func gitdbReconcilerContainer(h *hyperv1.Hagane) (corev1.Container, []corev1.Volume) {
	s := gitdbService{part: "reconciler", login: "gitdb_reconciler", mtls: true, secret: gitdbName(h, "reconciler")}
	c := corev1.Container{
		Name:  "reconciler",
		Image: gitdbImage(h, "reconciler"),
		Env: append(s.env(h),
			corev1.EnvVar{Name: "GITDB_PLATFORM_KEK_FILE", Value: "/etc/gitdb/secrets/platform.kek"}),
		Ports:           []corev1.ContainerPort{{Name: portMetrics, ContainerPort: gitdbMetricsPort}},
		SecurityContext: gitdbContainerSecurity(),
		VolumeMounts:    s.mounts(),
	}
	gitdbProbes(&c, 5, 2)
	return c, s.volumes(h)
}

// upsertGitdbReconciler keeps the reconcilers' Deployment and budget.
func (r *HaganeReconciler) upsertGitdbReconciler(ctx context.Context, h *hyperv1.Hagane) error {
	name := gitdbName(h, "reconciler")
	c, volumes := gitdbReconcilerContainer(h)
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, dep, "gitdb-reconciler", func() error {
		dep.Spec.Replicas = new(gitdbReconcilers(h))
		dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: haganeSelector(h, "gitdb-reconciler")}
		dep.Spec.Strategy = rollingNoUnavailable()
		dep.Spec.Template = gitdbPodTemplate(h, "gitdb-reconciler", volumes, c, "")
		return nil
	}); err != nil {
		return err
	}
	return r.upsertPDB(ctx, h, name, "gitdb-reconciler", haganeSelector(h, "gitdb-reconciler"))
}

// gitdbAuthzEnv points the routers at Hagane's AuthzProvider and policy
// hook, which Hagane serves on <name>-authz with a certificate from the
// internal CA.
func gitdbAuthzEnv(h *hyperv1.Hagane) []corev1.EnvVar {
	addr := haganeAuthz(h) + "." + h.Namespace + ".svc:" + strconv.Itoa(haganeAuthzPort)
	return []corev1.EnvVar{
		{Name: "GITDB_AUTHZ_PROVIDER_ADDR", Value: addr},
		{Name: "GITDB_AUTHZ_PROVIDER_CA_FILE", Value: "/etc/gitdb/tls/ca.crt"},
		{Name: "GITDB_POLICY_HOOK_ADDR", Value: addr},
		{Name: "GITDB_POLICY_HOOK_CA_FILE", Value: "/etc/gitdb/tls/ca.crt"},
	}
}

// gitdbRouterContainer is the router's container and its volumes. Until
// Hagane's service account is set up (withHagane false) the routers
// decide by gitdb's own grants, since Hagane, their authz provider, needs
// that account to start.
func gitdbRouterContainer(h *hyperv1.Hagane, withHagane bool) (corev1.Container, []corev1.Volume) {
	name := gitdbName(h, "router")
	s := gitdbService{part: "router", login: "gitdb_router", mtls: true, secret: name}
	env := append(s.env(h),
		corev1.EnvVar{Name: "GITDB_HTTPS_LISTEN", Value: ":" + strconv.Itoa(gitdbHTTPSPort)},
		corev1.EnvVar{Name: "GITDB_SSH_LISTEN", Value: ":" + strconv.Itoa(gitdbSSHPort)},
		corev1.EnvVar{Name: "GITDB_API_LISTEN", Value: ":" + strconv.Itoa(gitdbAPIPort)},
		corev1.EnvVar{Name: "GITDB_HTTPS_CERT_FILE", Value: "/etc/gitdb/https/tls.crt"},
		corev1.EnvVar{Name: "GITDB_HTTPS_KEY_FILE", Value: "/etc/gitdb/https/tls.key"},
		corev1.EnvVar{Name: "GITDB_SSH_HOST_KEY_FILES", Value: "/etc/gitdb/secrets/ssh_host_ed25519_key,/etc/gitdb/secrets/ssh_host_ecdsa_key"},
		corev1.EnvVar{Name: "GITDB_PLATFORM_KEK_FILE", Value: "/etc/gitdb/secrets/platform.kek"},
		corev1.EnvVar{Name: "GITDB_DRAIN_DELAY", Value: "10s"},
		corev1.EnvVar{Name: "GITDB_DRAIN_TIMEOUT", Value: "2m"},
	)
	if withHagane {
		env = append(env, gitdbAuthzEnv(h)...)
	}
	c := corev1.Container{
		Name:  "router",
		Image: gitdbImage(h, "router"),
		Env:   env,
		Ports: []corev1.ContainerPort{
			{Name: schemeHTTPS, ContainerPort: gitdbHTTPSPort},
			{Name: portSSH, ContainerPort: gitdbSSHPort},
			{Name: "api", ContainerPort: gitdbAPIPort},
			{Name: portMetrics, ContainerPort: gitdbMetricsPort},
		},
		SecurityContext: gitdbContainerSecurity(),
		VolumeMounts:    append(s.mounts(), corev1.VolumeMount{Name: schemeHTTPS, MountPath: "/etc/gitdb/https", ReadOnly: true}),
	}
	gitdbProbes(&c, 2, 1)
	return c, append(s.volumes(h), secretVolume(schemeHTTPS, name+"-https"))
}

// upsertGitdbRouter keeps the routers' Deployment, Service and budget. The
// Deployment is made paused, as gitdb's chart makes it: gitdb-operator
// unpauses it once the nodes are up, and pauses it for upgrades, so the
// operator leaves paused alone after that. It returns the routers
// available. With signer, the routers list its keys.
func (r *HaganeReconciler) upsertGitdbRouter(ctx context.Context, h *hyperv1.Hagane, withHagane bool,
	signer *gitdbSigner) (int32, error) {
	name := gitdbName(h, "router")
	c, volumes := gitdbRouterContainer(h, withHagane)
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, dep, "gitdb-router", func() error {
		if dep.CreationTimestamp.IsZero() {
			dep.Spec.Paused = true
		}
		dep.Spec.Replicas = new(gitdbRouters(h))
		dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: haganeSelector(h, "gitdb-router")}
		dep.Spec.Strategy = rollingNoUnavailable()
		dep.Spec.Template = gitdbPodTemplate(h, "gitdb-router", volumes, c, "")
		dep.Spec.Template.Spec.TerminationGracePeriodSeconds = new(int64(150))
		addGitdbSigning(&dep.Spec.Template.Spec, signer, h, gitdbImage(h, "router"), "", "router")
		if signer != nil {
			dep.Spec.Template.Annotations[signingHashAnnotation] = signer.hash
		}
		return nil
	}); err != nil {
		return 0, err
	}
	if err := r.upsertGitdbRouterService(ctx, h, haganeSelector(h, "gitdb-router")); err != nil {
		return 0, err
	}
	if err := r.upsertPDB(ctx, h, name, "gitdb-router", haganeSelector(h, "gitdb-router")); err != nil {
		return 0, err
	}
	return dep.Status.AvailableReplicas, nil
}

// upsertGitdbRouterService keeps the routers' Service, on the pods sel
// picks: the routers' Deployment, or the one pod.
func (r *HaganeReconciler) upsertGitdbRouterService(ctx context.Context, h *hyperv1.Hagane, sel map[string]string) error {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: gitdbName(h, "router"), Namespace: h.Namespace}}
	return r.upsert(ctx, h, svc, "gitdb-router", func() error {
		svc.Spec.Selector = sel
		svc.Spec.Ports = []corev1.ServicePort{
			{Name: schemeHTTPS, Port: 443, TargetPort: intstr.FromString(schemeHTTPS)},
			{Name: portSSH, Port: 22, TargetPort: intstr.FromString(portSSH)},
			{Name: "api", Port: gitdbAPIPort, TargetPort: intstr.FromString("api")},
		}
		return nil
	})
}

func rollingNoUnavailable() appsv1.DeploymentStrategy {
	return appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{MaxSurge: new(intstr.FromInt32(1)), MaxUnavailable: new(intstr.FromInt32(0))}}
}

// gitdbPodTemplate is a gitdb service's pod, spread over hosts.
func gitdbPodTemplate(h *hyperv1.Hagane, component string, volumes []corev1.Volume, c corev1.Container,
	serviceAccount string) corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      haganeLabels(h, component),
			Annotations: map[string]string{"gitdb.hyperspike.io/version": h.Spec.Gitdb.Version},
		},
		Spec: corev1.PodSpec{
			ServiceAccountName:           serviceAccount,
			AutomountServiceAccountToken: new(serviceAccount != ""),
			SecurityContext:              gitdbPodSecurity(),
			ImagePullSecrets:             h.Spec.ImagePullSecrets,
			TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
				MaxSkew: 1, TopologyKey: "kubernetes.io/hostname", WhenUnsatisfiable: corev1.ScheduleAnyway,
				LabelSelector: &metav1.LabelSelector{MatchLabels: haganeSelector(h, component)},
			}},
			Containers: []corev1.Container{c},
			Volumes:    volumes,
		},
	}
}

// upsertPDB keeps a budget of one unavailable pod.
func (r *HaganeReconciler) upsertPDB(ctx context.Context, h *hyperv1.Hagane, name, component string, sel map[string]string) error {
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	return r.upsert(ctx, h, pdb, component, func() error {
		pdb.Spec.MaxUnavailable = new(intstr.FromInt32(1))
		pdb.Spec.Selector = &metav1.LabelSelector{MatchLabels: sel}
		return nil
	})
}

// gitdbOperatorRules are gitdb's chart's Role for gitdb-operator: the
// NodeSet, the nodes' pods, disks and certificates, the upgrade gates on
// the reconcilers' and routers' Deployments, and its lease.
var gitdbOperatorRules = []rbacv1.PolicyRule{
	{APIGroups: []string{"gitdb.hyperspike.io"}, Resources: []string{"nodesets"}, Verbs: []string{verbGet, verbList, verbWatch, verbUpdate, verbPatch}},
	{APIGroups: []string{"gitdb.hyperspike.io"}, Resources: []string{"nodesets/status"}, Verbs: []string{verbGet, verbUpdate, verbPatch}},
	{APIGroups: []string{""}, Resources: []string{"pods", "persistentvolumeclaims"}, Verbs: []string{verbGet, verbList, verbWatch, verbCreate, verbDelete, verbPatch}},
	{APIGroups: []string{""}, Resources: []string{resSecrets}, Verbs: []string{verbDelete}},
	{APIGroups: []string{certManagerGroup}, Resources: []string{"certificates"}, Verbs: []string{verbGet, verbList, verbWatch, verbCreate, verbUpdate, verbDelete}},
	{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{verbGet, verbList, verbWatch, verbPatch}},
	{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{verbGet, verbList, verbWatch, verbCreate, verbUpdate, verbPatch, verbDelete}},
	{APIGroups: []string{"", "events.k8s.io"}, Resources: []string{"events"}, Verbs: []string{verbCreate, verbPatch}},
}

// gitdbOperatorClusterName names the cluster-scoped role of a Hagane's
// gitdb-operator, which reads whether a node's disk and host still exist.
func gitdbOperatorClusterName(h *hyperv1.Hagane) string {
	return h.Namespace + "-" + gitdbName(h, gitdbOperatorPart)
}

// haganeClusterScoped are the objects a Hagane can't own, deleted by its
// finalizer.
func haganeClusterScoped(h *hyperv1.Hagane) []client.Object {
	n := gitdbOperatorClusterName(h)
	return []client.Object{
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: n}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: n}},
	}
}

// upsertGitdbOperator keeps the install's gitdb-operator: its account and
// roles, and its Deployment, logging into gitdb's database as
// gitdb_operator to make each node's login.
func (r *HaganeReconciler) upsertGitdbOperator(ctx context.Context, h *hyperv1.Hagane) error {
	name := gitdbName(h, gitdbOperatorPart)
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, sa, "gitdb-operator", func() error { return nil }); err != nil {
		return err
	}
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, role, "gitdb-operator", func() error {
		role.Rules = gitdbOperatorRules
		return nil
	}); err != nil {
		return err
	}
	subject := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: name, Namespace: h.Namespace}}
	rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, rb, "gitdb-operator", func() error {
		rb.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindRole, Name: name}
		rb.Subjects = subject
		return nil
	}); err != nil {
		return err
	}
	// Cluster-scoped, so not owned: the finalizer deletes them.
	cn := gitdbOperatorClusterName(h)
	cr := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: cn}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, cr, func() error {
		cr.Labels = haganeLabels(h, "gitdb-operator")
		cr.Rules = []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"persistentvolumes", "nodes"},
			Verbs: []string{verbGet, verbList, verbWatch}}}
		return nil
	}); err != nil {
		return fmt.Errorf("ClusterRole %s: %w", cn, err)
	}
	crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: cn}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, crb, func() error {
		crb.Labels = haganeLabels(h, "gitdb-operator")
		crb.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: cn}
		crb.Subjects = subject
		return nil
	}); err != nil {
		return fmt.Errorf("ClusterRoleBinding %s: %w", cn, err)
	}
	s := gitdbService{part: gitdbOperatorPart, login: "gitdb_operator"}
	c := corev1.Container{
		Name:  gitdbOperatorPart,
		Image: gitdbImage(h, gitdbOperatorPart),
		Env: append([]corev1.EnvVar{
			{Name: "GITDB_INSTANCE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: fieldPodName}}},
			{Name: "GITDB_TELEMETRY_METRICS_ADDR", Value: ":" + strconv.Itoa(gitdbMetricsPort)},
			{Name: "GITDB_PG_DSN", Value: gitdbDSN(h, "gitdb_operator")},
			{Name: "GITDB_MANAGE_NODE_LOGINS", Value: "true"},
			{Name: "GITDB_RESYNC", Value: "15s"},
			{Name: "GITDB_LEADER_ELECTION", Value: "false"},
			{Name: "GITDB_NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}},
		}, gitdbProfileEnv(h)...),
		Ports:           []corev1.ContainerPort{{Name: portMetrics, ContainerPort: gitdbMetricsPort}},
		SecurityContext: gitdbContainerSecurity(),
		VolumeMounts:    s.mounts(),
	}
	gitdbProbes(&c, 5, 2)
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}}
	return r.upsert(ctx, h, dep, "gitdb-operator", func() error {
		dep.Spec.Replicas = new(int32(1))
		dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: haganeSelector(h, "gitdb-operator")}
		dep.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
		dep.Spec.Template = gitdbPodTemplate(h, "gitdb-operator", s.volumes(h), c, name)
		dep.Spec.Template.Spec.TopologySpreadConstraints = nil
		return nil
	})
}

// jobState is how a Job the reconciler runs stands.
type jobState int

const (
	jobRunning jobState = iota
	jobSucceeded
	jobFailed
)

// runJob creates the Job name with spec once, and says how it stands. A
// Job's spec can't change, so a finished one is kept, and a failed one
// stays until someone deletes it to retry.
func (r *HaganeReconciler) runJob(ctx context.Context, h *hyperv1.Hagane, name, component string, spec batchv1.JobSpec) (jobState, error) {
	job := &batchv1.Job{}
	err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: h.Namespace}, job)
	if apierrors.IsNotFound(err) {
		job = &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace}, Spec: spec}
		if err := r.haganeOwn(h, job, component); err != nil {
			return jobRunning, err
		}
		if err := r.Create(ctx, job); err != nil {
			return jobRunning, fmt.Errorf("job %s: %w", name, err)
		}
		r.Recorder.Eventf(h, nil, corev1.EventTypeNormal, "JobCreated", "Job", "running %s", name)
		return jobRunning, nil
	}
	if err != nil {
		return jobRunning, err
	}
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return jobSucceeded, nil
		case batchv1.JobFailed:
			return jobFailed, nil
		}
	}
	if job.Annotations[jobStuckAnnotation] != "" {
		return jobFailed, nil
	}
	reason, stuck, err := r.jobStuck(ctx, job, time.Now())
	if err != nil || !stuck {
		return jobRunning, err
	}
	// Failed, with the pod's reason; activeDeadlineSeconds makes Kubernetes
	// end its pod and mark the Job failed too.
	patch := client.MergeFrom(job.DeepCopy())
	if job.Annotations == nil {
		job.Annotations = map[string]string{}
	}
	job.Annotations[jobStuckAnnotation] = reason
	job.Spec.ActiveDeadlineSeconds = new(int64(time.Since(job.CreationTimestamp.Time).Seconds()) + 1)
	if err := r.Patch(ctx, job, patch); err != nil {
		return jobRunning, fmt.Errorf("job %s: %w", name, err)
	}
	r.Recorder.Eventf(h, nil, corev1.EventTypeWarning, "JobStuck", "Job", "%s: %s", name, reason)
	return jobFailed, nil
}

// jobStuckAnnotation holds why a Job's pod never started, once the
// reconciler has failed it for that.
const jobStuckAnnotation = "hyperspike.io/stuck"

// jobStartDeadline is how long a Job's pod may take to start: pulling its
// image or being scheduled. A Job's run may be long (a migration); its
// start shouldn't be.
const jobStartDeadline = 10 * time.Minute

// podWaitingReasons are the reasons a container waits that a retry of the
// same pod won't mend.
var podWaitingReasons = map[string]bool{"ErrImagePull": true, "ImagePullBackOff": true, "InvalidImageName": true,
	"CreateContainerConfigError": true, "CreateContainerError": true}

// jobStuck says whether job, older than jobStartDeadline, has no pod that
// started, and why: an image it can't pull, a pod that can't be scheduled,
// or no pod at all.
func (r *HaganeReconciler) jobStuck(ctx context.Context, job *batchv1.Job, now time.Time) (string, bool, error) {
	// A Job without a creation time (never from an API server) isn't
	// judged.
	if job.CreationTimestamp.IsZero() || now.Sub(job.CreationTimestamp.Time) < jobStartDeadline {
		return "", false, nil
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{batchv1.JobNameLabel: job.Name}); err != nil {
		return "", false, err
	}
	if len(pods.Items) == 0 {
		return fmt.Sprintf("no pod started in %s", jobStartDeadline), true, nil
	}
	reason := ""
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase != corev1.PodPending {
			return "", false, nil
		}
		for _, cs := range append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
			if w := cs.State.Waiting; w != nil && podWaitingReasons[w.Reason] {
				reason = fmt.Sprintf("its pod's container %s can't start: %s", cs.Name, w.Reason)
				if w.Message != "" {
					reason += " (" + truncate(w.Message, 200) + ")"
				}
			}
		}
		for _, c := range pod.Status.Conditions {
			if reason == "" && c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
				reason = "its pod can't be scheduled: " + truncate(c.Message, 200)
			}
		}
	}
	if reason == "" {
		reason = fmt.Sprintf("its pod is still pending after %s", jobStartDeadline)
	}
	return reason, true, nil
}

// jobStuckDetail is ", because <why>" for a Job failed for never
// starting, or "".
func (r *HaganeReconciler) jobStuckDetail(ctx context.Context, h *hyperv1.Hagane, name string) string {
	job := &batchv1.Job{}
	if err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: h.Namespace}, job); err != nil {
		return ""
	}
	if why := job.Annotations[jobStuckAnnotation]; why != "" {
		return ", because " + why
	}
	return ""
}

// conditionMessage is condition's message, or "".
func conditionMessage(h *hyperv1.Hagane, condition string) string {
	if c := meta.FindStatusCondition(h.Status.Conditions, condition); c != nil {
		return c.Message
	}
	return ""
}
