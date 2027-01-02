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
	"fmt"
	"maps"
	"strconv"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// One pod (docs/design/hagane-single-pod.md): a StatefulSet <name> of one
// replica running hagane serve beside gitdb's node, router and reconciler,
// with the node's disk from its claim template, and no gitdb-operator.
// With spec.registry, distribution is a container of the pod too, and
// serve is the registry's door.

const (
	topologyPod  = "Pod"
	topologyCell = "Cell"

	podComponent     = "hagane-pod"
	conditionGrowing = "Growing"

	// Ports in the pod where gitdb's defaults are Hagane's too: the
	// router's API (Hagane's authz is 9443) and each gitdb process's
	// metrics (Hagane's are 9090). Services name their target ports, so
	// they reach the pod's as they reach the Deployments'.
	podRouterAPIPort         = 9446
	podRouterMetricsPort     = 9091
	podReconcilerMetricsPort = 9092
	podNodeMetricsPort       = 9093

	// Each gitdb process's pprof listener. gitdb's default, 127.0.0.1:6060,
	// is the same for all three, and a pod's containers share localhost,
	// so the router and reconciler would fail to bind it. It stays on
	// localhost, as gitdb's default is.
	podNodePprofPort       = 6060
	podRouterPprofPort     = 6061
	podReconcilerPprofPort = 6062

	gitdbControlPort = 7001
	gitdbBulkPort    = 7002
	gitdbReadPort    = 7003

	gitdbDataDir = "/var/lib/gitdb/data"
	// gitdbPprofEnv sets a gitdb process's pprof listener.
	gitdbPprofEnv = "GITDB_TELEMETRY_PPROF_ADDR"
	// gitdbVersionAnnotation is the gitdb release a pod template runs.
	gitdbVersionAnnotation = "gitdb.hyperspike.io/version"
)

// haganePod is whether the install is one pod.
func haganePod(h *hyperv1.Hagane) bool { return h.Status.Topology == topologyPod }

// haganeWantsCell is whether the spec asks for more than one pod holds.
// One pod holds the registry: serve is its door, and distribution runs
// beside it, so only more than one door needs a cell.
func haganeWantsCell(h *hyperv1.Hagane) bool {
	return haganeReplicas(h) > 1 || h.Spec.Gitdb.Replicas > 1 || h.Spec.Gitdb.Routers > 1 ||
		h.Spec.Search != nil || haganeRegistryReplicas(h) > 1
}

// decideTopology sets status.topology once: Pod for a new install whose
// spec one pod holds, Cell otherwise and for an install reconciled before
// topology existed. A Pod install asked to be more says it can't grow yet.
func (r *HaganeReconciler) decideTopology(h *hyperv1.Hagane) {
	if h.Status.Topology == "" {
		switch {
		case h.Status.ObservedGeneration > 0, haganeWantsCell(h):
			h.Status.Topology = topologyCell
		default:
			h.Status.Topology = topologyPod
		}
	}
	if haganePod(h) && haganeWantsCell(h) {
		r.mark(h, conditionGrowing, metav1.ConditionFalse, "NotSupported",
			"the spec asks for more than one pod holds (replicas, gitdb.replicas, gitdb.routers or "+
				"registry.replicas above 1, or search), but growing one pod into a cell isn't built yet: it stays one pod")
		return
	}
	markCondition(h, &h.Status.Conditions, conditionGrowing, metav1.ConditionFalse, "NotAsked", "the install is "+h.Status.Topology)
}

func haganePodService(h *hyperv1.Hagane) string { return h.Name + "-pod" }

// haganePodNodeID is the pod's gitdb node.
func haganePodNodeID(h *hyperv1.Hagane) string { return h.Name + "-pod-0" }

// haganePodAddress is the pod's address, through its headless Service.
func haganePodAddress(h *hyperv1.Hagane) string {
	return h.Name + "-0." + haganePodService(h) + "." + h.Namespace + ".svc"
}

// podGitdbVersion is the gitdb release the pod runs: held at the running
// one until Hagane's migration is done, so that an upgrade restarts the
// pod once, with both releases' images.
func podGitdbVersion(h *hyperv1.Hagane) string {
	if u := h.Status.Upgrade; u != nil && h.Status.GitdbVersion != "" {
		switch u.Step {
		case stepChecking, stepBlocked, stepMaintenanceNeeded, stepGitdb, stepDraining:
			return h.Status.GitdbVersion
		}
	}
	return h.Spec.Gitdb.Version
}

// setEnv sets name in env, replacing it or adding it.
func setEnv(env []corev1.EnvVar, name, value string) []corev1.EnvVar {
	for i := range env {
		if env[i].Name == name {
			env[i] = corev1.EnvVar{Name: name, Value: value}
			return env
		}
	}
	return append(env, corev1.EnvVar{Name: name, Value: value})
}

// inPod makes a gitdb container one of the pod's: its volumes prefixed
// (a pod's volume names are its own, across containers), its metrics on
// metricsPort and named metricsName (a port name is at most 15
// characters, so not always prefix+"metrics"), its pprof on localhost at
// pprofPort, its probes by number, and gitdb's user.
func inPod(c *corev1.Container, vols []corev1.Volume, prefix, metricsName string, metricsPort, pprofPort int32) []corev1.Volume {
	out := make([]corev1.Volume, 0, len(vols))
	for _, v := range vols {
		v.Name = prefix + v.Name
		out = append(out, v)
	}
	for i := range c.VolumeMounts {
		c.VolumeMounts[i].Name = prefix + c.VolumeMounts[i].Name
	}
	c.Env = setEnv(c.Env, "GITDB_TELEMETRY_METRICS_ADDR", ":"+strconv.Itoa(int(metricsPort)))
	c.Env = setEnv(c.Env, gitdbPprofEnv, "127.0.0.1:"+strconv.Itoa(int(pprofPort)))
	for i := range c.Ports {
		if c.Ports[i].Name == portMetrics {
			c.Ports[i] = corev1.ContainerPort{Name: metricsName, ContainerPort: metricsPort}
		}
	}
	for _, p := range []*corev1.Probe{c.ReadinessProbe, c.LivenessProbe} {
		if p != nil && p.HTTPGet != nil {
			p.HTTPGet.Port = intstr.FromInt32(metricsPort)
		}
	}
	c.SecurityContext.RunAsUser = new(int64(gitdbUID))
	c.SecurityContext.RunAsGroup = new(int64(gitdbUID))
	return out
}

// gitdbNodeContainer is the pod's gitdb node, as gitdb-operator makes a
// NodeSet's, with its own login, certificates and disk.
func gitdbNodeContainer(h *hyperv1.Hagane) (corev1.Container, []corev1.Volume) {
	id := haganePodNodeID(h)
	addr := haganePodAddress(h)
	profile := gitdbProfileEnv(h)
	env := make([]corev1.EnvVar, 0, 16+len(profile))
	env = append(env, []corev1.EnvVar{
		{Name: "GITDB_NODE_ID", Value: id},
		{Name: "GITDB_INSTANCE", Value: id},
		{Name: "GITDB_DATA_DIR", Value: gitdbDataDir},
		{Name: "GITDB_CONTROL_LISTEN", Value: ":" + strconv.Itoa(gitdbControlPort)},
		{Name: "GITDB_BULK_LISTEN", Value: ":" + strconv.Itoa(gitdbBulkPort)},
		{Name: "GITDB_READ_LISTEN", Value: ":" + strconv.Itoa(gitdbReadPort)},
		{Name: "GITDB_CONTROL_ADVERTISE", Value: addr + ":" + strconv.Itoa(gitdbControlPort)},
		{Name: "GITDB_BULK_ADVERTISE", Value: addr + ":" + strconv.Itoa(gitdbBulkPort)},
		{Name: "GITDB_READ_ADVERTISE", Value: addr + ":" + strconv.Itoa(gitdbReadPort)},
		{Name: "GITDB_TELEMETRY_METRICS_ADDR", Value: ":" + strconv.Itoa(gitdbMetricsPort)},
		{Name: "GITDB_TLS_CA_FILE", Value: "/etc/gitdb/tls/ca.crt"},
		{Name: "GITDB_TLS_CERT_FILE", Value: "/etc/gitdb/tls/tls.crt"},
		{Name: "GITDB_TLS_KEY_FILE", Value: "/etc/gitdb/tls/tls.key"},
		{Name: "GITDB_TLS_TRUST_DOMAIN", Value: gitdbTrustDomain},
		{Name: "GITDB_PG_DSN", Value: gitdbDSN(h, "node_"+id)},
		{Name: "GITDB_SECRET_FINDING_KEY_FILE", Value: "/etc/gitdb/shared/secret-finding.key"},
	}...)
	env = append(env, profile...)
	vols := []corev1.Volume{
		{Name: dataVolume, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: dataVolume}}},
		secretVolume("tls", id+"-mtls"),
		secretVolume("pg", id+"-pg"),
		secretKeyVolume("pg-ca", haganeDBServerCA(h), caCertKey, caCertKey),
		secretVolume("shared", gitdbName(h, "node")),
		{Name: tmpVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	c := corev1.Container{
		Name:  "node",
		Image: gitdbImage(h, "node"),
		Env:   env,
		Ports: []corev1.ContainerPort{
			{Name: "control", ContainerPort: gitdbControlPort},
			{Name: "bulk", ContainerPort: gitdbBulkPort},
			{Name: "read", ContainerPort: gitdbReadPort},
			{Name: portMetrics, ContainerPort: gitdbMetricsPort},
		},
		SecurityContext: gitdbContainerSecurity(),
		VolumeMounts: []corev1.VolumeMount{
			{Name: dataVolume, MountPath: gitdbDataDir},
			{Name: "tls", MountPath: "/etc/gitdb/tls", ReadOnly: true},
			{Name: "pg", MountPath: "/etc/gitdb/pg", ReadOnly: true},
			{Name: "pg-ca", MountPath: "/etc/gitdb/pg-ca", ReadOnly: true},
			{Name: "shared", MountPath: "/etc/gitdb/shared", ReadOnly: true},
			{Name: tmpVolume, MountPath: tmpDir},
		},
	}
	if res := h.Spec.Gitdb.Resources; res != nil {
		c.Resources = *res
	}
	gitdbProbes(&c, 5, 2)
	return c, vols
}

// haganePodTemplate is the pod: gitdb's node, router and reconciler at
// gitdbVersion, and, withHagane, hagane serve beside them, with the
// routers asking it for authz. Before Hagane has its gitdb account the pod
// runs gitdb alone, for the bootstrap. With signer, gitdb signs.
func haganePodTemplate(h *hyperv1.Hagane, withHagane bool, hash, gitdbVersion string, signer *gitdbSigner) corev1.PodTemplateSpec {
	g := h.DeepCopy()
	g.Spec.Gitdb.Version = gitdbVersion
	node, nodeVols := gitdbNodeContainer(g)
	nodeVols = inPod(&node, nodeVols, "node-", "node-metrics", podNodeMetricsPort, podNodePprofPort)
	// The claim template's volume keeps its name.
	nodeVols = nodeVols[1:]
	node.VolumeMounts[0].Name = dataVolume
	router, routerVols := gitdbRouterContainer(g, withHagane)
	routerVols = inPod(&router, routerVols, "router-", "router-metrics", podRouterMetricsPort, podRouterPprofPort)
	router.Env = setEnv(router.Env, "GITDB_API_LISTEN", ":"+strconv.Itoa(podRouterAPIPort))
	for i := range router.Ports {
		if router.Ports[i].Name == "api" {
			router.Ports[i].ContainerPort = podRouterAPIPort
		}
	}
	rec, recVols := gitdbReconcilerContainer(g)
	recVols = inPod(&rec, recVols, "reconciler-", "rec-metrics", podReconcilerMetricsPort, podReconcilerPprofPort)

	containers := []corev1.Container{node, router, rec}
	volumes := append(append(nodeVols, routerVols...), recVols...)
	labels := haganeLabels(h, podComponent)
	ann := maps.Clone(h.Spec.PodAnnotations)
	if ann == nil {
		ann = map[string]string{}
	}
	ann[gitdbVersionAnnotation] = gitdbVersion
	if withHagane {
		serve := haganeServerPod(h, hash)
		c := serve.Spec.Containers[0]
		c.SecurityContext.RunAsUser = new(int64(haganeUID))
		c.SecurityContext.RunAsGroup = new(int64(haganeUID))
		containers = append([]corev1.Container{c}, containers...)
		volumes = append(serve.Spec.Volumes, volumes...)
		labels[haganeServeLabel] = labelTrue
		ann[haganeConfigHash] = hash
	}
	if signer != nil {
		ann[signingHashAnnotation] = signer.hash
	}
	t := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: ann},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: new(false),
			// gitdb's group owns the node's disk and reads every Secret
			// (0440); Hagane's process has it as a supplementary group.
			SecurityContext:               gitdbPodSecurity(),
			ImagePullSecrets:              h.Spec.ImagePullSecrets,
			NodeSelector:                  h.Spec.NodeSelector,
			Tolerations:                   h.Spec.Tolerations,
			Affinity:                      h.Spec.Affinity,
			TerminationGracePeriodSeconds: new(int64(150)), // the router's drain
			Containers:                    containers,
			Volumes:                       volumes,
		},
	}
	addGitdbSigning(&t.Spec, signer, g, gitdbImage(g, "node"), "node", "router")
	return t
}

// withPodDistribution adds distribution to the pod's template, with the
// hash of its config and JWKS, which rolls the pod when they change.
func withPodDistribution(t *corev1.PodTemplateSpec, h *hyperv1.Hagane, hash string) {
	c, vols := podDistributionContainer(h, hash)
	t.Spec.Containers = append(t.Spec.Containers, c)
	t.Spec.Volumes = append(t.Spec.Volumes, vols...)
	t.Annotations[podDistributionHash] = hash
}

// podHasHagane is whether the StatefulSet's pod runs hagane serve.
func podHasHagane(sts *appsv1.StatefulSet) bool {
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name == haganeApp {
			return true
		}
	}
	return false
}

// podRolledOut is whether the StatefulSet's one pod runs its template and
// is ready.
func podRolledOut(sts *appsv1.StatefulSet) bool {
	s := sts.Status
	return s.ObservedGeneration >= sts.Generation && s.UpdatedReplicas == 1 && s.ReadyReplicas == 1 &&
		(s.CurrentRevision == "" || s.CurrentRevision == s.UpdateRevision)
}

// podRuns is whether the pod is rolled out with Hagane's image and gitdb's
// release.
func podRuns(sts *appsv1.StatefulSet, image, gitdbVersion string) bool {
	if !podRolledOut(sts) || sts.Spec.Template.Annotations[gitdbVersionAnnotation] != gitdbVersion {
		return false
	}
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name == haganeApp {
			return c.Image == image
		}
	}
	return false
}

// upsertHaganePodSet keeps the StatefulSet, with template as tmpl makes it
// when tmpl isn't nil (nil leaves the template as it is), and notes the
// gitdb release the pod runs once it is rolled out.
func (r *HaganeReconciler) upsertHaganePodSet(ctx context.Context, h *hyperv1.Hagane,
	tmpl func(have *appsv1.StatefulSet) *corev1.PodTemplateSpec) (*appsv1.StatefulSet, error) {
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: h.Name, Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, sts, podComponent, func() error {
		if sts.ResourceVersion == "" {
			sts.Spec.ServiceName = haganePodService(h)
			sts.Spec.Selector = &metav1.LabelSelector{MatchLabels: haganeSelector(h, podComponent)}
			pvc := corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: dataVolume}}
			pvc.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
			pvc.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: haganeSize(h.Spec.Gitdb.Storage.Size)}
			if c := h.Spec.Gitdb.Storage.StorageClassName; c != "" {
				pvc.Spec.StorageClassName = new(c)
			}
			// Set when the StatefulSet is made; Kubernetes refuses a change.
			sts.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{pvc}
			// Deleting the Hagane leaves the node's disk.
			sts.Spec.PersistentVolumeClaimRetentionPolicy = &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
				WhenDeleted: appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
				WhenScaled:  appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
			}
		}
		sts.Spec.Replicas = new(int32(1))
		if t := tmpl(sts); t != nil {
			sts.Spec.Template = *t
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if podRolledOut(sts) {
		if v := sts.Spec.Template.Annotations[gitdbVersionAnnotation]; v != "" {
			h.Status.GitdbVersion = v
		}
	}
	return sts, nil
}

// reconcileGitdbPod is gitdb's part of the pod: the node's certificates
// and login, the headless Service the node is reached by, the routers'
// Service on the pod, and, until Hagane has its gitdb account, the pod
// with gitdb alone. ready says a router answers for the bootstrap.
func (r *HaganeReconciler) reconcileGitdbPod(ctx context.Context, h *hyperv1.Hagane, bootstrapped bool,
	signer *gitdbSigner) (bool, error) {
	id := haganePodNodeID(h)
	if err := r.upsertHaganeCert(ctx, h, id+"-mtls", "gitdb", haganeCA(h), certv1.CertificateSpec{
		CommonName: id,
		URIs:       []string{fmt.Sprintf("spiffe://%s/node/%s", gitdbTrustDomain, id)},
		DNSNames:   []string{haganePodAddress(h), h.Name + "-0." + haganePodService(h)},
		Usages:     []certv1.KeyUsage{certv1.UsageServerAuth, certv1.UsageClientAuth, certv1.UsageDigitalSignature},
	}); err != nil {
		return false, err
	}
	if err := r.upsertHaganeCert(ctx, h, id+"-pg", "gitdb", haganePGClient(h), certv1.CertificateSpec{
		CommonName: "node_" + id,
		Usages:     []certv1.KeyUsage{certv1.UsageClientAuth, certv1.UsageDigitalSignature},
	}); err != nil {
		return false, err
	}
	// gitdb-operator would make the login; as its login, so does this.
	login := gitdbService{part: gitdbOperatorPart, login: "gitdb_operator"}
	state, err := r.runJob(ctx, h, gitdbName(h, "node-login"), "gitdb",
		gitdbAdminJob(h, login, []string{"node", "login", id}, nil, 3))
	if err != nil {
		return false, err
	}
	switch state {
	case jobRunning:
		r.mark(h, conditionGitdbReady, metav1.ConditionFalse, reasonProgressing, "making the login of gitdb's node "+id)
		return false, nil
	case jobFailed:
		r.mark(h, conditionGitdbReady, metav1.ConditionFalse, "NodeLoginFailed",
			"the Job "+gitdbName(h, "node-login")+" failed"+r.jobStuckDetail(ctx, h, gitdbName(h, "node-login"))+
				"; see its log, and delete it to retry")
		return false, nil
	}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: haganePodService(h), Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, svc, podComponent, func() error {
		svc.Spec.ClusterIP = corev1.ClusterIPNone
		// The node advertises this address, and dials itself through it.
		svc.Spec.PublishNotReadyAddresses = true
		svc.Spec.Selector = haganeSelector(h, podComponent)
		svc.Spec.Ports = []corev1.ServicePort{
			{Name: "control", Port: gitdbControlPort, TargetPort: intstr.FromInt32(gitdbControlPort)},
			{Name: "bulk", Port: gitdbBulkPort, TargetPort: intstr.FromInt32(gitdbBulkPort)},
			{Name: "read", Port: gitdbReadPort, TargetPort: intstr.FromInt32(gitdbReadPort)},
		}
		return nil
	}); err != nil {
		return false, err
	}
	if err := r.upsertGitdbRouterService(ctx, h, haganeSelector(h, podComponent)); err != nil {
		return false, err
	}
	sts, err := r.upsertHaganePodSet(ctx, h, func(have *appsv1.StatefulSet) *corev1.PodTemplateSpec {
		// Once Hagane runs in it, the pod is Hagane's to change (after its
		// migration), so that gitdb and Hagane roll together.
		// A StatefulSet made again after the bootstrap starts the same way;
		// Hagane's part puts serve back in this reconcile.
		if have.ResourceVersion != "" && (bootstrapped || podHasHagane(have)) {
			return nil
		}
		t := haganePodTemplate(h, false, "", h.Spec.Gitdb.Version, signer)
		return &t
	})
	if err != nil {
		return false, err
	}
	if !bootstrapped && sts.Status.ReadyReplicas < 1 {
		r.mark(h, conditionGitdbReady, metav1.ConditionFalse, reasonProgressing,
			"waiting for gitdb's node and router in the pod "+h.Name+"-0")
		return false, nil
	}
	return true, nil
}

// upsertHaganeInPod is Hagane's part of the pod: the pod with hagane serve
// in it, at the image Hagane is migrated for, and distribution with the
// registry. It returns whether it is ready with that template.
func (r *HaganeReconciler) upsertHaganeInPod(ctx context.Context, h *hyperv1.Hagane, hash string,
	signer *gitdbSigner) (bool, error) {
	// distribution reads the JWKS only at start, so serve and distribution
	// join the pod together once there is one: one restart, not two. A
	// finished registry-jwks Job wakes the reconcile.
	distHash, _, err := r.podRegistry(ctx, h)
	if err != nil {
		return false, err
	}
	sts, err := r.upsertHaganePodSet(ctx, h, func(*appsv1.StatefulSet) *corev1.PodTemplateSpec {
		if haganeRegistryOn(h) && distHash == "" {
			return nil
		}
		t := haganePodTemplate(h, true, hash, podGitdbVersion(h), signer)
		if distHash != "" {
			withPodDistribution(&t, h, distHash)
		}
		return &t
	})
	if err != nil {
		return false, err
	}
	return podRuns(sts, haganeImage(h), podGitdbVersion(h)), nil
}

// podGitdbMigrated is whether gitdb's migration for release is done: in
// one pod, gitdb's turn in an upgrade is its migration alone, and its
// containers roll with Hagane's. It names the release, not the spec's,
// which is held at the running one in the reconcile that accepts a check.
func (r *HaganeReconciler) podGitdbMigrated(ctx context.Context, h *hyperv1.Hagane, release string) (bool, error) {
	g := h.DeepCopy()
	g.Spec.Gitdb.Version = release
	job := &batchv1.Job{}
	err := r.Get(ctx, client.ObjectKey{Name: gitdbName(h, "migrate-"+haganeVersionSuffix(gitdbImage(g, "admin"))),
		Namespace: h.Namespace}, job)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ok, _ := jobDone(job)
	return ok, nil
}
