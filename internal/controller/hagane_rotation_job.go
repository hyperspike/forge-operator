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
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// Each scale set has a CronJob that rotates its token daily with the
// operator's own image (/manager rotate-hagane-token), so a token doesn't
// run out while the controller is stopped. Its ServiceAccount may only
// read and update the one Secret.

// RotateHaganeTokenCommand is the manager's subcommand the CronJob runs.
const RotateHaganeTokenCommand = "rotate-hagane-token"

const (
	// operatorBinary is the manager in the operator's image.
	operatorBinary = "/manager"
)

// haganeRotationName names the CronJob, its ServiceAccount, Role and
// RoleBinding: within a CronJob's 52 characters.
func haganeRotationName(s *hyperv1.HaganeRunnerScaleSet) string {
	name := s.Name + "-hagane-token-rotation"
	if len(name) <= 52 {
		return name
	}
	sum := sha256.Sum256([]byte(s.Name))
	return s.Name[:30] + "-hagane-rot-" + hex.EncodeToString(sum[:4])
}

// haganeRotationSchedule is daily, at a minute of the day fixed by the
// scale set's identity, so many scale sets don't rotate at once.
func haganeRotationSchedule(s *hyperv1.HaganeRunnerScaleSet) string {
	sum := sha256.Sum256([]byte(s.Namespace + "/" + s.Name))
	m := binary.BigEndian.Uint32(sum[:4]) % (24 * 60)
	return fmt.Sprintf("%d %d * * *", m%60, m/60)
}

// upsertHaganeRotationJob makes the scale set's rotation CronJob and its
// RBAC, all owned by the scale set. Without the operator's image it makes
// none, and the controller alone rotates.
func (r *HaganeRunnerScaleSetReconciler) upsertHaganeRotationJob(ctx context.Context, s *hyperv1.HaganeRunnerScaleSet) error {
	if r.RotationImage == "" || s.Spec.CredentialsSecretRef == nil {
		return nil
	}
	name := haganeRotationName(s)
	labels := map[string]string{appNameLabel: "hagane-token-rotation", haganeScaleSetLabel: s.Name}
	meta := func(o metav1.Object) {
		o.SetLabels(labels)
	}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, sa, func() error {
		meta(sa)
		return controllerutil.SetControllerReference(s, sa, r.Scheme)
	}); err != nil {
		return fmt.Errorf("service account: %w", err)
	}
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, role, func() error {
		meta(role)
		role.Rules = []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"},
			ResourceNames: []string{s.Spec.CredentialsSecretRef.Name}, Verbs: []string{verbGet, "update"}}}
		return controllerutil.SetControllerReference(s, role, r.Scheme)
	}); err != nil {
		return fmt.Errorf("role: %w", err)
	}
	rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, rb, func() error {
		meta(rb)
		rb.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindRole, Name: name}
		rb.Subjects = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: name, Namespace: s.Namespace}}
		return controllerutil.SetControllerReference(s, rb, r.Scheme)
	}); err != nil {
		return fmt.Errorf("role binding: %w", err)
	}
	cj := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, cj, func() error {
		meta(cj)
		cj.Spec.Schedule = haganeRotationSchedule(s)
		cj.Spec.ConcurrencyPolicy = batchv1.ForbidConcurrent
		cj.Spec.StartingDeadlineSeconds = new(int64(6 * 3600))
		cj.Spec.SuccessfulJobsHistoryLimit = new(int32(1))
		cj.Spec.FailedJobsHistoryLimit = new(int32(3))
		cj.Spec.JobTemplate.Spec = haganeRotationJobSpec(s, r.RotationImage, name, labels)
		return controllerutil.SetControllerReference(s, cj, r.Scheme)
	}); err != nil {
		return fmt.Errorf("cron job: %w", err)
	}
	return nil
}

func haganeRotationJobSpec(s *hyperv1.HaganeRunnerScaleSet, image, sa string, labels map[string]string) batchv1.JobSpec {
	ref := *s.Spec.CredentialsSecretRef
	args := []string{RotateHaganeTokenCommand, "--namespace=" + s.Namespace, "--secret=" + ref.Name, "--key=" + ref.Key,
		"--url=" + s.Spec.URL, "--org=" + s.Spec.Org}
	if s.Spec.Repository != "" {
		args = append(args, "--repository="+s.Spec.Repository)
	}
	c := corev1.Container{
		Name: "rotate", Image: image, Command: []string{operatorBinary}, Args: args,
		SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true),
			Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")}},
	}
	pod := corev1.PodSpec{
		ServiceAccountName: sa, RestartPolicy: corev1.RestartPolicyNever,
		SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: new(true),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
	}
	if ca := s.Spec.CASecretRef; ca != nil {
		c.Args = append(c.Args, "--ca-file="+haganeCADir+"/"+haganeCAFile)
		c.VolumeMounts = []corev1.VolumeMount{{Name: haganeCAVolume, MountPath: haganeCADir, ReadOnly: true}}
		pod.Volumes = []corev1.Volume{{Name: haganeCAVolume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: ca.Name, Items: []corev1.KeyToPath{{Key: ca.Key, Path: haganeCAFile}}}}}}
	}
	pod.Containers = []corev1.Container{c}
	return batchv1.JobSpec{
		BackoffLimit: new(int32(2)), ActiveDeadlineSeconds: new(int64(600)),
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: pod},
	}
}

// OperatorImage finds the image the operator runs as, for the rotation
// CronJobs: the image of the container in its own Pod (named by HOSTNAME,
// in the namespace of its service account) that runs /manager.
func OperatorImage(ctx context.Context, c client.Reader) (string, error) {
	pod, err := OperatorPod(ctx, c)
	if err != nil {
		return "", err
	}
	for _, ct := range pod.Spec.Containers {
		if slices.Contains(ct.Command, operatorBinary) || ct.Name == "manager" {
			return ct.Image, nil
		}
	}
	return "", fmt.Errorf("no manager container in pod %s", pod.Name)
}

// OperatorPod reads the operator's own pod: POD_NAME, else HOSTNAME, in the
// namespace of its ServiceAccount token.
func OperatorPod(ctx context.Context, c client.Reader) (*corev1.Pod, error) {
	ns, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return nil, fmt.Errorf("the operator's namespace: %w", err)
	}
	name := os.Getenv("POD_NAME")
	if name == "" {
		name = os.Getenv("HOSTNAME")
	}
	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: strings.TrimSpace(string(ns)), Name: name}, pod); err != nil {
		return nil, fmt.Errorf("the operator's pod: %w", err)
	}
	return pod, nil
}
