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
	corev1 "k8s.io/api/core/v1"
)

const (
	// runnerContainer is the name of the container that runs gitea-runner
	// in every runner pod.
	runnerContainer = "runner"

	// usernsSocketDir holds the Docker daemon's socket, shared by the
	// daemon and runner containers of a pod with its own user namespace.
	usernsSocketDir = "/run/docker"
	// usernsDockerDir is the Docker daemon's data directory, a volume in
	// every daemon container.
	usernsDockerDir = "/var/lib/docker"
	// dockerDataVolume holds the Docker daemon's images and containers.
	dockerDataVolume = "docker-data"
)

// usernsDaemonScript starts a root Docker daemon as root of the pod's own
// user namespace, which is an unprivileged user on the node.
//
// Rootless Docker isn't used there: its nested user namespace leaves job
// containers fewer IDs than the pod's 65536, too few for images with files
// owned by nobody (65534), and its slirp4netns network needs /dev/net/tun,
// which a pod with its own user namespace can't mount from the node. A root
// daemon gives job containers the pod's IDs, and veth pairs need no tun.
//
// runc can't create the job containers' cgroups: the pod's cgroup belongs
// to the node's root, outside the pod's user namespace, so its files can't
// be written. A wrapper drops each container's cgroup path from its bundle
// and runs runc with --rootless, which then leaves cgroups alone, as it
// does for rootless Docker: job containers get no resource limits of their
// own, and the pod's limits still apply to them all. It wraps the runc on
// PATH, which both containerd's shim and BuildKit run.
//
// The node's nf_tables modules can't be loaded from a user namespace; the
// daemon uses legacy iptables when nftables doesn't work, as the image's
// entrypoint does. The entrypoint itself isn't run, since its dind script
// moves the container into a child cgroup, which it can't create either.
const usernsDaemonScript = `set -eu
mkdir -p /opt/userns
cat > /opt/userns/runc <<'EOF'
#!/bin/sh
prev=
for a do
	case $prev in --bundle | -b) bundle=$a ;; esac
	case $a in --bundle=*) bundle=${a#--bundle=} ;; esac
	prev=$a
done
if [ -n "${bundle:-}" ] && [ -f "$bundle/config.json" ]; then
	sed -i -e 's/"cgroupsPath":"[^"]*",//' -e 's/,"cgroupsPath":"[^"]*"//' "$bundle/config.json"
fi
exec /usr/local/bin/runc --rootless=true "$@"
EOF
chmod 0755 /opt/userns/runc
PATH=/opt/userns:$PATH
if ! iptables -nL > /dev/null 2>&1 && /usr/local/sbin/.iptables-legacy/iptables -nL > /dev/null 2>&1; then
	PATH=/usr/local/sbin/.iptables-legacy:$PATH
fi
export PATH
exec dockerd --host=unix://` + usernsSocketDir + `/docker.sock --exec-opt native.cgroupdriver=cgroupfs`

// usernsDaemonCapabilities are the capabilities the root Docker daemon
// needs, within the pod's user namespace, in place of privileged mode,
// which a pod with its own user namespace can't have.
var usernsDaemonCapabilities = []corev1.Capability{
	"AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "MKNOD",
	"NET_ADMIN", "NET_BIND_SERVICE", "NET_RAW", "SETFCAP", "SETGID", "SETPCAP",
	"SETUID", "SYS_ADMIN", "SYS_CHROOT", "SYS_PTRACE",
}

// usernsRunnerPod runs gitea-runner against a root Docker daemon in a
// native sidecar, as dindRunnerPod does, but in the pod's own user
// namespace (hostUsers: false) and unprivileged: a job that escapes its
// container lands as an unprivileged user on the node. The daemon gets an
// unmasked /proc, unconfined seccomp and AppArmor profiles and the
// capabilities it needs; see usernsDaemonScript for what it can't do.
func usernsRunnerPod(common []corev1.EnvVar) corev1.PodSpec {
	unmasked := corev1.UnmaskedProcMount
	socket := corev1.VolumeMount{Name: "docker-socket", MountPath: usernsSocketDir}
	return corev1.PodSpec{
		HostUsers: new(false),
		Volumes: []corev1.Volume{
			{Name: "docker-socket", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			// dockerd's overlay storage can't be on the container's own
			// overlay root filesystem.
			{Name: dockerDataVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
		InitContainers: []corev1.Container{
			{
				Name:          "daemon",
				Image:         defaultImage(dindImage),
				Command:       []string{"sh", "-c", usernsDaemonScript},
				RestartPolicy: new(corev1.ContainerRestartPolicyAlways),
				SecurityContext: &corev1.SecurityContext{
					RunAsUser:                new(int64(0)),
					RunAsGroup:               new(int64(0)),
					AllowPrivilegeEscalation: new(true),
					ProcMount:                &unmasked,
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined},
					AppArmorProfile:          &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined},
					Capabilities: &corev1.Capabilities{
						Drop: []corev1.Capability{dropAll},
						Add:  usernsDaemonCapabilities,
					},
				},
				// The runner starts once the daemon's socket exists.
				StartupProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						Exec: &corev1.ExecAction{Command: []string{"test", "-S", usernsSocketDir + "/docker.sock"}},
					},
					PeriodSeconds:    2,
					FailureThreshold: 150,
				},
				VolumeMounts: []corev1.VolumeMount{
					socket,
					{Name: dockerDataVolume, MountPath: usernsDockerDir},
				},
			},
		},
		Containers: []corev1.Container{
			{
				// The image's entrypoint, tini and run.sh, execs
				// gitea-runner, so it gets the kubelet's SIGTERM.
				Name:  runnerContainer,
				Image: defaultImage(runnerImage),
				Env: append([]corev1.EnvVar{
					{Name: "DOCKER_HOST", Value: "unix://" + usernsSocketDir + "/docker.sock"},
				}, common...),
				VolumeMounts: []corev1.VolumeMount{
					socket,
					{Name: dataVolume, MountPath: runnerDataDir},
				},
			},
		},
	}
}
