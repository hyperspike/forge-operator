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
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// metricsForgeName names the Forge the metrics tests use.
const metricsForgeName = "web"

func metricsScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{hyperv1.AddToScheme, corev1.AddToScheme, monitoringv1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func readyCondition(status metav1.ConditionStatus) []metav1.Condition {
	return []metav1.Condition{{Type: conditionReady, Status: status, Reason: "Test", LastTransitionTime: metav1.Now()}}
}

// TestStatusCollector reports Ready, the forge's version and backups from
// the cache, and nothing on a replica that isn't the leader.
func TestStatusCollector(t *testing.T) {
	scheduled := metav1.NewTime(time.Unix(1_800_000_000, 0))
	succeeded := metav1.NewTime(time.Unix(1_800_000_600, 0))
	objs := []client.Object{
		&hyperv1.Forge{
			ObjectMeta: metav1.ObjectMeta{Name: metricsForgeName, Namespace: "a"},
			Spec: hyperv1.ForgeSpec{
				Image:  "codeberg.org/forgejo/forgejo:13",
				Backup: &hyperv1.GiteaBackupSpec{Schedule: "0 3 * * *"},
			},
			Status: hyperv1.ForgeStatus{
				Conditions: readyCondition(metav1.ConditionTrue), Version: "13.0.1", Image: "codeberg.org/forgejo/forgejo:13",
				Backup: &hyperv1.GiteaBackupStatus{LastScheduleTime: &scheduled, LastSuccessfulTime: &succeeded},
			},
		},
		// Backups configured but none completed: success is reported as 0.
		&hyperv1.Forge{
			ObjectMeta: metav1.ObjectMeta{Name: "new", Namespace: "b"},
			Spec:       hyperv1.ForgeSpec{Backup: &hyperv1.GiteaBackupSpec{Schedule: "0 3 * * *", Suspend: true}},
			Status:     hyperv1.ForgeStatus{Conditions: readyCondition(metav1.ConditionFalse)},
		},
		&hyperv1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: "b1", Namespace: "a"},
			Spec:       hyperv1.BackupSpec{Instance: hyperv1.InstanceType{Name: metricsForgeName}},
			Status:     hyperv1.BackupStatus{Phase: hyperv1.BackupCompleted},
		},
		&hyperv1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: "b2", Namespace: "a"},
			Spec:       hyperv1.BackupSpec{Instance: hyperv1.InstanceType{Name: metricsForgeName}},
			Status:     hyperv1.BackupStatus{Phase: hyperv1.BackupFailed},
		},
		&hyperv1.User{
			ObjectMeta: metav1.ObjectMeta{Name: "bob", Namespace: "a"},
			Status:     hyperv1.UserStatus{Conditions: readyCondition(metav1.ConditionTrue)},
		},
		// No Ready condition yet.
		&hyperv1.Repo{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "a"}},
	}
	reader := fake.NewClientBuilder().WithScheme(metricsScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&hyperv1.Forge{}, &hyperv1.Backup{}, &hyperv1.User{}).Build()
	elected := make(chan struct{})
	c := &StatusCollector{Reader: reader, Elected: elected}

	if n := testutil.CollectAndCount(c); n != 0 {
		t.Fatalf("a replica waiting for the lease reported %d series", n)
	}
	close(elected)

	want := `
# HELP forge_operator_backup_last_schedule_timestamp_seconds When a Forge's backup schedule last created a Backup. Absent without a schedule or while suspended.
# TYPE forge_operator_backup_last_schedule_timestamp_seconds gauge
forge_operator_backup_last_schedule_timestamp_seconds{name="web",namespace="a"} 1.8e+09
# HELP forge_operator_backup_last_success_timestamp_seconds When a Forge's latest completed Backup finished; 0 while none has, with backups configured.
# TYPE forge_operator_backup_last_success_timestamp_seconds gauge
forge_operator_backup_last_success_timestamp_seconds{name="web",namespace="a"} 1.8000006e+09
forge_operator_backup_last_success_timestamp_seconds{name="new",namespace="b"} 0
# HELP forge_operator_backups Backups of a Forge, by phase.
# TYPE forge_operator_backups gauge
forge_operator_backups{name="web",namespace="a",phase="Completed"} 1
forge_operator_backups{name="web",namespace="a",phase="Failed"} 1
forge_operator_backups{name="web",namespace="a",phase="Pending"} 0
forge_operator_backups{name="web",namespace="a",phase="Running"} 0
forge_operator_backups{name="new",namespace="b",phase="Completed"} 0
forge_operator_backups{name="new",namespace="b",phase="Failed"} 0
forge_operator_backups{name="new",namespace="b",phase="Pending"} 0
forge_operator_backups{name="new",namespace="b",phase="Running"} 0
# HELP forge_operator_forge_info A Forge's flavor (gitea or forgejo), running version and image.
# TYPE forge_operator_forge_info gauge
forge_operator_forge_info{flavor="forgejo",image="codeberg.org/forgejo/forgejo:13",name="web",namespace="a",version="13.0.1"} 1
forge_operator_forge_info{flavor="gitea",image="",name="new",namespace="b",version=""} 1
# HELP forge_operator_resource_ready 1 when the resource's Ready condition is True, 0 otherwise.
# TYPE forge_operator_resource_ready gauge
forge_operator_resource_ready{kind="Forge",name="web",namespace="a"} 1
forge_operator_resource_ready{kind="Forge",name="new",namespace="b"} 0
forge_operator_resource_ready{kind="Repo",name="r",namespace="a"} 0
forge_operator_resource_ready{kind="User",name="bob",namespace="a"} 1
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}

func metricsReconciler(t *testing.T, objs ...client.Object) *ForgeReconciler {
	t.Helper()
	s := metricsScheme(t)
	return &ForgeReconciler{
		Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(),
		Scheme:   s,
		Recorder: events.NewFakeRecorder(20),
	}
}

func metricsForge() *hyperv1.Forge {
	return &hyperv1.Forge{
		ObjectMeta: metav1.ObjectMeta{Name: metricsForgeName, Namespace: "a", UID: types.UID("uid")},
		Spec:       hyperv1.ForgeSpec{Prometheus: true},
	}
}

// TestServiceMonitorScrapesAnvil scrapes the forge and anvil with the
// metrics token, labels both with the forge's name, and corrects a
// ServiceMonitor made before anvil was scraped.
func TestServiceMonitorScrapesAnvil(t *testing.T) {
	ctx := context.Background()
	g := metricsForge()
	old := &monitoringv1.ServiceMonitor{
		ObjectMeta: metav1.ObjectMeta{Name: metricsForgeName, Namespace: "a"},
		Spec:       monitoringv1.ServiceMonitorSpec{Endpoints: []monitoringv1.Endpoint{{Port: Metrics}}},
	}
	r := metricsReconciler(t, old)
	if err := r.upsertServiceMonitor(ctx, g); err != nil {
		t.Fatal(err)
	}
	sm := &monitoringv1.ServiceMonitor{}
	if err := r.Get(ctx, types.NamespacedName{Name: metricsForgeName, Namespace: "a"}, sm); err != nil {
		t.Fatal(err)
	}
	eps := sm.Spec.Endpoints
	if len(eps) != 2 || eps[0].Port != Metrics || eps[1].Port != anvilMetricsPortName {
		t.Fatalf("endpoints = %+v, want the forge's and anvil's", eps)
	}
	if eps[0].Scheme != nil {
		t.Errorf("forge scheme = %v without TLS", *eps[0].Scheme)
	}
	if eps[1].Scheme == nil || *eps[1].Scheme != monitoringv1.SchemeHTTPS {
		t.Errorf("anvil scheme = %v, want https", eps[1].Scheme)
	}
	for _, ep := range eps {
		if ep.Authorization == nil || ep.Authorization.Credentials.Name != "web-metrics-token" {
			t.Errorf("endpoint %s sends no metrics token", ep.Port)
		}
		if !slices.ContainsFunc(ep.RelabelConfigs, func(c monitoringv1.RelabelConfig) bool {
			return c.TargetLabel == labelForge && c.Replacement != nil && *c.Replacement == "web"
		}) {
			t.Errorf("endpoint %s doesn't label its series forge=web: %+v", ep.Port, ep.RelabelConfigs)
		}
	}

	if err := r.upsertServiceMonitorPG(ctx, g); err != nil {
		t.Fatal(err)
	}
	db := &monitoringv1.ServiceMonitor{}
	if err := r.Get(ctx, types.NamespacedName{Name: "web-db", Namespace: "a"}, db); err != nil {
		t.Fatal(err)
	}
	if len(db.Spec.Endpoints) != 1 || len(db.Spec.Endpoints[0].RelabelConfigs) != 1 {
		t.Errorf("database endpoints = %+v, want one labelled with the forge", db.Spec.Endpoints)
	}
}

// TestMetricsServiceAddsAnvilPort adds anvil's port to a metrics Service
// made before anvil was scraped.
func TestMetricsServiceAddsAnvilPort(t *testing.T) {
	ctx := context.Background()
	old := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web-metrics", Namespace: "a"},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{
			{Name: Metrics, Port: 80, TargetPort: intstr.FromString("http"), Protocol: corev1.ProtocolTCP},
		}},
	}
	r := metricsReconciler(t, old)
	if err := r.upsertMetricsService(ctx, metricsForge()); err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{}
	if err := r.Get(ctx, types.NamespacedName{Name: "web-metrics", Namespace: "a"}, svc); err != nil {
		t.Fatal(err)
	}
	if len(svc.Spec.Ports) != 2 || svc.Spec.Ports[1].TargetPort.StrVal != anvilMetricsPortName {
		t.Errorf("ports = %+v, want anvil's added", svc.Spec.Ports)
	}
}

// TestAnvilMetrics serves anvil's metrics with the forge's token only with
// spec.prometheus.
func TestAnvilMetrics(t *testing.T) {
	off := metricsForge()
	off.Spec.Prometheus = false
	if got := anvilMetricsAddress(off); got != "0" {
		t.Errorf("address without prometheus = %q, want 0 (off)", got)
	}
	c := &corev1.Container{}
	anvilMetrics(off, c)
	if len(c.Ports) != 0 || len(c.Env) != 0 {
		t.Errorf("without prometheus anvil got ports %v, env %v", c.Ports, c.Env)
	}

	on := metricsForge()
	if got := anvilMetricsAddress(on); got != ":8443" {
		t.Errorf("address = %q, want :8443", got)
	}
	anvilMetrics(on, c)
	if len(c.Ports) != 1 || c.Ports[0].Name != anvilMetricsPortName || c.Ports[0].ContainerPort != anvilMetricsPort {
		t.Errorf("ports = %+v", c.Ports)
	}
	if len(c.Env) != 1 || c.Env[0].Name != anvilMetricsTokenEnv ||
		c.Env[0].ValueFrom.SecretKeyRef.Name != "web-metrics-token" || c.Env[0].ValueFrom.SecretKeyRef.Key != metricsTokenKey {
		t.Errorf("env = %+v, want the metrics token", c.Env)
	}
}
