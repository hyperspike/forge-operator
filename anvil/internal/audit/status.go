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

package audit

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// States anvil reports, which the operator turns into AuditReady reasons.
const (
	// StatePending: the feed hasn't connected yet, for example while the
	// audit role's credentials or the slot are still being created.
	StatePending = "Pending"
	// StateDerived: the feed is streaming.
	StateDerived = "Derived"
	// StateSchemaDrift: an allowlisted table or column is missing. The
	// feed runs without it.
	StateSchemaDrift = "SchemaDrift"
	// StateSlotLagging: the slot retains over 80% of max_slot_wal_keep_size.
	StateSlotLagging = "SlotLagging"
	// StateDegraded: the feed streams, but no access-log lines arrive, so
	// events have no actor.
	StateDegraded = "Degraded"
	// StateError: the feed can't run; Message says why.
	StateError = "Error"
)

// StateAnnotation repeats the state on the ConfigMap's metadata.
const StateAnnotation = "hyperspike.io/audit-state"

// StatusKey is the ConfigMap key holding the status as JSON.
const StatusKey = "status"

// BotsKey is the ConfigMap key where the operator lists the forge's bot
// users, one name per line: the Users with spec.bot.
const BotsKey = "bots"

// Status is what anvil reports about its audit trail. It lives in a
// ConfigMap the operator creates and watches, rather than an annotation on
// the forge pod (lost with the pod, and the operator doesn't watch pods) or
// the Forge's status (which only the operator writes). Kept across pod
// restarts, it also holds the last confirmed position a gap event names.
type Status struct {
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
	// Missing lists the allowlisted tables and table.column names the
	// database doesn't have.
	Missing []string `json:"missing,omitempty"`
	// LastConfirmed is when the feed last confirmed a position to the
	// slot, and LastConfirmedLSN that position.
	LastConfirmed    *time.Time `json:"lastConfirmed,omitempty"`
	LastConfirmedLSN string     `json:"lastConfirmedLSN,omitempty"`
	// LagBytes is the WAL the slot retains.
	LagBytes int64 `json:"lagBytes,omitempty"`
	// AccessLogLast is when the last access-log line arrived.
	AccessLogLast *time.Time `json:"accessLogLast,omitempty"`
	Updated       time.Time  `json:"updated"`
}

// Reporter stores the Status.
type Reporter interface {
	Load(ctx context.Context) (Status, error)
	Report(ctx context.Context, s Status) error
}

// ConfigMapReporter writes the Status to a ConfigMap the operator created.
// It reads through Reader, the API server, so anvil needs no ConfigMap
// informer and only get and patch on that one ConfigMap.
type ConfigMapReporter struct {
	Reader client.Reader
	Client client.Writer
	Name   types.NamespacedName
}

func (r *ConfigMapReporter) Load(ctx context.Context) (Status, error) {
	var s Status
	cm := &corev1.ConfigMap{}
	if err := r.Reader.Get(ctx, r.Name, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return s, nil
		}
		return s, err
	}
	if v := cm.Data[StatusKey]; v != "" {
		_ = json.Unmarshal([]byte(v), &s)
	}
	return s, nil
}

func (r *ConfigMapReporter) Report(ctx context.Context, s Status) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{}
	if err := r.Reader.Get(ctx, r.Name, cm); err != nil {
		return err
	}
	if cm.Data[StatusKey] == string(b) {
		return nil
	}
	patch := client.MergeFrom(cm.DeepCopy())
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[StatusKey] = string(b)
	// The operator's cache keeps ConfigMaps without their data, so it
	// tells a change of state from the minutely progress report by this.
	if cm.Annotations == nil {
		cm.Annotations = map[string]string{}
	}
	cm.Annotations[StateAnnotation] = s.State
	return r.Client.Patch(ctx, cm, patch)
}

// Bots reads the bot users the operator lists in the ConfigMap.
func (r *ConfigMapReporter) Bots(ctx context.Context) ([]string, error) {
	cm := &corev1.ConfigMap{}
	if err := r.Reader.Get(ctx, r.Name, cm); err != nil {
		return nil, err
	}
	return strings.Fields(cm.Data[BotsKey]), nil
}

// botSource is a Reporter that also lists the forge's bot users.
type botSource interface {
	Bots(ctx context.Context) ([]string, error)
}

// nopReporter keeps the status in memory only.
type nopReporter struct{ s Status }

func (r *nopReporter) Load(context.Context) (Status, error) { return r.s, nil }
func (r *nopReporter) Report(_ context.Context, s Status) error {
	r.s = s
	return nil
}
