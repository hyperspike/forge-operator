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

// Package audit derives an audit log for a forge that has none (Forgejo)
// from outside it: a logical-decoding change feed over an allowlist of the
// forge's security tables. Events are written in Gitea 28's audit event
// format, with Gitea's action names, so one consumer reads both forges.
// See docs/design/anvil-forgejo-audit.md.
//
// The package is forge-independent: a backend supplies the Schema, which
// lists the tables, classifies every column and maps row changes to
// events.
package audit

import (
	"time"
)

// Entity types, Gitea's audit ScopeType values.
const (
	TypeSystem       = "system"
	TypeUser         = "user"
	TypeOrganization = "organization"
	TypeRepository   = "repository"
)

// Origins, Gitea's audit Origin values. An event no request explains has
// no origin.
const (
	OriginUI     = "ui"
	OriginAPI    = "api"
	OriginSystem = "system"
)

// Attribution levels, metadata.attribution: how sure anvil is of the actor.
const (
	// AttributionExact: one request explains the change.
	AttributionExact = "exact"
	// AttributionInferred: several requests could, all by one user.
	AttributionInferred = "inferred"
	// AttributionAmbiguous: requests by different users could.
	AttributionAmbiguous = "ambiguous"
	// AttributionSystem: anvil made the change itself.
	AttributionSystem = "system"
	// AttributionNone: nothing explains it, such as a cron job, a command
	// run in the pod or a dropped access-log line.
	AttributionNone = "none"
)

// Metadata keys anvil adds to every event, beside the event's own.
const (
	MetaAttribution = "attribution"
	MetaSource      = "source"
	MetaLSN         = "lsn"
	MetaForge       = "forge"
	MetaTable       = "table"
	MetaRow         = "row"
	MetaChanged     = "changed"
	MetaAnvilOp     = "anvil_operation"
	MetaActorKind   = "actor_kind"
	MetaRequestID   = "request_id"
	MetaCandidates  = "candidates"
)

// SourceChangefeed marks events derived from the change feed.
const SourceChangefeed = "changefeed"

// ActionGap is emitted when the change feed lost changes: its slot was
// missing or invalidated while anvil had confirmed a position before.
const ActionGap = "system:audit:gap"

// EntityRef is Gitea's audit EntityRef.
type EntityRef struct {
	Type string `json:"type"`
	ID   int64  `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

// Event is one audit event, shaped exactly as Gitea 28's eventJSON
// (models/audit/audit_event.go) so a consumer reads both forges alike.
type Event struct {
	Action          string         `json:"action"`
	Actor           EntityRef      `json:"actor"`
	ActorCredential string         `json:"actor_credential,omitempty"`
	Impersonator    *EntityRef     `json:"impersonator,omitempty"`
	Scope           EntityRef      `json:"scope"`
	Message         string         `json:"message"`
	Metadata        map[string]any `json:"metadata,omitempty"`
	Time            time.Time      `json:"time"`
	IPAddress       string         `json:"ip_address"`
	Origin          string         `json:"origin"`
}

// NewEvent is an event with its action, scope and message; the feed adds
// the rest.
func NewEvent(action string, scope EntityRef, message string) Event {
	return Event{Action: action, Scope: scope, Message: message, Metadata: map[string]any{}}
}

// SystemScope is the scope of an instance-wide object.
func SystemScope() EntityRef { return EntityRef{Type: TypeSystem} }

// systemActor is the actor of a change nothing explains, or one anvil
// made: Gitea's own system actor.
func systemActor(name string) EntityRef {
	return EntityRef{Type: TypeSystem, Name: name}
}
