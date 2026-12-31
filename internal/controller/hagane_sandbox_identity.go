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
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// An agent scale set's agent.identity gives its sandboxes a SPIFFE
// identity, for what lies outside Hagane (design §6).

const (
	// SpiffeTokenFilesCommand is the manager's subcommand that keeps a
	// sandbox's token files, as its sidecar.
	SpiffeTokenFilesCommand = "spiffe-token-files" // #nosec G101 -- a name, not a credential

	spiffeRoleSandbox = "sandbox"

	workloadAPIVolume   = "spiffe-workload-api"
	workloadAPIDir      = "/spiffe-workload-api"
	tokenFilesVolume    = "spiffe-token-files"  // #nosec G101 -- a name, not a credential
	tokenFilesDir       = "/spiffe-token-files" // #nosec G101 -- a path, not a credential
	tokenFilesContainer = "spiffe-token-files"  // #nosec G101 -- a name, not a credential
	spiffeSocketEnv     = "SPIFFE_ENDPOINT_SOCKET"

	reasonSandboxIdentity = "SandboxIdentityRefused"
)

// sandboxIdentity is how a scale set's pods reach the Workload API, once
// their ID is registered; nil when they have no identity.
type sandboxIdentity struct {
	id  string
	api hyperv1.HaganeWorkloadAPI
	// image runs the token files' sidecar: the operator's own.
	image string
}

// syncSandboxIdentity registers the sandbox's ID, in spireControllerManager
// mode, and says how its pods get it; or why they can't yet.
func (r *HaganeRunnerScaleSetReconciler) syncSandboxIdentity(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet) (
	*sandboxIdentity, *agentBlocked, error) {
	var ident *hyperv1.RunnerAgentIdentity
	if s.Spec.Agent != nil {
		ident = s.Spec.Agent.Identity
	}
	if ident == nil {
		return nil, nil, deleteClusterSPIFFEIDs(ctx, r.Client, s, r.spireServed(), spiffeRoleSandbox)
	}
	out := &sandboxIdentity{id: ident.ID, image: r.RotationImage}
	if len(ident.TokenFiles) > 0 && out.image == "" {
		return nil, &agentBlocked{reasonSandboxIdentity, "tokenFiles need the operator's image, which the operator wasn't given"}, nil
	}
	seen := map[string]bool{}
	for _, f := range ident.TokenFiles {
		if seen[path.Base(f.Path)] {
			return nil, &agentBlocked{reasonSandboxIdentity, "tokenFiles' paths must end in different names: " + path.Base(f.Path)}, nil
		}
		seen[path.Base(f.Path)] = true
	}
	var h *hyperv1.Hagane
	if ref := s.Spec.HaganeRef; ref != nil {
		h = &hyperv1.Hagane{}
		err := r.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: ref.Name}, h)
		if apierrors.IsNotFound(err) {
			return nil, &agentBlocked{reasonHaganeNotSPIFFE, "the Hagane " + ref.Name + " named by haganeRef doesn't exist"}, nil
		}
		if err != nil {
			return nil, nil, err
		}
		if h.Spec.Spiffe == nil {
			h = nil
		}
	}
	if h == nil {
		if out.id == "" {
			return nil, &agentBlocked{reasonSandboxIdentity,
				"agent.identity needs an id, or a haganeRef to a Hagane with spec.spiffe"}, nil
		}
		return out, nil, deleteClusterSPIFFEIDs(ctx, r.Client, s, r.spireServed(), spiffeRoleSandbox)
	}
	out.api = h.Spec.Spiffe.WorkloadAPI
	own := "spiffe://" + h.Spec.Spiffe.TrustDomain + "/forge-operator/sandbox/" + s.Namespace + "/"
	if out.id == "" {
		out.id = own + s.Name
	}
	if h.Spec.Spiffe.SpireControllerManager == nil {
		return out, nil, deleteClusterSPIFFEIDs(ctx, r.Client, s, r.spireServed(), spiffeRoleSandbox)
	}
	// What the operator registers stays in the scale set's own
	// namespace's sandbox IDs.
	if !strings.HasPrefix(out.id, own) {
		return nil, &agentBlocked{reasonSandboxIdentity, "the operator registers only IDs under " + own +
			" for a sandbox; leave agent.identity.id empty"}, nil
	}
	if !r.spireServed() {
		return nil, &agentBlocked{reasonControllerManagerAbsent, "spire-controller-manager's ClusterSPIFFEID isn't installed"}, nil
	}
	sa := "default"
	if t := s.Spec.Template; t != nil && t.Spec.ServiceAccountName != "" {
		sa = t.Spec.ServiceAccountName
	}
	w := OperatorWorkload{Namespace: s.Namespace, ServiceAccount: sa,
		Labels: map[string]string{appNameLabel: haganeRunnerApp, haganeScaleSetLabel: s.Name}}
	if err := upsertClusterSPIFFEID(ctx, r.Client, s, h.Spec.Spiffe, spiffeRoleSandbox, out.id, w); err != nil {
		return nil, nil, err
	}
	return out, nil, nil
}

// identifyHaganePod gives a sandbox pod the Workload API and, with
// tokenFiles, the sidecar that keeps them, read-only in the runner.
func identifyHaganePod(s *hyperv1.HaganeRunnerScaleSet, si *sandboxIdentity, spec *corev1.PodSpec) {
	if si == nil || s.Spec.Agent == nil || s.Spec.Agent.Identity == nil {
		return
	}
	src := corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{Driver: "csi.spiffe.io", ReadOnly: new(true)}}
	switch {
	case si.api.HostPath != "":
		src = corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: si.api.HostPath,
			Type: new(corev1.HostPathDirectory)}}
	case si.api.CSIDriver != "":
		src.CSI.Driver = si.api.CSIDriver
	}
	sock := si.api.SocketName
	if sock == "" {
		sock = "spire-agent.sock"
	}
	socketEnv := corev1.EnvVar{Name: spiffeSocketEnv, Value: "unix://" + workloadAPIDir + "/" + sock}
	apiMount := corev1.VolumeMount{Name: workloadAPIVolume, MountPath: workloadAPIDir, ReadOnly: true}
	spec.Volumes = append(spec.Volumes, corev1.Volume{Name: workloadAPIVolume, VolumeSource: src})
	c := haganeRunnerContainer(spec)
	c.Env = append(c.Env, socketEnv)
	c.VolumeMounts = append(c.VolumeMounts, apiMount)

	files := s.Spec.Agent.Identity.TokenFiles
	if len(files) == 0 {
		return
	}
	spec.Volumes = append(spec.Volumes, corev1.Volume{Name: tokenFilesVolume, VolumeSource: corev1.VolumeSource{
		EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: new(resource.MustParse("1Mi"))}}})
	args := []string{SpiffeTokenFilesCommand}
	dirs := map[string]bool{}
	for _, f := range files {
		args = append(args, "--file", f.Audience+"="+tokenFilesDir+"/"+path.Base(f.Path))
		if d := path.Dir(f.Path); !dirs[d] {
			dirs[d] = true
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: tokenFilesVolume, MountPath: d, ReadOnly: true})
		}
		if f.Env != "" {
			c.Env = append(c.Env, corev1.EnvVar{Name: f.Env, Value: f.Path})
		}
	}
	always := corev1.ContainerRestartPolicyAlways
	spec.InitContainers = append(spec.InitContainers, corev1.Container{
		Name: tokenFilesContainer, Image: si.image, Command: []string{operatorBinary}, Args: args,
		RestartPolicy: &always,
		Env:           []corev1.EnvVar{socketEnv},
		VolumeMounts:  []corev1.VolumeMount{apiMount, {Name: tokenFilesVolume, MountPath: tokenFilesDir}},
		// Started once every file is written, so the job finds them.
		StartupProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{
			Command: append([]string{operatorBinary, SpiffeTokenFilesCommand, "--check"}, args[1:]...)}},
			PeriodSeconds: 1, FailureThreshold: 120},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")}},
		SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true),
			RunAsNonRoot: new(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
	})
}
