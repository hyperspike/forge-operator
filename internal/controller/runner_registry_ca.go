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
	"net/url"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// The jobs' Docker daemon pulls from and pushes to the forge's container
// registry itself, so a job's docker login, pull and push need the daemon,
// not the job container, to trust the forge's private CA. Docker reads a
// registry's extra CAs from certs.d/<host>/ca.crt, on top of the public
// roots, for that registry only. The job CA ConfigMap holds one for each of
// the forge's hosts whose certificate a private CA signed, and the daemon
// mounts them as its certs.d.
const (
	registryCAVolume = "registry-ca"
	// daemonCertsDir is where a root Docker daemon reads certs.d.
	daemonCertsDir = "/etc/docker/certs.d"
	// rootlessRegistryCADir is where a rootless daemon's certs.d is
	// mounted. Rootless Docker reads ~/.config/docker/certs.d, which the
	// runner's start script links here: a volume mounted under the home
	// directory would leave ~/.config/docker owned by root, where the
	// script writes daemon.json.
	rootlessRegistryCADir = "/forge-registry-ca"
)

// registryCA is a host of the forge's registry and the CA that signed its
// certificate.
type registryCA struct {
	host string
	ca   []byte
}

// registryHost is the host of a URL as Docker names its registry: with
// the port only when the URL has one. Empty when it doesn't parse.
func registryHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// publicHost is the host a Forge is reached at from outside the cluster,
// empty when its spec names none.
func publicHost(f *hyperv1.Forge) string {
	if f.Spec.Gateway != nil && f.Spec.Gateway.Host != "" {
		return f.Spec.Gateway.Host
	}
	return f.Spec.Ingress.Host
}

// addRegistry records that host's certificate is signed by ca, skipping an
// empty host or CA and a host already recorded.
func (t *runnerTarget) addRegistry(host string, ca []byte) {
	if host == "" || len(bytes.TrimSpace(ca)) == 0 {
		return
	}
	for _, r := range t.registries {
		if r.host == host {
			return
		}
	}
	t.registries = append(t.registries, registryCA{host: host, ca: ca})
	slices.SortFunc(t.registries, func(a, b registryCA) int { return strings.Compare(a.host, b.host) })
}

// addCA adds ca to the CAs job containers trust, unless it is already
// there.
func (t *runnerTarget) addCA(ca []byte) {
	ca = bytes.TrimSpace(ca)
	if len(ca) == 0 || bytes.Contains(t.caPEM, ca) {
		return
	}
	var b bytes.Buffer
	b.Write(t.caPEM)
	if b.Len() > 0 && !bytes.HasSuffix(t.caPEM, []byte("\n")) {
		b.WriteByte('\n')
	}
	b.Write(ca)
	b.WriteByte('\n')
	t.caPEM = b.Bytes()
}

// addPublicCA adds the CA of a managed Forge's public certificate, when a
// private one signed it, to the CAs job containers and their Docker daemon
// trust: the registry's token service, and the image names a cluster pulls,
// are on the public host. It is read on every reconcile.
func (r *RunnerReconciler) addPublicCA(ctx context.Context, t *runnerTarget, m *managedRunner) error {
	f := m.h.Instance
	if f == nil {
		return nil
	}
	ca, err := publicForgeCA(ctx, r.Client, f)
	if err != nil {
		return err
	}
	if host := publicHost(f); host != "" && len(bytes.TrimSpace(ca)) > 0 {
		t.addRegistry(host, ca)
		t.addCA(ca)
	}
	return nil
}

// registryCAKey is the job CA ConfigMap's key holding the CA of a host of
// the forge's registry. A ConfigMap key can't hold the colon of a port.
func registryCAKey(host string) string {
	return "registry-" + strings.ReplaceAll(host, ":", "_") + ".crt"
}

// registryCAData is the job CA ConfigMap's data for the daemon's certs.d.
func registryCAData(t runnerTarget) map[string]string {
	if len(t.registries) == 0 {
		return nil
	}
	data := map[string]string{}
	for _, r := range t.registries {
		data[registryCAKey(r.host)] = string(r.ca)
	}
	return data
}

// applyRegistryCA mounts the forge's registry CAs as the certs.d of the
// Docker daemon in daemon, which is the runner container when rootless.
func applyRegistryCA(runner *hyperv1.Runner, t runnerTarget, pod *corev1.PodSpec, daemon *corev1.Container, rootless bool) {
	if len(t.registries) == 0 {
		return
	}
	items := make([]corev1.KeyToPath, 0, len(t.registries))
	for _, r := range t.registries {
		items = append(items, corev1.KeyToPath{Key: registryCAKey(r.host), Path: r.host + "/ca.crt"})
	}
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: registryCAVolume, VolumeSource: corev1.VolumeSource{
		ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: runnerJobCAName(runner)},
			Items:                items,
		},
	}})
	dir := daemonCertsDir
	if rootless {
		dir = rootlessRegistryCADir
	}
	daemon.VolumeMounts = append(daemon.VolumeMounts, corev1.VolumeMount{Name: registryCAVolume, MountPath: dir, ReadOnly: true})
}
