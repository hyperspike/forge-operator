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
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pglogrepl"
)

// Attributor names the actor of a change's events. The change feed alone
// can't tell who made a change, so its own attributor marks anvil's writes
// and leaves the rest unattributed; the access log's correlator does
// better.
type Attributor interface {
	// Attribute sets ev's actor, IP address, origin and attribution
	// metadata for the change c, committed at t.
	Attribute(ev *Event, c *Change, t time.Time)
}

// feedAttributor knows only anvil's own writes, from the messages anvil
// emits beside them.
type feedAttributor struct{}

func (feedAttributor) Attribute(ev *Event, c *Change, _ time.Time) {
	attributeFromFeed(ev, c)
}

// attributeFromFeed attributes what the feed alone can: a change in a
// transaction anvil named is anvil's, and any other is no one's.
func attributeFromFeed(ev *Event, c *Change) {
	if len(c.Messages) > 0 {
		ev.Actor = systemActor(MessagePrefix)
		ev.Origin = OriginSystem
		ev.Metadata[MetaAttribution] = AttributionSystem
		ev.Metadata[MetaAnvilOp] = strings.Join(c.Messages, ",")
		return
	}
	ev.Actor = systemActor("")
	ev.Metadata[MetaAttribution] = AttributionNone
}

// events are the audit events of a committed transaction, in commit order.
func (s *Schema) events(tx *commit, names Names, a Attributor) []Event {
	var out []Event
	for _, c := range tx.Changes {
		t := s.Table(c.Table)
		if t == nil || t.Events == nil {
			continue
		}
		for _, ev := range t.Events(c, names) {
			ev.Time = tx.Time.UTC()
			md := map[string]any{
				MetaSource: SourceChangefeed,
				MetaLSN:    pglogrepl.LSN(tx.LSN).String(),
				MetaForge:  s.Forge,
				MetaTable:  c.Table,
				MetaRow:    rowValues(c.Row()),
			}
			if len(c.Changed) > 0 {
				md[MetaChanged] = c.Changed
			}
			for k, v := range ev.Metadata {
				md[k] = v
			}
			ev.Metadata = md
			a.Attribute(&ev, c, tx.Time)
			out = append(out, ev)
		}
	}
	return out
}

// rowValues is a row for JSON: NULL stays null.
func rowValues(r Row) map[string]any {
	out := make(map[string]any, len(r))
	for k, v := range r {
		if v == nil {
			out[k] = nil
		} else {
			out[k] = *v
		}
	}
	return out
}

// gapEvent records changes the feed may have lost between the last
// position it confirmed and now.
func gapEvent(forge, reason string, lastConfirmed, now time.Time) Event {
	md := map[string]any{
		MetaSource:      SourceChangefeed,
		MetaForge:       forge,
		MetaAttribution: AttributionSystem,
		"reason":        reason,
		"resumed":       now.UTC().Format(time.RFC3339),
	}
	msg := "The audit change feed lost changes made before " + now.UTC().Format(time.RFC3339)
	if !lastConfirmed.IsZero() {
		md["last_confirmed"] = lastConfirmed.UTC().Format(time.RFC3339)
		msg = fmt.Sprintf("The audit change feed lost changes made between %s and %s",
			lastConfirmed.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	return Event{
		Action:   ActionGap,
		Actor:    systemActor(MessagePrefix),
		Scope:    EntityRef{Type: TypeSystem},
		Message:  msg + ": " + reason + ".",
		Metadata: md,
		Time:     now.UTC(),
		Origin:   OriginSystem,
	}
}

// Sink receives events. Write returns only once the events are written,
// since the feed confirms their position to Postgres after it.
type Sink interface {
	Write(events []Event) error
}

// JSONSink writes one JSON event per line. anvil's logger writes to
// stderr, so on stdout this is the audit stream alone.
type JSONSink struct {
	mu sync.Mutex
	w  *bufio.Writer
	// count is called for each event written.
	count func(Event)
}

// NewJSONSink writes events to w, calling count, if set, for each one.
func NewJSONSink(w io.Writer, count func(Event)) *JSONSink {
	return &JSONSink{w: bufio.NewWriter(w), count: count}
}

func (s *JSONSink) Write(events []Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ev := range events {
		b, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if _, err := s.w.Write(append(b, '\n')); err != nil {
			return err
		}
	}
	if err := s.w.Flush(); err != nil {
		return err
	}
	if s.count != nil {
		for _, ev := range events {
			s.count(ev)
		}
	}
	return nil
}
