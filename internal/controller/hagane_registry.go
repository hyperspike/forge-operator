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
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// The OCI registry (Hagane's docs/guides/registry.md): Hagane's door in
// front of a CNCF distribution that only Hagane reaches. In a cell the door
// is hagane registry, a Deployment of its own, and distribution another;
// in one pod serve is the door, as it always answers /v2/ too, and
// distribution is a container beside it, reached on localhost.
// distribution trusts the tokens the door signs through a JWKS file it
// reads only at start, which a hagane registry-jwks Job writes to its
// termination message; the operator keeps it in a Secret and rolls
// distribution (in one pod, the pod) when it changes.

const (
	conditionRegistryReady = "RegistryReady"
	registryComponent      = "hagane-registry"
	distributionComponent  = "distribution"
	jwksComponent          = "registry-jwks"
	distributionPort       = 5000
	distributionDir        = "/var/lib/registry"
	distributionConfigKey  = "config.yml"
	jwksKey                = "jwks.json"
	jwksContainer          = "jwks"

	// distributionImage is the distribution this operator is tested with;
	// Hagane needs 3.1.5 or later.
	distributionImage = "registry:3.1.5"

	// jwksRefresh is how often the JWKS is printed again, to catch a
	// `hagane rotate-signing-key registry`: Hagane publishes a new key one
	// rotation before it signs with it, so distribution must restart with
	// it before the next rotation.
	jwksRefresh = time.Hour

	// Annotations on the JWKS Secret: when it was printed, and by which
	// image.
	jwksPrintedAt    = "hyperspike.io/jwks-printed-at"
	jwksPrintedImage = "hyperspike.io/jwks-image"
)

func haganeRegistry(h *hyperv1.Hagane) string     { return h.Name + "-registry" }
func haganeDistribution(h *hyperv1.Hagane) string { return h.Name + "-distribution" }
func haganeRegistryJWKS(h *hyperv1.Hagane) string { return h.Name + "-registry-jwks" }
func haganeRegistryOn(h *hyperv1.Hagane) bool     { return h.Spec.Registry != nil }

// haganeRegistryDoorOn is whether the registry has a door of its own, the
// Deployment hagane registry: in a cell. In one pod, serve is the door.
func haganeRegistryDoorOn(h *hyperv1.Hagane) bool { return haganeRegistryOn(h) && !haganePod(h) }

// haganeRegistryBackend is the Service the registry's paths go to.
func haganeRegistryBackend(h *hyperv1.Hagane) string {
	if haganeRegistryDoorOn(h) {
		return haganeRegistry(h)
	}
	return h.Name
}

// podDistributionHash is the pod annotation that rolls the pod when
// distribution's config or the JWKS it trusts changes: distribution reads
// them only at start.
const podDistributionHash = "hagane.hyperspike.io/distribution-hash"

// podDistributionPortName is distribution's port in the pod: serve's is
// already http.
const podDistributionPortName = "distribution"

func haganeRegistryReplicas(h *hyperv1.Hagane) int32 {
	if r := h.Spec.Registry; r != nil && r.Replicas != nil {
		return *r.Replicas
	}
	return 1
}

// distributionReplicas: one on a volume, which one pod can use.
func distributionReplicas(h *hyperv1.Hagane) int32 {
	if h.Spec.Registry.Bucket == nil {
		return 1
	}
	return haganeRegistryReplicas(h)
}

// RegistryJWKSReader reads what a finished registry-jwks Job printed.
type RegistryJWKSReader interface {
	// JWKS is the Job's output, and whether its pod finished.
	JWKS(ctx context.Context, job *batchv1.Job) ([]byte, bool, error)
}

// PodStatusJWKSReader reads the JWKS from the Job's pod's termination
// message, where `hagane registry-jwks --out /dev/termination-log` wrote
// it: public keys, a few hundred bytes each.
type PodStatusJWKSReader struct {
	Client client.Client
}

// JWKS implements RegistryJWKSReader.
func (p PodStatusJWKSReader) JWKS(ctx context.Context, job *batchv1.Job) ([]byte, bool, error) {
	pods := &corev1.PodList{}
	if err := p.Client.List(ctx, pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{batchv1.JobNameLabel: job.Name}); err != nil {
		return nil, false, err
	}
	for i := range pods.Items {
		for _, cs := range pods.Items[i].Status.ContainerStatuses {
			if cs.Name == jwksContainer && cs.State.Terminated != nil && cs.State.Terminated.ExitCode == 0 {
				return []byte(cs.State.Terminated.Message), true, nil
			}
		}
	}
	return nil, false, nil
}

// parseJWKS takes the JSON object in out, the last line that is one, and
// checks it is a key set with a
// key.
func parseJWKS(out []byte) ([]byte, error) {
	for _, line := range slices.Backward(strings.Split(strings.TrimSpace(string(out)), "\n")) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var set struct {
			Keys []json.RawMessage `json:"keys"`
		}
		if err := json.Unmarshal([]byte(line), &set); err != nil {
			return nil, fmt.Errorf("registry-jwks printed no key set: %w", err)
		}
		if len(set.Keys) == 0 {
			return nil, fmt.Errorf("registry-jwks printed a key set with no keys")
		}
		return []byte(line + "\n"), nil
	}
	return nil, fmt.Errorf("registry-jwks printed no key set")
}

// haganeRegistryBucket is distribution's place in spec.blobs' bucket: the
// bucket, and its root directory, without a leading slash.
func haganeRegistryBucket(h *hyperv1.Hagane) (bucket, root string) {
	u, err := url.Parse(h.Spec.Blobs.URL)
	if err != nil {
		return "", ""
	}
	prefix := h.Spec.Registry.Bucket.Prefix
	if prefix == "" {
		prefix = "registry"
	}
	if p := strings.Trim(u.Path, "/"); p != "" {
		prefix = p + "/" + prefix
	}
	return u.Host, prefix
}

func haganeRegistryRedirect(h *hyperv1.Hagane) bool {
	if r := h.Spec.Registry.Bucket.Redirect; r != nil {
		return *r
	}
	return h.Spec.Blobs.Endpoint == ""
}

// haganeRegistryEnv is the registry's settings for Hagane's pods: serve
// and the door both answer /v2/.
func haganeRegistryEnv(h *hyperv1.Hagane) []corev1.EnvVar {
	if !haganeRegistryOn(h) {
		return nil
	}
	storage := fmt.Sprintf("http://%s.%s.svc:%d", haganeDistribution(h), h.Namespace, distributionPort)
	if haganePod(h) {
		// Beside serve, in the pod.
		storage = fmt.Sprintf("http://127.0.0.1:%d", distributionPort)
	}
	env := []corev1.EnvVar{{Name: "HAGANE_REGISTRY_STORAGE_URL", Value: storage}}
	if host := h.Spec.Registry.Host; host != "" {
		env = append(env, corev1.EnvVar{Name: "HAGANE_REGISTRY_URL", Value: "https://" + host})
	}
	if h.Spec.Registry.Bucket != nil {
		// distribution's own storage, so Hagane collects garbage while
		// pushes go on.
		bucket, root := haganeRegistryBucket(h)
		env = append(env, corev1.EnvVar{Name: "HAGANE_REGISTRY_BUCKET_URL", Value: "s3://" + bucket + "/" + root})
		if e := h.Spec.Blobs.Endpoint; e != "" {
			env = append(env, corev1.EnvVar{Name: "HAGANE_REGISTRY_BUCKET_S3_ENDPOINT", Value: e})
		}
		if h.Spec.Blobs.PathStyle {
			env = append(env, corev1.EnvVar{Name: "HAGANE_REGISTRY_BUCKET_S3_PATH_STYLE", Value: "1"})
		}
	}
	return env
}

// distributionConfig is distribution's config.yml: its storage, and the
// door's tokens as its only way in.
func distributionConfig(h *hyperv1.Hagane, httpSecret string) ([]byte, error) {
	storage := map[string]any{"delete": map[string]any{"enabled": true}}
	if h.Spec.Registry.Bucket == nil {
		storage["filesystem"] = map[string]any{"rootdirectory": distributionDir}
	} else {
		bucket, root := haganeRegistryBucket(h)
		region := h.Spec.Registry.Bucket.Region
		if region == "" {
			region = "us-east-1"
		}
		s3 := map[string]any{"region": region, "bucket": bucket, "rootdirectory": "/" + root}
		if e := h.Spec.Blobs.Endpoint; e != "" {
			s3["regionendpoint"] = e
		}
		if h.Spec.Blobs.PathStyle {
			s3["forcepathstyle"] = true
		}
		storage["s3"] = s3
		if !haganeRegistryRedirect(h) {
			storage["redirect"] = map[string]any{"disable": true}
		}
	}
	cfg := map[string]any{
		"version":    "0.1",
		"log":        map[string]any{"fields": map[string]any{"service": "distribution"}},
		fieldStorage: storage,
		"http": map[string]any{
			"addr": fmt.Sprintf(":%d", distributionPort), "relativeurls": true, "secret": httpSecret,
		},
		"auth": map[string]any{"token": map[string]any{
			"realm": "http://unused.invalid/", "service": "distribution", "issuer": "hagane-registry",
			"jwks": "/etc/distribution/jwks/" + jwksKey, "signingalgorithms": []string{"ES256"},
		}},
	}
	// JSON is YAML, and keeps the keys in order.
	return json.MarshalIndent(cfg, "", "  ")
}

// haganeRegistryDoorPod is the door's pod: the server's, running
// hagane registry, without the API's volume of blobs.
func haganeRegistryDoorPod(h *hyperv1.Hagane, hash string) corev1.PodTemplateSpec {
	pod := haganeServerPod(h, hash)
	pod.Labels = haganeLabels(h, registryComponent)
	c := &pod.Spec.Containers[0]
	c.Args = []string{"registry"}
	c.Ports = slices.DeleteFunc(c.Ports, func(p corev1.ContainerPort) bool { return p.Name == "authz" })
	c.Env = slices.DeleteFunc(c.Env, func(e corev1.EnvVar) bool {
		return strings.HasPrefix(e.Name, "HAGANE_AUTHZ_") || e.Name == "HAGANE_BLOB_URL"
	})
	c.VolumeMounts = slices.DeleteFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "blobs" })
	pod.Spec.Volumes = slices.DeleteFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == "blobs" })
	return pod
}

// distributionPod is distribution's pod: its config and the JWKS, whose
// hash rolls it, and its volume or the bucket's credentials.
func distributionPod(h *hyperv1.Hagane, jwksHash string) corev1.PodTemplateSpec {
	image := h.Spec.Registry.Image
	if image == "" {
		image = defaultImage(distributionImage)
	}
	mounts := []corev1.VolumeMount{
		{Name: "config", MountPath: "/etc/distribution/config", ReadOnly: true},
		{Name: "jwks", MountPath: "/etc/distribution/jwks", ReadOnly: true},
		{Name: tmpVolume, MountPath: tmpDir},
	}
	volumes := []corev1.Volume{
		secretKeyVolume("config", haganeDistribution(h), distributionConfigKey, distributionConfigKey),
		secretKeyVolume("jwks", haganeRegistryJWKS(h), jwksKey, jwksKey),
		{Name: tmpVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	var envFrom []corev1.EnvFromSource
	if h.Spec.Registry.Bucket == nil {
		mounts = append(mounts, corev1.VolumeMount{Name: distributionComponent, MountPath: distributionDir})
		volumes = append(volumes, corev1.Volume{Name: distributionComponent, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: haganeDistribution(h)}}})
	} else if cs := h.Spec.Blobs.CredentialsSecret; cs != nil {
		envFrom = append(envFrom, corev1.EnvFromSource{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: *cs}})
	}
	c := corev1.Container{
		Name:    distributionComponent,
		Image:   image,
		Command: []string{"registry"},
		Args:    []string{"serve", "/etc/distribution/config/" + distributionConfigKey},
		EnvFrom: envFrom,
		Ports:   []corev1.ContainerPort{{Name: httpPortName, ContainerPort: distributionPort}},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/", Port: intstr.FromString(httpPortName)}},
			PeriodSeconds: 5, FailureThreshold: 3,
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/", Port: intstr.FromString(httpPortName)}},
			PeriodSeconds: 10, FailureThreshold: 6,
		},
		SecurityContext: haganeContainerSecurity(),
		VolumeMounts:    mounts,
	}
	if res := h.Spec.Registry.Resources; res != nil {
		c.Resources = *res
	}
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: haganeLabels(h, distributionComponent),
			Annotations: map[string]string{haganeConfigHash: jwksHash}},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: new(false),
			SecurityContext:              haganePodSecurity(),
			NodeSelector:                 h.Spec.NodeSelector,
			Tolerations:                  h.Spec.Tolerations,
			Containers:                   []corev1.Container{c},
			Volumes:                      volumes,
		},
	}
}

// podDistributionContainer is distribution as a container of the pod:
// distributionPod's, with its volumes prefixed (a pod's volume names are
// its own, across containers), its port named apart from serve's, its
// probes by number, and Hagane's user, as in a cell. The pod's fsGroup
// makes its volume writable.
func podDistributionContainer(h *hyperv1.Hagane, hash string) (corev1.Container, []corev1.Volume) {
	pod := distributionPod(h, hash)
	c := pod.Spec.Containers[0]
	vols := make([]corev1.Volume, 0, len(pod.Spec.Volumes))
	for _, v := range pod.Spec.Volumes {
		v.Name = "registry-" + v.Name
		vols = append(vols, v)
	}
	for i := range c.VolumeMounts {
		c.VolumeMounts[i].Name = "registry-" + c.VolumeMounts[i].Name
	}
	c.Ports = []corev1.ContainerPort{{Name: podDistributionPortName, ContainerPort: distributionPort}}
	for _, p := range []*corev1.Probe{c.ReadinessProbe, c.LivenessProbe} {
		p.HTTPGet.Port = intstr.FromInt32(distributionPort)
	}
	c.SecurityContext.RunAsUser = new(int64(haganeUID))
	c.SecurityContext.RunAsGroup = new(int64(haganeUID))
	return c, vols
}

// podHasDistribution is whether the StatefulSet's pod runs distribution.
func podHasDistribution(sts *appsv1.StatefulSet) bool {
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name == distributionComponent {
			return true
		}
	}
	return false
}

// podRegistry readies the registry's part of the pod before serve's
// template is written: distribution's config and volume, and the JWKS it
// trusts. It returns the hash that rolls the pod when they change, or ""
// while registry-jwks hasn't printed the keys yet, and when to look again.
func (r *HaganeReconciler) podRegistry(ctx context.Context, h *hyperv1.Hagane) (string, time.Duration, error) {
	if !haganeRegistryOn(h) {
		return "", 0, nil
	}
	if err := r.upsertDistributionInputs(ctx, h); err != nil {
		return "", 0, err
	}
	jwks, wake, err := r.reconcileRegistryJWKS(ctx, h)
	if err != nil || !jwks {
		if err == nil {
			r.wait(h, conditionRegistryReady, reasonProgressing, "waiting for registry-jwks to print the keys distribution trusts")
		}
		return "", wake, err
	}
	hash, err := r.secretsHash(ctx, h, haganeRegistryJWKS(h), haganeDistribution(h))
	return hash, wake, err
}

// jwksDue says whether the JWKS Secret needs printing again.
func jwksDue(h *hyperv1.Hagane, s *corev1.Secret, now time.Time) (bool, time.Duration) {
	if len(s.Data[jwksKey]) == 0 || s.Annotations[jwksPrintedImage] != haganeImage(h) {
		return true, 0
	}
	at, err := time.Parse(time.RFC3339, s.Annotations[jwksPrintedAt])
	if err != nil {
		return true, 0
	}
	if left := at.Add(jwksRefresh).Sub(now); left > 0 {
		return false, left
	}
	return true, 0
}

// reconcileRegistryJWKS keeps the JWKS Secret, running registry-jwks when
// it is missing, an hour old, or printed by another image. It says whether
// there is one, and when to look again.
func (r *HaganeReconciler) reconcileRegistryJWKS(ctx context.Context, h *hyperv1.Hagane) (bool, time.Duration, error) {
	s := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Name: haganeRegistryJWKS(h), Namespace: h.Namespace}, s)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, 0, err
	}
	have := err == nil && len(s.Data[jwksKey]) > 0
	due, left := jwksDue(h, s, time.Now())
	if !due {
		return have, left, nil
	}
	name := haganeRegistryJWKS(h) + "-" + haganeVersionSuffix(haganeImage(h))
	spec := haganeCommandJob(h, haganeImage(h), jwksContainer, "registry-jwks", "--out", corev1.TerminationMessagePathDefault)
	spec.Template.Labels = haganeSelector(h, jwksComponent)
	state, err := r.runJob(ctx, h, name, jwksComponent, spec)
	if err != nil {
		return have, 0, err
	}
	job := &batchv1.Job{}
	switch state {
	case jobRunning:
		return have, time.Minute, nil
	case jobFailed:
		r.mark(h, conditionRegistryReady, metav1.ConditionFalse, "JWKSFailed",
			"registry-jwks ("+name+") failed"+r.jobStuckDetail(ctx, h, name)+"; delete the Job to run it again")
		return have, 0, nil
	}
	if err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: h.Namespace}, job); err != nil {
		return have, 0, err
	}
	out, done, err := r.jwksReader().JWKS(ctx, job)
	if err != nil || !done {
		return have, time.Minute, err
	}
	jwks, err := parseJWKS(out)
	if err != nil {
		r.mark(h, conditionRegistryReady, metav1.ConditionFalse, "JWKSFailed", err.Error())
		return have, 0, nil
	}
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: haganeRegistryJWKS(h), Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, sec, jwksComponent, func() error {
		if sec.Annotations == nil {
			sec.Annotations = map[string]string{}
		}
		sec.Annotations[jwksPrintedAt] = time.Now().UTC().Format(time.RFC3339)
		sec.Annotations[jwksPrintedImage] = haganeImage(h)
		sec.Data = map[string][]byte{jwksKey: jwks}
		return nil
	}); err != nil {
		return have, 0, err
	}
	if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
		return true, 0, err
	}
	return true, jwksRefresh, nil
}

func (r *HaganeReconciler) jwksReader() RegistryJWKSReader {
	if r.RegistryJWKS != nil {
		return r.RegistryJWKS
	}
	return PodStatusJWKSReader{Client: r.Client}
}

// upsertHaganeRegistry keeps the registry when spec.registry is set, and
// deletes it when not. It says whether it is ready, and when to look again.
func (r *HaganeReconciler) upsertHaganeRegistry(ctx context.Context, h *hyperv1.Hagane, hash string) (bool, time.Duration, error) {
	door := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: haganeRegistry(h), Namespace: h.Namespace}}
	doorSvc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: haganeRegistry(h), Namespace: h.Namespace}}
	dist := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: haganeDistribution(h), Namespace: h.Namespace}}
	distSvc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: haganeDistribution(h), Namespace: h.Namespace}}
	if !haganeRegistryOn(h) {
		meta.RemoveStatusCondition(&h.Status.Conditions, conditionRegistryReady)
		// The JWKS, distribution's Secret and its volume stay: the bytes
		// are people's images.
		return false, 0, r.deleteHaganeOwned(ctx, h, door, doorSvc, dist, distSvc)
	}
	if haganePod(h) {
		// serve is the door, and distribution is in the pod.
		if err := r.deleteHaganeOwned(ctx, h, door, doorSvc, dist, distSvc); err != nil {
			return false, 0, err
		}
		return r.podRegistryReady(ctx, h)
	}
	jwks, wake, err := r.reconcileRegistryJWKS(ctx, h)
	if err != nil {
		return false, 0, err
	}
	if err := r.upsert(ctx, h, door, registryComponent, func() error {
		door.Spec.Replicas = new(haganeRegistryReplicas(h))
		door.Spec.Selector = &metav1.LabelSelector{MatchLabels: haganeSelector(h, registryComponent)}
		door.Spec.Strategy = rollingNoUnavailable()
		door.Spec.Template = haganeRegistryDoorPod(h, hash)
		return nil
	}); err != nil {
		return false, 0, err
	}
	for _, s := range []struct {
		svc       *corev1.Service
		component string
		port      int32
	}{{doorSvc, registryComponent, 80}, {distSvc, distributionComponent, distributionPort}} {
		svc := s.svc
		if err := r.upsert(ctx, h, svc, s.component, func() error {
			svc.Spec.Selector = haganeSelector(h, s.component)
			svc.Spec.Ports = []corev1.ServicePort{{Name: httpPortName, Port: s.port, TargetPort: intstr.FromString(httpPortName)}}
			return nil
		}); err != nil {
			return false, 0, err
		}
	}
	if err := r.upsertDistributionInputs(ctx, h); err != nil {
		return false, 0, err
	}
	if !jwks {
		r.wait(h, conditionRegistryReady, reasonProgressing, "waiting for registry-jwks to print the keys distribution trusts")
		return false, wake, nil
	}
	distHash, err := r.secretsHash(ctx, h, haganeRegistryJWKS(h), haganeDistribution(h))
	if err != nil {
		return false, 0, err
	}
	if err := r.upsert(ctx, h, dist, distributionComponent, func() error {
		dist.Spec.Replicas = new(distributionReplicas(h))
		dist.Spec.Selector = &metav1.LabelSelector{MatchLabels: haganeSelector(h, distributionComponent)}
		if h.Spec.Registry.Bucket == nil {
			dist.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
		} else {
			// Restarted in turn when the JWKS changes, as Hagane's guide says.
			dist.Spec.Strategy = rollingNoUnavailable()
		}
		dist.Spec.Template = distributionPod(h, distHash)
		return nil
	}); err != nil {
		return false, 0, err
	}
	if door.Status.AvailableReplicas == 0 || dist.Status.AvailableReplicas == 0 {
		r.wait(h, conditionRegistryReady, reasonProgressing, fmt.Sprintf(
			"waiting for the registry: %d of %d doors and %d of %d distribution replicas available",
			door.Status.AvailableReplicas, haganeRegistryReplicas(h), dist.Status.AvailableReplicas, distributionReplicas(h)))
		return false, wake, nil
	}
	where := haganeURL(h)
	if host := h.Spec.Registry.Host; host != "" {
		where = "https://" + host
	}
	r.mark(h, conditionRegistryReady, metav1.ConditionTrue, "Available", "the registry is at "+where+
		" ("+strconv.Itoa(int(door.Status.AvailableReplicas))+" doors)")
	return true, wake, nil
}

// upsertDistributionInputs keeps distribution's config, with the secret
// its replicas share, and, without a bucket, its volume.
func (r *HaganeReconciler) upsertDistributionInputs(ctx context.Context, h *hyperv1.Hagane) error {
	if _, err := r.keepSecret(ctx, h, haganeDistribution(h), distributionComponent, func(data map[string][]byte) error {
		secret := string(data["http-secret"])
		if secret == "" {
			var err error
			if secret, err = randString(32); err != nil {
				return err
			}
			data["http-secret"] = []byte(secret)
		}
		cfg, err := distributionConfig(h, secret)
		data[distributionConfigKey] = cfg
		return err
	}); err != nil {
		return err
	}
	if h.Spec.Registry.Bucket == nil {
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: haganeDistribution(h), Namespace: h.Namespace}}
		if err := r.upsert(ctx, h, pvc, distributionComponent, func() error {
			if !pvc.CreationTimestamp.IsZero() {
				return nil
			}
			size, class := haganeSize(nil), ""
			if s := h.Spec.Registry.Storage; s != nil {
				size, class = haganeSize(s.Size), s.StorageClassName
			}
			pvc.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
			pvc.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: size}
			if class != "" {
				pvc.Spec.StorageClassName = new(class)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// podRegistryReady marks the registry in the pod: ready once the pod runs
// distribution, which podRegistry let its template have. It says when to
// print the JWKS again.
func (r *HaganeReconciler) podRegistryReady(ctx context.Context, h *hyperv1.Hagane) (bool, time.Duration, error) {
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKey{Name: h.Name, Namespace: h.Namespace}, sts); err != nil {
		return false, 0, client.IgnoreNotFound(err)
	}
	var wake time.Duration
	waiting := "waiting for registry-jwks to print the keys distribution trusts"
	s := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Name: haganeRegistryJWKS(h), Namespace: h.Namespace}, s); err == nil {
		if len(s.Data[jwksKey]) > 0 {
			waiting = "waiting for distribution in the pod " + h.Name + "-0"
		}
		if due, left := jwksDue(h, s, time.Now()); !due {
			wake = left
		}
	} else if !apierrors.IsNotFound(err) {
		return false, 0, err
	}
	if !podHasDistribution(sts) || !podRolledOut(sts) {
		r.wait(h, conditionRegistryReady, reasonProgressing, waiting)
		return false, wake, nil
	}
	where := haganeURL(h)
	if host := h.Spec.Registry.Host; host != "" {
		where = "https://" + host
	}
	r.mark(h, conditionRegistryReady, metav1.ConditionTrue, "Available", "the registry is at "+where+
		" (served by "+h.Name+"-0)")
	return true, wake, nil
}
