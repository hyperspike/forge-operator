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
	"time"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmetav1 "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// The distributed issue index (Hagane's docs/design/search.md, P5). Only a
// process that is a node uses the index: one without HAGANE_SEARCH_DIR
// searches in Postgres. So with spec.search the API runs as the nodes, a
// StatefulSet whose pods keep their name and volume across restarts, and
// the Deployment has no replicas. Nodes talk gRPC in mutual TLS from a CA
// of their own: any certificate it signs may read every repo's issue ids.

const (
	conditionSearchReady = "SearchReady"
	searchComponent      = "hagane-search"
	searchPort           = 9500
	searchPortName       = "search"
	searchDir            = "/var/lib/hagane/search"
	searchTLSDir         = "/etc/hagane/search-tls"
	searchVolume         = "search"
	searchTLSVolume      = "search-tls"

	// haganeServeLabel marks every pod that serves Hagane's API, the
	// Deployment's and the search nodes', for the Services and policies
	// (the Deployment's own selector can't change).
	haganeServeLabel = "hyperspike.io/hagane-serve"

	fieldPodName = "metadata.name"
)

func haganeSearch(h *hyperv1.Hagane) string    { return h.Name + "-search" }
func haganeSearchCA(h *hyperv1.Hagane) string  { return h.Name + "-search-ca" }
func haganeSearchTLS(h *hyperv1.Hagane) string { return h.Name + "-search-tls" }
func haganeSearchOn(h *hyperv1.Hagane) bool    { return h.Spec.Search != nil && !haganePod(h) }
func haganeServeSelector(h *hyperv1.Hagane) map[string]string {
	return map[string]string{appInstanceLabel: h.Name, appPartOfLabel: haganeApp, haganeServeLabel: labelTrue}
}

func haganeSearchNodes(h *hyperv1.Hagane) int32 {
	if s := h.Spec.Search; s != nil && s.Nodes != nil {
		return *s.Nodes
	}
	return 3
}

// haganeAPIReplicas is how many API pods run: the search nodes, or the
// Deployment's replicas.
func haganeAPIReplicas(h *hyperv1.Hagane) int32 {
	if haganeSearchOn(h) {
		return haganeSearchNodes(h)
	}
	return haganeReplicas(h)
}

// upsertSearchCA keeps the nodes' CA, self-signed and signing only the
// nodes' certificate, and that certificate: one for every node, named by
// the headless Service.
func (r *HaganeReconciler) upsertSearchCA(ctx context.Context, h *hyperv1.Hagane) error {
	ca := &certv1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: haganeSearchCA(h), Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, ca, searchComponent, func() error {
		ca.Spec = certv1.CertificateSpec{
			IsCA:       true,
			CommonName: h.Name + " search CA",
			SecretName: haganeSearchCA(h),
			IssuerRef:  cmetav1.IssuerReference{Name: haganeSelfSigned(h), Kind: "Issuer", Group: certManagerGroup},
			Duration:   &metav1.Duration{Duration: 10 * 365 * 24 * time.Hour},
			PrivateKey: &certv1.CertificatePrivateKey{Algorithm: certv1.ECDSAKeyAlgorithm, Size: 256},
		}
		return nil
	}); err != nil {
		return err
	}
	issuer := &certv1.Issuer{ObjectMeta: metav1.ObjectMeta{Name: haganeSearchCA(h), Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, issuer, searchComponent, func() error {
		issuer.Spec.IssuerConfig = certv1.IssuerConfig{CA: &certv1.CAIssuer{SecretName: haganeSearchCA(h)}}
		return nil
	}); err != nil {
		return err
	}
	svc := haganeSearch(h)
	return r.upsertHaganeCert(ctx, h, haganeSearchTLS(h), searchComponent, haganeSearchCA(h), certv1.CertificateSpec{
		CommonName: svc,
		DNSNames: []string{"*." + svc + "." + h.Namespace + ".svc", "*." + svc + "." + h.Namespace + ".svc.cluster.local",
			svc + "." + h.Namespace + ".svc"},
		Usages: []certv1.KeyUsage{certv1.UsageServerAuth, certv1.UsageClientAuth, certv1.UsageDigitalSignature},
	})
}

// haganeSearchPod is the API's pod as a search node: the same serve, with
// its shards' volume, its name for the index, and the nodes' TLS.
func haganeSearchPod(h *hyperv1.Hagane, hash string) corev1.PodTemplateSpec {
	pod := haganeServerPod(h, hash)
	pod.Labels = haganeLabels(h, searchComponent)
	pod.Labels[haganeServeLabel] = labelTrue
	c := &pod.Spec.Containers[0]
	c.Env = append([]corev1.EnvVar{
		{Name: "HAGANE_SEARCH_NODE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: fieldPodName}}},
	}, c.Env...)
	c.Env = append(c.Env,
		corev1.EnvVar{Name: "HAGANE_SEARCH_DIR", Value: searchDir},
		corev1.EnvVar{Name: "HAGANE_SEARCH_LISTEN", Value: fmt.Sprintf(":%d", searchPort)},
		corev1.EnvVar{Name: "HAGANE_SEARCH_ADVERTISE",
			Value: fmt.Sprintf("$(HAGANE_SEARCH_NODE).%s.%s.svc:%d", haganeSearch(h), h.Namespace, searchPort)},
		corev1.EnvVar{Name: "HAGANE_SEARCH_TLS_CA", Value: searchTLSDir + "/" + caCertKey},
		corev1.EnvVar{Name: "HAGANE_SEARCH_TLS_CERT", Value: searchTLSDir + "/tls.crt"},
		corev1.EnvVar{Name: "HAGANE_SEARCH_TLS_KEY", Value: searchTLSDir + "/tls.key"},
	)
	c.Ports = append(c.Ports, corev1.ContainerPort{Name: searchPortName, ContainerPort: searchPort})
	c.VolumeMounts = append(c.VolumeMounts,
		corev1.VolumeMount{Name: searchVolume, MountPath: searchDir},
		corev1.VolumeMount{Name: searchTLSVolume, MountPath: searchTLSDir, ReadOnly: true})
	if res := h.Spec.Search.Resources; res != nil {
		c.Resources = *res
	}
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: searchTLSVolume, VolumeSource: corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: haganeSearchTLS(h), DefaultMode: new(int32(0o440))}}})
	return pod
}

// upsertHaganeSearch keeps the nodes: their CA and certificate, the
// headless Service they reach each other by, and the StatefulSet. It says
// how many are ready.
func (r *HaganeReconciler) upsertHaganeSearch(ctx context.Context, h *hyperv1.Hagane, hash string) (*appsv1.StatefulSet, error) {
	if err := r.upsertSearchCA(ctx, h); err != nil {
		return nil, err
	}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: haganeSearch(h), Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, svc, searchComponent, func() error {
		svc.Spec.ClusterIP = corev1.ClusterIPNone
		// A node's peers dial it while it starts: it claims shards first.
		svc.Spec.PublishNotReadyAddresses = true
		svc.Spec.Selector = haganeSelector(h, searchComponent)
		svc.Spec.Ports = []corev1.ServicePort{{Name: searchPortName, Port: searchPort, TargetPort: intstr.FromString(searchPortName)}}
		return nil
	}); err != nil {
		return nil, err
	}
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: haganeSearch(h), Namespace: h.Namespace}}
	if err := r.upsert(ctx, h, sts, searchComponent, func() error {
		sts.Spec.Replicas = new(haganeSearchNodes(h))
		sts.Spec.ServiceName = haganeSearch(h)
		sts.Spec.Selector = &metav1.LabelSelector{MatchLabels: haganeSelector(h, searchComponent)}
		// Nodes find each other through Postgres, not by order.
		sts.Spec.PodManagementPolicy = appsv1.ParallelPodManagement
		sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
		sts.Spec.Template = haganeSearchPod(h, hash)
		if sts.CreationTimestamp.IsZero() {
			// The claim template can't change once made.
			class := h.Spec.Search.Storage.StorageClassName
			claim := corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: searchVolume},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceStorage: haganeSize(h.Spec.Search.Storage.Size)}},
				},
			}
			if class != "" {
				claim.Spec.StorageClassName = new(class)
			}
			sts.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{claim}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return sts, nil
}

// markSearch sets SearchReady from the nodes' StatefulSet.
func (r *HaganeReconciler) markSearch(h *hyperv1.Hagane, sts *appsv1.StatefulSet) {
	want := haganeSearchNodes(h)
	if sts.Status.ReadyReplicas < want {
		r.mark(h, conditionSearchReady, metav1.ConditionFalse, reasonProgressing,
			fmt.Sprintf("%d of %d search nodes ready", sts.Status.ReadyReplicas, want))
		return
	}
	r.mark(h, conditionSearchReady, metav1.ConditionTrue, "Available", fmt.Sprintf("%d search nodes ready", want))
}

// searchRolledOut says every replica of sts runs its template, with
// image, and is ready.
func searchRolledOut(sts *appsv1.StatefulSet, image string) bool {
	if sts.Status.ObservedGeneration < sts.Generation || len(sts.Spec.Template.Spec.Containers) == 0 ||
		sts.Spec.Template.Spec.Containers[0].Image != image {
		return false
	}
	want := int32(1)
	if sts.Spec.Replicas != nil {
		want = *sts.Spec.Replicas
	}
	s := sts.Status
	return s.UpdatedReplicas == want && s.ReadyReplicas == want && s.Replicas == want &&
		(s.UpdateRevision == "" || s.CurrentRevision == s.UpdateRevision)
}
