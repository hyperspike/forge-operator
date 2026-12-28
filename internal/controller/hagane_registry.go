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
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// The OCI registry (Hagane's docs/guides/registry.md): Hagane's door,
// hagane registry, in front of a CNCF distribution that only Hagane
// reaches. distribution trusts the tokens the door signs through a JWKS
// file it reads only at start, which a hagane registry-jwks Job prints;
// the operator keeps it in a Secret and rolls distribution when it changes.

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

	// maxJWKS bounds the JWKS read from the Job's log.
	maxJWKS = 64 << 10
)

func haganeRegistry(h *hyperv1.Hagane) string     { return h.Name + "-registry" }
func haganeDistribution(h *hyperv1.Hagane) string { return h.Name + "-distribution" }
func haganeRegistryJWKS(h *hyperv1.Hagane) string { return h.Name + "-registry-jwks" }
func haganeRegistryOn(h *hyperv1.Hagane) bool     { return h.Spec.Registry != nil }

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

// PodLogJWKSReader reads the JWKS from the Job's pod's log: Hagane's image
// has no shell to write it anywhere else, and registry-jwks has no flag to.
type PodLogJWKSReader struct {
	Client    client.Client
	Clientset kubernetes.Interface
}

// JWKS implements RegistryJWKSReader.
func (p PodLogJWKSReader) JWKS(ctx context.Context, job *batchv1.Job) ([]byte, bool, error) {
	if p.Clientset == nil {
		return nil, false, fmt.Errorf("no clientset to read registry-jwks' log")
	}
	pods := &corev1.PodList{}
	if err := p.Client.List(ctx, pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{batchv1.JobNameLabel: job.Name}); err != nil {
		return nil, false, err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name != jwksContainer || cs.State.Terminated == nil || cs.State.Terminated.ExitCode != 0 {
				continue
			}
			limit := int64(maxJWKS)
			out, err := p.Clientset.CoreV1().Pods(pod.Namespace).
				GetLogs(pod.Name, &corev1.PodLogOptions{Container: jwksContainer, LimitBytes: &limit}).DoRaw(ctx)
			if err != nil {
				return nil, false, fmt.Errorf("the registry-jwks log: %w", err)
			}
			return out, true, nil
		}
	}
	return nil, false, nil
}

// parseJWKS takes the JSON object in out, the last line that is one (the
// log may hold other lines before it), and checks it is a key set with a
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
	env := []corev1.EnvVar{{Name: "HAGANE_REGISTRY_STORAGE_URL",
		Value: fmt.Sprintf("http://%s.%s.svc:%d", haganeDistribution(h), h.Namespace, distributionPort)}}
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
	spec := haganeCommandJob(h, haganeImage(h), jwksContainer, "registry-jwks")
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
	return PodLogJWKSReader{Client: r.Client}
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
		return false, 0, err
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
			return false, 0, err
		}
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
