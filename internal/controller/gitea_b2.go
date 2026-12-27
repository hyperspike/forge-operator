/*
Copyright 2026.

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

	hyperv1 "hyperspike.io/forge-operator/api/v1"
	hclient "hyperspike.io/forge-operator/internal/client"
)

const (
	// webIdentityVolume holds the ServiceAccount token, for B2's audience,
	// that Gitea trades at B2's STS.
	webIdentityVolume = "b2-token"
	webIdentityDir    = "/var/run/secrets/backblaze"
	webIdentityFile   = "token"
	// webIdentityTTL is the token's lifetime; the kubelet refreshes it
	// before it runs out.
	webIdentityTTL int64 = 3600
)

// applyWebIdentity, for credentials webIdentity, gives the forge, anvil and
// the restore init container a ServiceAccount token for B2's audience, and
// the environment minio-go's credential chain reads it with: the role to
// assume and where the token is. Gitea's MINIO_IAM_ENDPOINT points the chain
// at B2's STS (storageSvc). Without the role, which upsertObjectRole puts on
// the ServiceAccount, the pod can't reach its bucket, so it's left as it is.
func applyWebIdentity(gitea *hyperv1.Forge, roleARN string, pod *corev1.PodSpec) {
	if gitea.Spec.ObjectStorage == nil || objectCredentials(gitea) != credentialsWebIdentity || roleARN == "" {
		return
	}
	ttl := webIdentityTTL
	pod.Volumes = append(pod.Volumes, corev1.Volume{
		Name: webIdentityVolume,
		VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
				Audience: hclient.B2Audience, ExpirationSeconds: &ttl, Path: webIdentityFile,
			}}},
		}},
	})
	env := []corev1.EnvVar{
		{Name: "AWS_ROLE_ARN", Value: roleARN},
		{Name: "AWS_WEB_IDENTITY_TOKEN_FILE", Value: webIdentityDir + "/" + webIdentityFile},
		{Name: "AWS_ROLE_SESSION_NAME", Value: gitea.Namespace + "-" + gitea.Name},
	}
	mount := corev1.VolumeMount{Name: webIdentityVolume, MountPath: webIdentityDir, ReadOnly: true}
	for _, c := range []*corev1.Container{
		containerNamed(pod.Containers, Gitea),
		containerNamed(pod.Containers, anvilContainer),
		containerNamed(pod.InitContainers, restoreContainer),
	} {
		if c == nil {
			continue
		}
		c.Env = append(c.Env, env...)
		c.VolumeMounts = append(c.VolumeMounts, mount)
	}
}
