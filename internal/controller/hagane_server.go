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
	"maps"
	"slices"
	"strconv"
	"strings"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// haganeUID runs Hagane: its image is distroless, as nonroot.
const haganeUID = 65532

// haganeConfigHash is the pod annotation that rolls Hagane when one of
// its Secrets changes.
const haganeConfigHash = "hagane.hyperspike.io/config-hash"

func haganePodSecurity() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot:   new(true),
		RunAsUser:      new(int64(haganeUID)),
		RunAsGroup:     new(int64(haganeUID)),
		FSGroup:        new(int64(haganeUID)),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// secretKeyVolume mounts only key of secret, as path: CloudNativePG's CA
// Secret holds the CA's key too, which no pod should see.
func secretKeyVolume(name, secret, key, path string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		SecretName: secret, DefaultMode: new(int32(0o440)), Items: []corev1.KeyToPath{{Key: key, Path: path}}}}}
}

func secretEnv(name, secret, key string) corev1.EnvVar {
	return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: key}}}
}

// haganeDBEnv are the DSNs, from <name>-db.
func haganeDBEnv(h *hyperv1.Hagane) []corev1.EnvVar {
	return []corev1.EnvVar{
		secretEnv("HAGANE_DATABASE_URL", haganeDBSecret(h), "app-url"),
		secretEnv("HAGANE_MIGRATE_DATABASE_URL", haganeDBSecret(h), "migrate-url"),
	}
}

func haganeContainerSecurity() *corev1.SecurityContext {
	return gitdbContainerSecurity()
}

// haganeMigrateJob runs hagane migrate, as the database's owner, and then
// setup-roles, which gives hagane_app its password. The image has no shell,
// so migrate is an init container.
func haganeMigrateJob(h *hyperv1.Hagane) batchv1.JobSpec {
	mounts := []corev1.VolumeMount{
		{Name: "pg-ca", MountPath: "/etc/hagane/pg-ca", ReadOnly: true},
		{Name: "db", MountPath: "/etc/hagane/db", ReadOnly: true},
		{Name: tmpVolume, MountPath: tmpDir},
	}
	env := haganeDBEnv(h)
	if haganeGraphOn(h) {
		env = append(env, secretEnv("HAGANE_GRAPH_MIGRATE_DATABASE_URL", haganeDBSecret(h), "graph-migrate-url"))
	}
	volumes := make([]corev1.Volume, 0, 4)
	volumes = append(volumes, secretKeyVolume("pg-ca", haganeDBServerCA(h), caCertKey, caCertKey),
		corev1.Volume{Name: tmpVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	env, mounts, volumes = haganeTrustCA(h, env, mounts, volumes)
	c := func(name string, args ...string) corev1.Container {
		return corev1.Container{
			Name: name, Image: haganeImage(h), Args: args, Env: env,
			SecurityContext: haganeContainerSecurity(), VolumeMounts: mounts,
		}
	}
	graphArgs, graphKeys := graphSetupArgs(h)
	db := secretKeyVolume("db", haganeDBSecret(h), "app-password", "app-password")
	for _, k := range graphKeys {
		db.Secret.Items = append(db.Secret.Items, corev1.KeyToPath{Key: k, Path: k})
	}
	return batchv1.JobSpec{
		BackoffLimit: new(int32(3)),
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: haganeSelector(h, "hagane-migrate")},
			Spec: corev1.PodSpec{
				RestartPolicy:                corev1.RestartPolicyNever,
				AutomountServiceAccountToken: new(false),
				SecurityContext:              haganePodSecurity(),
				ImagePullSecrets:             h.Spec.ImagePullSecrets,
				InitContainers:               []corev1.Container{c("migrate", "migrate")},
				Containers: []corev1.Container{c("setup-roles", append([]string{"setup-roles",
					"--app-password-file", "/etc/hagane/db/app-password"}, graphArgs...)...)},
				Volumes: append(volumes, db),
			},
		},
	}
}

// haganeMigrateJobName is the migrate Job of image: one per image, and
// another when the graph is on, whose database it migrates too and whose
// logins it makes.
func haganeMigrateJobName(h *hyperv1.Hagane, image string) string {
	if haganeGraphOn(h) {
		image += "|graph"
	}
	return h.Name + "-migrate-" + haganeVersionSuffix(image)
}

// reconcileHaganeMigration runs the migrate Job of the image, one per
// image, and once it has succeeded deletes the earlier ones: a failed Job
// stays until the next one succeeds. Migrated follows it.
func (r *HaganeReconciler) reconcileHaganeMigration(ctx context.Context, h *hyperv1.Hagane) (bool, error) {
	db := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Name: haganeDBSecret(h), Namespace: h.Namespace}, db); err != nil {
		if apierrors.IsNotFound(err) {
			r.mark(h, conditionMigrated, metav1.ConditionFalse, reasonProgressing,
				"waiting for CloudNativePG's owner Secret "+haganeDBCluster(h)+"-app")
			return false, nil
		}
		return false, err
	}
	name := haganeMigrateJobName(h, haganeImage(h))
	state, err := r.runJob(ctx, h, name, "hagane-migrate", haganeMigrateJob(h))
	if err != nil {
		return false, err
	}
	switch state {
	case jobRunning:
		r.mark(h, conditionMigrated, metav1.ConditionFalse, reasonProgressing, "migrating Hagane's database for "+haganeImage(h))
		return false, nil
	case jobFailed:
		r.mark(h, conditionMigrated, metav1.ConditionFalse, "MigrationFailed",
			"the Job "+name+" failed"+r.jobStuckDetail(ctx, h, name)+"; see its log, and delete it to retry")
		return false, nil
	}
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(h.Namespace), client.MatchingLabels(haganeSelector(h, "hagane-migrate"))); err != nil {
		return false, err
	}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		if j.Name != name && metav1.IsControlledBy(j, h) {
			if err := client.IgnoreNotFound(r.Delete(ctx, j, client.PropagationPolicy(metav1.DeletePropagationBackground))); err != nil {
				return false, err
			}
		}
	}
	r.mark(h, conditionMigrated, metav1.ConditionTrue, "Migrated", "Hagane's database is migrated for "+haganeImage(h))
	return true, nil
}

// haganeEnvNames are the variables the operator sets, which spec.env
// can't override.
func haganeOperatorEnv(env []corev1.EnvVar, extra []corev1.EnvVar) []corev1.EnvVar {
	for _, e := range extra {
		if !slices.ContainsFunc(env, func(o corev1.EnvVar) bool { return o.Name == e.Name }) {
			env = append(env, e)
		}
	}
	return env
}

// haganeServerPod is Hagane's pod: hagane serve with the install's
// settings and the Secrets they come from.
func haganeServerPod(h *hyperv1.Hagane, hash string) corev1.PodTemplateSpec {
	router := gitdbName(h, "router")
	routerHost := router + "." + h.Namespace + ".svc"
	env := append(haganeDBEnv(h),
		corev1.EnvVar{Name: "HAGANE_ADDR", Value: ":" + strconv.Itoa(haganeHTTPPort)},
		corev1.EnvVar{Name: "HAGANE_METRICS_LISTEN", Value: ":" + strconv.Itoa(haganeMetricsPort)},
		corev1.EnvVar{Name: "HAGANE_AUTHZ_LISTEN", Value: ":" + strconv.Itoa(haganeAuthzPort)},
		corev1.EnvVar{Name: "HAGANE_AUTHZ_TLS_CERT", Value: "/etc/hagane/authz/tls.crt"},
		corev1.EnvVar{Name: "HAGANE_AUTHZ_TLS_KEY", Value: "/etc/hagane/authz/tls.key"},
		// The issuer's keys, for gitdb's routers, which can't reach
		// HAGANE_BASE_URL from inside the cluster: TLS with the authz
		// certificate.
		corev1.EnvVar{Name: "HAGANE_ISSUER_LISTEN", Value: ":" + strconv.Itoa(haganeIssuerPort)},
		corev1.EnvVar{Name: "HAGANE_BASE_URL", Value: haganeURL(h)},
		corev1.EnvVar{Name: "HAGANE_OPERATOR", Value: "forge-operator"},
		corev1.EnvVar{Name: "HAGANE_GITDB_ADDR", Value: routerHost + ":" + strconv.Itoa(gitdbAPIPort)},
		secretEnv("HAGANE_GITDB_TOKEN", gitdbName(h, "forge"), fieldToken),
		secretEnv("HAGANE_GITDB_FORGE_ID", gitdbName(h, "forge"), "principal"),
		// The authz certificate's ca.crt is the internal CA, which signs
		// the router's certificate too.
		corev1.EnvVar{Name: "HAGANE_GITDB_CA_FILE", Value: "/etc/hagane/authz/ca.crt"},
		corev1.EnvVar{Name: "HAGANE_GITDB_GIT_URL", Value: "https://" + routerHost},
		corev1.EnvVar{Name: "HAGANE_GITDB_POLICY_HOOK", Value: "1"},
		corev1.EnvVar{Name: "HAGANE_EXPORT_DIR", Value: "/var/lib/hagane/export"},
	)
	mounts := []corev1.VolumeMount{
		{Name: "pg-ca", MountPath: "/etc/hagane/pg-ca", ReadOnly: true},
		{Name: "authz", MountPath: "/etc/hagane/authz", ReadOnly: true},
		{Name: tmpVolume, MountPath: tmpDir},
		{Name: "export", MountPath: "/var/lib/hagane/export"},
	}
	volumes := []corev1.Volume{
		secretKeyVolume("pg-ca", haganeDBServerCA(h), caCertKey, caCertKey),
		secretVolume("authz", haganeAuthz(h)),
		{Name: tmpVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "export", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	if host := spiffePrivateHost(h); host != "" {
		// SPIRE's discovery provider in the cluster: a private address
		// Hagane may fetch the trust domain's keys from, and no other.
		env = append(env, corev1.EnvVar{Name: "HAGANE_SPIFFE_PRIVATE_HOSTS", Value: host})
	}
	if haganeValkeyOn(h) {
		env = append(env,
			corev1.EnvVar{Name: "HAGANE_VALKEY_URL", Value: "valkey://" + haganeValkey(h) + "." + h.Namespace + ".svc:6379"},
			corev1.EnvVar{Name: "HAGANE_VALKEY_PASSWORD_FILE", Value: "/etc/hagane/valkey/password"})
		mounts = append(mounts, corev1.VolumeMount{Name: "valkey", MountPath: "/etc/hagane/valkey", ReadOnly: true})
		volumes = append(volumes, secretKeyVolume("valkey", haganeValkey(h), PASSWORD, PASSWORD))
	}
	var envFrom []corev1.EnvFromSource
	if b := h.Spec.Blobs; b != nil {
		env = append(env, corev1.EnvVar{Name: "HAGANE_BLOB_URL", Value: b.URL})
		if b.Endpoint != "" {
			env = append(env, corev1.EnvVar{Name: "HAGANE_BLOB_S3_ENDPOINT", Value: b.Endpoint})
		}
		if b.PathStyle {
			env = append(env, corev1.EnvVar{Name: "HAGANE_BLOB_S3_PATH_STYLE", Value: "1"})
		}
		if b.CredentialsSecret != nil {
			envFrom = append(envFrom, corev1.EnvFromSource{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: *b.CredentialsSecret}})
		}
	} else {
		env = append(env, corev1.EnvVar{Name: "HAGANE_BLOB_URL", Value: "file:///var/lib/hagane/blobs"})
		mounts = append(mounts, corev1.VolumeMount{Name: "blobs", MountPath: "/var/lib/hagane/blobs"})
		volumes = append(volumes, corev1.Volume{Name: "blobs", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: haganeBlobs(h)}}})
	}
	if l := h.Spec.Licence; l != nil {
		env = append(env, corev1.EnvVar{Name: "HAGANE_LICENCE_FILE", Value: "/etc/hagane/licence/licence"})
		mounts = append(mounts, corev1.VolumeMount{Name: "licence", MountPath: "/etc/hagane/licence", ReadOnly: true})
		volumes = append(volumes, secretKeyVolume("licence", l.Name, "licence", "licence"))
	}
	if bao := h.Spec.Secrets.Bao; bao != nil {
		env = append(env,
			corev1.EnvVar{Name: "HAGANE_BAO_ADDR", Value: bao.Address},
			corev1.EnvVar{Name: "HAGANE_BAO_TOKEN_FILE", Value: "/etc/hagane/bao/token"})
		if bao.TransitMount != "" {
			env = append(env, corev1.EnvVar{Name: "HAGANE_BAO_TRANSIT_MOUNT", Value: bao.TransitMount})
		}
		if bao.TransitKey != "" {
			env = append(env, corev1.EnvVar{Name: "HAGANE_BAO_TRANSIT_KEY", Value: bao.TransitKey})
		}
		mounts = append(mounts, corev1.VolumeMount{Name: "bao", MountPath: "/etc/hagane/bao", ReadOnly: true})
		volumes = append(volumes, secretKeyVolume("bao", bao.TokenSecret.Name, bao.TokenSecret.Key, fieldToken))
		if ca := bao.CASecret; ca != nil {
			env = append(env, corev1.EnvVar{Name: "HAGANE_BAO_CA_FILE", Value: "/etc/hagane/bao-ca/" + caCertKey})
			mounts = append(mounts, corev1.VolumeMount{Name: "bao-ca", MountPath: "/etc/hagane/bao-ca", ReadOnly: true})
			volumes = append(volumes, secretKeyVolume("bao-ca", ca.Name, ca.Key, caCertKey))
		}
	} else {
		// 0400, which the pod's fsGroup mounts as 0440: Hagane takes a
		// group-readable key file, and nothing more open.
		env = append(env, corev1.EnvVar{Name: "HAGANE_SECRETS_KEY_FILE", Value: "/etc/hagane/key/secrets.key"})
		mounts = append(mounts, corev1.VolumeMount{Name: fieldKey, MountPath: "/etc/hagane/key", ReadOnly: true})
		key := secretKeyVolume(fieldKey, haganeKeySecret(h), "secrets.key", "secrets.key")
		key.Secret.DefaultMode = new(int32(0o400))
		volumes = append(volumes, key)
	}
	env = append(env, haganeRegistryEnv(h)...)
	env = append(env, haganeGraphEnv(h)...)
	env = append(env, haganeMailEnv(h)...)
	env, mounts, volumes = haganeTrustCA(h, env, mounts, volumes)
	if len(h.Spec.WebhookHosts) > 0 {
		// Delivered by serve's webhook worker; never the blanket
		// HAGANE_WEBHOOK_ALLOW_PRIVATE.
		env = append(env, corev1.EnvVar{Name: "HAGANE_WEBHOOK_ALLOWED_HOSTS", Value: strings.Join(h.Spec.WebhookHosts, ",")})
	}
	env = haganeOperatorEnv(env, h.Spec.Env)
	c := corev1.Container{
		Name:    haganeApp,
		Image:   haganeImage(h),
		Args:    []string{"serve"},
		Env:     env,
		EnvFrom: envFrom,
		Ports: []corev1.ContainerPort{
			{Name: httpPortName, ContainerPort: haganeHTTPPort},
			{Name: "authz", ContainerPort: haganeAuthzPort},
			{Name: haganeIssuerPortName, ContainerPort: haganeIssuerPort},
			{Name: portMetrics, ContainerPort: haganeMetricsPort},
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/readyz", Port: intstr.FromString(portMetrics)}},
			PeriodSeconds: 5, FailureThreshold: 3,
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromString(portMetrics)}},
			PeriodSeconds: 10, FailureThreshold: 6,
		},
		SecurityContext: haganeContainerSecurity(),
		VolumeMounts:    mounts,
	}
	if h.Spec.Resources != nil {
		c.Resources = *h.Spec.Resources
	}
	ann := maps.Clone(h.Spec.PodAnnotations)
	if ann == nil {
		ann = map[string]string{}
	}
	ann[haganeConfigHash] = hash
	labels := haganeLabels(h, haganeApp)
	labels[haganeServeLabel] = labelTrue
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: ann},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: new(false),
			SecurityContext:              haganePodSecurity(),
			ImagePullSecrets:             h.Spec.ImagePullSecrets,
			NodeSelector:                 h.Spec.NodeSelector,
			Tolerations:                  h.Spec.Tolerations,
			Affinity:                     h.Spec.Affinity,
			Containers:                   []corev1.Container{c},
			Volumes:                      volumes,
		},
	}
}

// haganeInputSecrets are the Secrets Hagane's pods read, whose changes
// roll them.
func haganeInputSecrets(h *hyperv1.Hagane) []string {
	s := []string{haganeDBSecret(h), gitdbName(h, "forge")}
	if haganeValkeyOn(h) {
		s = append(s, haganeValkey(h))
	}
	if h.Spec.Secrets.Bao != nil {
		s = append(s, h.Spec.Secrets.Bao.TokenSecret.Name)
		if ca := h.Spec.Secrets.Bao.CASecret; ca != nil {
			s = append(s, ca.Name)
		}
	} else {
		s = append(s, haganeKeySecret(h))
	}
	if h.Spec.Licence != nil {
		s = append(s, h.Spec.Licence.Name)
	}
	if b := h.Spec.Blobs; b != nil && b.CredentialsSecret != nil {
		s = append(s, b.CredentialsSecret.Name)
	}
	if h.Spec.SMTP != nil {
		s = append(s, haganeSMTP(h))
	}
	if h.Spec.TrustCA != nil {
		s = append(s, h.Spec.TrustCA.Name)
	}
	return s
}

// haganeTrustDir is where spec.trustCA's ca.crt is mounted.
const haganeTrustDir = "/etc/hagane/trust-ca"

// haganeTrustCA mounts spec.trustCA's ca.crt, when it is set, and adds its
// directory to the ones Go reads CAs from. On Linux Go reads SSL_CERT_DIR's
// directories (colon-separated) as well as its default bundle file, so the
// image's public roots stay trusted; SSL_CERT_FILE would replace them.
func haganeTrustCA(h *hyperv1.Hagane, env []corev1.EnvVar, mounts []corev1.VolumeMount,
	volumes []corev1.Volume) ([]corev1.EnvVar, []corev1.VolumeMount, []corev1.Volume) {
	ca := h.Spec.TrustCA
	if ca == nil {
		return env, mounts, volumes
	}
	env = append(env, corev1.EnvVar{Name: "SSL_CERT_DIR", Value: "/etc/ssl/certs:" + haganeTrustDir})
	mounts = append(mounts, corev1.VolumeMount{Name: "trust-ca", MountPath: haganeTrustDir, ReadOnly: true})
	volumes = append(volumes, secretKeyVolume("trust-ca", ca.Name, caCertKey, caCertKey))
	return env, mounts, volumes
}

// haganeSecretsHash hashes the input Secrets' data; a missing one counts
// as empty.
func (r *HaganeReconciler) haganeSecretsHash(ctx context.Context, h *hyperv1.Hagane) (string, error) {
	return r.secretsHash(ctx, h, haganeInputSecrets(h)...)
}

// secretsHash hashes the data of the Secrets names; a missing one counts
// as empty.
func (r *HaganeReconciler) secretsHash(ctx context.Context, h *hyperv1.Hagane, names ...string) (string, error) {
	var b strings.Builder
	for _, name := range names {
		s := &corev1.Secret{}
		err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: h.Namespace}, s)
		if client.IgnoreNotFound(err) != nil {
			return "", err
		}
		b.WriteString(name + "=" + hashSecretData(s.Data) + ";")
	}
	return shortHash([]byte(b.String())), nil
}

// upsertHaganeServer keeps Hagane's Deployment, its authz certificate,
// Services, blob volume, budget and network policies. It returns true once
// a replica is available.
func (r *HaganeReconciler) upsertHaganeServer(ctx context.Context, h *hyperv1.Hagane, forge *gitdbForge) (bool, error) {
	if err := r.upsertHaganeCert(ctx, h, haganeAuthz(h), haganeApp, haganeCA(h), certv1.CertificateSpec{
		DNSNames: gitdbServiceDNS(h, haganeAuthz(h)),
		Usages:   []certv1.KeyUsage{certv1.UsageServerAuth, certv1.UsageDigitalSignature},
	}); err != nil {
		return false, err
	}
	if h.Spec.Blobs == nil {
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: haganeBlobs(h), Namespace: h.Namespace}}
		if err := r.upsert(ctx, h, pvc, haganeApp, func() error {
			if !pvc.CreationTimestamp.IsZero() {
				return nil
			}
			var size = haganeSize(nil)
			var class string
			if s := h.Spec.Storage; s != nil {
				size = haganeSize(s.Size)
				class = s.StorageClassName
			}
			pvc.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
			pvc.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: size}
			if class != "" {
				pvc.Spec.StorageClassName = new(class)
			}
			return nil
		}); err != nil {
			return false, err
		}
	}
	hash, err := r.haganeSecretsHash(ctx, h)
	if err != nil {
		return false, err
	}
	var podReady bool
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: h.Name, Namespace: h.Namespace}}
	if haganePod(h) {
		if podReady, err = r.upsertHaganeInPod(ctx, h, hash, forge.signer); err != nil {
			return false, err
		}
	} else if err := r.upsert(ctx, h, dep, haganeApp, func() error {
		replicas := haganeReplicas(h)
		if haganeSearchOn(h) {
			// The search nodes are the API.
			replicas = 0
		}
		dep.Spec.Replicas = new(replicas)
		dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: haganeSelector(h, haganeApp)}
		if h.Spec.Blobs == nil {
			// One volume, which only one pod can mount.
			dep.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
		} else {
			dep.Spec.Strategy = rollingNoUnavailable()
		}
		dep.Spec.Template = haganeServerPod(h, hash)
		return nil
	}); err != nil {
		return false, err
	}
	for _, s := range []struct {
		name  string
		ports []corev1.ServicePort
	}{
		{h.Name, []corev1.ServicePort{
			{Name: httpPortName, Port: 80, TargetPort: intstr.FromString(httpPortName)},
			{Name: portMetrics, Port: haganeMetricsPort, TargetPort: intstr.FromString(portMetrics)},
		}},
		{haganeAuthz(h), []corev1.ServicePort{
			{Name: "authz", Port: haganeAuthzPort, TargetPort: intstr.FromString("authz")},
			{Name: haganeIssuerPortName, Port: haganeIssuerPort, TargetPort: intstr.FromString(haganeIssuerPortName)},
		}},
	} {
		svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: s.name, Namespace: h.Namespace}}
		if err := r.upsert(ctx, h, svc, haganeApp, func() error {
			svc.Spec.Selector = haganeServeSelector(h)
			svc.Spec.Ports = s.ports
			return nil
		}); err != nil {
			return false, err
		}
	}
	if haganePod(h) {
		if err := r.upsertHaganeNetworkPolicies(ctx, h); err != nil {
			return false, err
		}
		return podReady, nil
	}
	var sts *appsv1.StatefulSet
	if haganeSearchOn(h) {
		if sts, err = r.upsertHaganeSearch(ctx, h, hash); err != nil {
			return false, err
		}
		r.markSearch(h, sts)
	} else {
		if err := r.deleteHaganeOwned(ctx, h,
			&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: haganeSearch(h), Namespace: h.Namespace}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: haganeSearch(h), Namespace: h.Namespace}}); err != nil {
			return false, err
		}
		meta.RemoveStatusCondition(&h.Status.Conditions, conditionSearchReady)
	}
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: h.Name, Namespace: h.Namespace}}
	if haganeAPIReplicas(h) > 1 {
		sel := haganeSelector(h, haganeApp)
		if haganeSearchOn(h) {
			sel = haganeSelector(h, searchComponent)
		}
		if err := r.upsertPDB(ctx, h, h.Name, haganeApp, sel); err != nil {
			return false, err
		}
	} else if err := r.deleteHaganeOwned(ctx, h, pdb); err != nil {
		return false, err
	}
	if err := r.upsertHaganeNetworkPolicies(ctx, h); err != nil {
		return false, err
	}
	if sts != nil {
		return sts.Status.ReadyReplicas > 0, nil
	}
	return dep.Status.AvailableReplicas > 0, nil
}

// haganeNetworkPolicies are the install's policies. The doors, Hagane's
// HTTP port and the routers, are open: the ingress controller's or the
// Gateway's pods are the cluster's to say. Everything else takes only its
// callers, and metrics from anywhere.
func haganeNetworkPolicies(h *hyperv1.Hagane) []*netv1.NetworkPolicy {
	pods := func(component string) netv1.NetworkPolicyPeer {
		return netv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: haganeSelector(h, component)}}
	}
	install := netv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
		appInstanceLabel: h.Name, appPartOfLabel: haganeApp}}}
	namespace := func(ns string) netv1.NetworkPolicyPeer {
		return netv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
			"kubernetes.io/metadata.name": ns}}}
	}
	nodes := netv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
		appNameLabel: "gitdb-node", "gitdb.hyperspike.io/nodeset": gitdbName(h, "node")}}}
	ports := func(ps ...int32) []netv1.NetworkPolicyPort {
		out := make([]netv1.NetworkPolicyPort, 0, len(ps))
		for _, p := range ps {
			out = append(out, netv1.NetworkPolicyPort{Port: new(intstr.FromInt32(p))})
		}
		return out
	}
	policy := func(name string, sel map[string]string, rules ...netv1.NetworkPolicyIngressRule) *netv1.NetworkPolicy {
		return &netv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace},
			Spec: netv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: sel},
				PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress},
				Ingress:     rules,
			},
		}
	}
	metrics := func(p int32) netv1.NetworkPolicyIngressRule { return netv1.NetworkPolicyIngressRule{Ports: ports(p)} }
	out := []*netv1.NetworkPolicy{
		policy(h.Name, haganeServeSelector(h),
			netv1.NetworkPolicyIngressRule{Ports: ports(haganeHTTPPort, haganeMetricsPort)},
			netv1.NetworkPolicyIngressRule{From: []netv1.NetworkPolicyPeer{pods("gitdb-router"), pods(podComponent)},
				Ports: ports(haganeAuthzPort, haganeIssuerPort)},
			// The search nodes, from each other only.
			netv1.NetworkPolicyIngressRule{From: []netv1.NetworkPolicyPeer{pods(searchComponent)}, Ports: ports(searchPort)}),
		policy(haganeRegistry(h), haganeSelector(h, registryComponent),
			netv1.NetworkPolicyIngressRule{Ports: ports(haganeHTTPPort, haganeMetricsPort)}),
		// distribution takes only Hagane: the door, and serve, which
		// answers /v2/ too.
		policy(haganeDistribution(h), haganeSelector(h, distributionComponent),
			netv1.NetworkPolicyIngressRule{From: []netv1.NetworkPolicyPeer{pods(registryComponent),
				{PodSelector: &metav1.LabelSelector{MatchLabels: haganeServeSelector(h)}}}, Ports: ports(distributionPort)}),
		policy(gitdbName(h, "node"), nodes.PodSelector.MatchLabels,
			netv1.NetworkPolicyIngressRule{From: []netv1.NetworkPolicyPeer{pods("gitdb-router"), pods("gitdb-reconciler"), nodes,
				pods(podComponent)}, Ports: ports(gitdbControlPort, gitdbBulkPort, gitdbReadPort)},
			metrics(gitdbMetricsPort)),
		policy(gitdbName(h, "reconciler"), haganeSelector(h, "gitdb-reconciler"), metrics(gitdbMetricsPort)),
		policy(gitdbName(h, gitdbOperatorPart), haganeSelector(h, "gitdb-operator"), metrics(gitdbMetricsPort)),
		policy(haganeDBCluster(h), map[string]string{"cnpg.io/cluster": haganeDBCluster(h)},
			netv1.NetworkPolicyIngressRule{From: []netv1.NetworkPolicyPeer{install, nodes, namespace(cnpgOperatorNamespace),
				{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"cnpg.io/cluster": haganeDBCluster(h)}}}},
				Ports: ports(5432, 8000)},
			metrics(postgresMetricsPort)),
	}
	if haganePod(h) {
		// The pod is serve's too (the policy above); these are gitdb's
		// ports in it: the routers' doors from anywhere, as the routers'
		// Deployment's, and the node from gitdb's processes.
		out = append(out, policy(haganePodService(h), haganeSelector(h, podComponent),
			netv1.NetworkPolicyIngressRule{Ports: ports(gitdbHTTPSPort, gitdbSSHPort, podRouterAPIPort,
				podRouterMetricsPort, podReconcilerMetricsPort, podNodeMetricsPort)},
			netv1.NetworkPolicyIngressRule{From: []netv1.NetworkPolicyPeer{pods(podComponent), pods("gitdb-router"),
				pods("gitdb-reconciler"), nodes}, Ports: ports(gitdbControlPort, gitdbBulkPort, gitdbReadPort)}))
	}
	if haganeValkeyOn(h) {
		out = append(out, policy(haganeValkey(h), map[string]string{appNameLabel: "valkey", appInstanceLabel: haganeValkey(h)},
			// The install's pods: serve, and the upgrade check, which
			// blocks when it can't reach Valkey.
			netv1.NetworkPolicyIngressRule{From: []netv1.NetworkPolicyPeer{install, namespace(valkeyOperatorNamespace),
				{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{appInstanceLabel: haganeValkey(h)}}}}},
			metrics(valkeyMetricsPort)))
	}
	return out
}

func (r *HaganeReconciler) upsertHaganeNetworkPolicies(ctx context.Context, h *hyperv1.Hagane) error {
	if !haganeValkeyOn(h) {
		np := &netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: haganeValkey(h), Namespace: h.Namespace}}
		if err := r.deleteHaganeOwned(ctx, h, np); err != nil {
			return err
		}
	}
	for _, want := range haganeNetworkPolicies(h) {
		np := &netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: want.Name, Namespace: h.Namespace}}
		if err := r.upsert(ctx, h, np, "network-policy", func() error {
			np.Spec = want.Spec
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
