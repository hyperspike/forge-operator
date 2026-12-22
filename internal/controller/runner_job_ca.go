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
	"bytes"
	"context"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// Job containers trust the forge's private CA, when it has one, so that
// actions/checkout, git, curl and the like reach it. Most of those tools
// take only a whole bundle, which replaces the image's, not an extra CA, so
// the operator writes both: the CA alone, for Node's NODE_EXTRA_CA_CERTS,
// and a bundle of the public roots the operator's image trusts plus the CA.
const (
	// jobCABundleKey is the file holding the bundle, beside runnerCAKey.
	jobCABundleKey = "bundle.crt"
	// jobCAVolume and jobCADir mount the job CA ConfigMap into job
	// containers.
	jobCAVolume = "forge-ca"
	jobCADir    = "/etc/forge-ca"
	// daemonJobCADir is where the Docker daemon finds the job CA
	// ConfigMap, to bind-mount it into job containers. It is outside /etc
	// and /run, which rootless Docker copies when it starts.
	daemonJobCADir = "/forge-ca"
	// forgeCAEnv is the file job pods find the forge's private CA in, which
	// also issued the MCP server's certificate.
	forgeCAEnv = "FORGE_CA_CERT"
	// nodeExtraCAEnv adds a CA to the ones Node trusts; unlike
	// SSL_CERT_FILE it keeps the system roots.
	nodeExtraCAEnv = "NODE_EXTRA_CA_CERTS"
)

// jobCABundleEnv are the variables pointed at the bundle: OpenSSL's (and
// Go's, Ruby's and Python's ssl module), git's, curl's and Python
// requests'.
var jobCABundleEnv = []string{"SSL_CERT_FILE", "GIT_SSL_CAINFO", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE"}

// systemRootFiles are where the operator's image may keep the public roots,
// as crypto/x509 looks for them on Linux.
var systemRootFiles = []string{
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/ssl/ca-bundle.pem",
	"/etc/pki/tls/cacert.pem",
	"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
	"/etc/ssl/cert.pem",
}

// systemRoots are the public roots the operator trusts, nil when its image
// has none, in which case jobs get the CA alone and no bundle.
var systemRoots = sync.OnceValue(func() []byte {
	for _, f := range systemRootFiles {
		if b, err := os.ReadFile(f); err == nil && len(bytes.TrimSpace(b)) > 0 { // #nosec G304 -- a fixed list of system paths
			return b
		}
	}
	return nil
})

func runnerJobCAName(runner *hyperv1.Runner) string {
	return runner.Name + "-job-ca"
}

// jobCAData is the job CA ConfigMap's data, nil when the forge's
// certificate needs no extra CA.
func jobCAData(ca, roots []byte) map[string]string {
	if len(bytes.TrimSpace(ca)) == 0 {
		return nil
	}
	data := map[string]string{runnerCAKey: string(ca)}
	if len(roots) > 0 {
		var b strings.Builder
		b.Write(roots)
		if !bytes.HasSuffix(roots, []byte("\n")) {
			b.WriteByte('\n')
		}
		b.Write(ca)
		data[jobCABundleKey] = b.String()
	}
	return data
}

// jobCAEnv is the environment of job containers that trust the forge's
// CA, sorted by name, nil when it has none.
func jobCAEnv(t runnerTarget) []corev1.EnvVar {
	if len(t.caPEM) == 0 {
		return nil
	}
	ca := jobCADir + "/" + runnerCAKey
	env := []corev1.EnvVar{{Name: forgeCAEnv, Value: ca}, {Name: nodeExtraCAEnv, Value: ca}}
	if len(systemRoots()) > 0 {
		for _, name := range jobCABundleEnv {
			env = append(env, corev1.EnvVar{Name: name, Value: jobCADir + "/" + jobCABundleKey})
		}
	}
	slices.SortFunc(env, func(a, b corev1.EnvVar) int { return strings.Compare(a.Name, b.Name) })
	return env
}

// jobCAVolumeSource is the job CA ConfigMap as a volume of the files job
// containers read, without the registry CAs it holds for the daemon.
func jobCAVolumeSource(runner *hyperv1.Runner) corev1.VolumeSource {
	items := []corev1.KeyToPath{{Key: runnerCAKey, Path: runnerCAKey}}
	if len(systemRoots()) > 0 {
		items = append(items, corev1.KeyToPath{Key: jobCABundleKey, Path: jobCABundleKey})
	}
	return corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: runnerJobCAName(runner)},
		Items:                items,
	}}
}

// jobCAContainerOptions are the Docker options that give a job container
// the forge's CA: the job CA ConfigMap, bind-mounted from the daemon's
// filesystem, and the variables pointing at it. Empty when the forge has
// no private CA.
func jobCAContainerOptions(t runnerTarget) string {
	env := jobCAEnv(t)
	if env == nil {
		return ""
	}
	opts := []string{"-v", daemonJobCADir + ":" + jobCADir + ":ro"}
	for _, e := range env {
		opts = append(opts, "-e", e.Name+"="+e.Value)
	}
	return strings.Join(opts, " ")
}

// applyJobCA mounts the job CA ConfigMap into the container that runs the
// jobs' Docker daemon: the job containers' files at daemonJobCADir, for
// jobCAContainerOptions to bind-mount, and the registry CAs as the
// daemon's certs.d. Kubernetes-backend job pods mount the job containers'
// files themselves, through gitea-runner's pod template, and run no
// daemon.
func applyJobCA(runner *hyperv1.Runner, t runnerTarget, tmpl *corev1.PodTemplateSpec) {
	if kubernetesBackend(runner) {
		return
	}
	pod := &tmpl.Spec
	daemon := &pod.Containers[0]
	for i := range pod.InitContainers {
		if pod.InitContainers[i].Name == "daemon" {
			daemon = &pod.InitContainers[i]
		}
	}
	if len(t.caPEM) > 0 {
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: jobCAVolume, VolumeSource: jobCAVolumeSource(runner)})
		daemon.VolumeMounts = append(daemon.VolumeMounts, corev1.VolumeMount{Name: jobCAVolume, MountPath: daemonJobCADir, ReadOnly: true})
	}
	applyRegistryCA(runner, t, pod, daemon, runner.Spec.Rootless && !runner.Spec.UserNamespaces)
}

// addJobCAPodTemplate adds the job CA ConfigMap and the variables pointing
// at it to a Kubernetes-backend job pod template's spec.
func addJobCAPodTemplate(runner *hyperv1.Runner, t runnerTarget, spec map[string]any) {
	env := jobCAEnv(t)
	if env == nil {
		return
	}
	volumes, _ := spec["volumes"].([]any)
	spec["volumes"] = append(volumes, unstructuredList([]corev1.Volume{{Name: jobCAVolume, VolumeSource: jobCAVolumeSource(runner)}})...)
	containers, _ := spec["containers"].([]any)
	var job map[string]any
	for _, c := range containers {
		if m, ok := c.(map[string]any); ok && m["name"] == "job" {
			job = m
		}
	}
	if job == nil {
		job = map[string]any{"name": "job"}
		containers = append(containers, job)
	}
	existing, _ := job["env"].([]any)
	job["env"] = append(existing, unstructuredList(env)...)
	mounts, _ := job["volumeMounts"].([]any)
	job["volumeMounts"] = append(mounts, unstructuredList([]corev1.VolumeMount{{Name: jobCAVolume, MountPath: jobCADir, ReadOnly: true}})...)
	spec["containers"] = containers
}

// upsertRunnerJobCA writes the job CA ConfigMap when the forge has a
// private CA, and removes it, once no runner pod mounts it, when it no
// longer has.
func (r *RunnerReconciler) upsertRunnerJobCA(ctx context.Context, runner *hyperv1.Runner, t runnerTarget) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: runnerJobCAName(runner), Namespace: runner.Namespace}}
	data := jobCAData(t.caPEM, systemRoots())
	if reg := registryCAData(t); reg != nil {
		if data == nil {
			data = map[string]string{}
		}
		maps.Copy(data, reg)
	}
	if data == nil {
		return r.pruneRunnerObject(ctx, runner, cm)
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		cm.Labels = labels(runner.Name)
		cm.Data = data
		return controllerutil.SetControllerReference(runner, cm, r.Scheme)
	})
	return err
}
