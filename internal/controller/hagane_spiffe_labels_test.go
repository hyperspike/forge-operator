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
	"maps"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The operator's ClusterSPIFFEID selects its pod by the pod's own labels,
// without the per-rollout hash, which would leave the next rollout's pods
// without an SVID.
func TestWorkloadLabels(t *testing.T) {
	t.Parallel()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
		"control-plane": "controller-manager", "example.com/tier": "spiffe-trial", "pod-template-hash": "9d5496856"}}}
	want := map[string]string{"control-plane": "controller-manager", "example.com/tier": "spiffe-trial"}
	if got := WorkloadLabels(pod); !maps.Equal(got, want) {
		t.Fatalf("WorkloadLabels = %v, want %v", got, want)
	}
}
