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
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
)

// Class says what the feed does with a column. Every column of a published
// table has one, so that a column nobody reviewed never reaches the trail:
// a column the Schema doesn't name is dropped as the row is decoded.
type Class int

const (
	// Keep columns are written to events, and a change to one makes an
	// event.
	Keep Class = iota + 1
	// Hash columns are written as a hash of their value, which shows that
	// they changed without showing what they hold, such as a login
	// source's configuration. A change makes an event.
	Hash
	// Secret columns are never written, but a change to one makes an
	// event, such as a password hash or a TOTP secret.
	Secret
	// Ignore columns are never written, and a change to only them makes no
	// event: bookkeeping such as updated_unix, or counters.
	Ignore
)

// Op is a row change's operation.
type Op string

const (
	OpInsert Op = "insert"
	OpUpdate Op = "update"
	OpDelete Op = "delete"
)

// Row is a decoded row: the text values of its Keep columns, after the
// table's Transform, and the hashes of its Hash columns. A nil value is
// NULL. Secret and Ignore columns are never in it.
type Row map[string]*string

// Str is the column's value, or "" for NULL or a missing column.
func (r Row) Str(col string) string {
	if v := r[col]; v != nil {
		return *v
	}
	return ""
}

// Int is the column's value as an integer, or 0.
func (r Row) Int(col string) int64 {
	n, _ := strconv.ParseInt(r.Str(col), 10, 64)
	return n
}

// Bool is a boolean column's value: Postgres writes true as "t".
func (r Row) Bool(col string) bool {
	switch r.Str(col) {
	case "t", "true", "1":
		return true
	}
	return false
}

// Change is one row change from a committed transaction, decoded and
// filtered through the table's column classes.
type Change struct {
	Table string
	Op    Op
	// Old is the row before an update or delete, which REPLICA IDENTITY
	// FULL makes the publication send whole; New is the row after an
	// insert or update.
	Old, New Row
	// Changed lists, for an update, the Keep, Hash and Secret columns
	// whose values differ, sorted.
	Changed []string
	// LSN is the position of the transaction's commit.
	LSN uint64
	// Key is the row's primary key value, for deduplicating redelivered
	// changes with the LSN.
	Key string
	// Messages are the operations anvil named, through
	// pg_logical_emit_message, in the same transaction.
	Messages []string
}

// Row is the row the change is about: the new one, or the old one for a
// delete.
func (c *Change) Row() Row {
	if c.Op == OpDelete {
		return c.Old
	}
	return c.New
}

// Has reports whether an update changed any of cols.
func (c *Change) Has(cols ...string) bool {
	for _, col := range cols {
		if slices.Contains(c.Changed, col) {
			return true
		}
	}
	return false
}

// Went reports whether an update changed the boolean col from !to to to.
func (c *Change) Went(col string, to bool) bool {
	return c.Has(col) && c.Old.Bool(col) != to && c.New.Bool(col) == to
}

// Names resolves the IDs a row holds to the entities they name, for event
// scopes and messages.
type Names interface {
	// User is the user or organization with the ID.
	User(id int64) EntityRef
	// Repo is the repository with the ID, named owner/name.
	Repo(id int64) EntityRef
}

// Table is how the feed handles one published table.
type Table struct {
	Name string
	// Key is the primary key column; "id" when empty.
	Key string
	// Columns classifies every column of the table.
	Columns map[string]Class
	// Transform rewrites a Keep column's value before it is kept, such as
	// a webhook's URL to its host.
	Transform map[string]func(string) string
	// Events maps a change to events. The feed adds the time, actor,
	// origin and the metadata every event carries.
	Events func(c *Change, n Names) []Event
}

// keyColumn is the table's primary key column.
func (t *Table) keyColumn() string {
	if t.Key != "" {
		return t.Key
	}
	return "id"
}

// Kept are the columns the feed reads: every one but Ignore, sorted.
func (t *Table) Kept() []string {
	var out []string
	for col, class := range t.Columns {
		if class != Ignore {
			out = append(out, col)
		}
	}
	slices.Sort(out)
	return out
}

// Schema is a forge's audited tables.
type Schema struct {
	// Forge names the forge in each event's metadata, e.g. "forgejo".
	Forge  string
	Tables []*Table
	// Routes are the forge's requests that change audited rows, for the
	// access log's correlation.
	Routes []Route
	// SignIn tells sign-ins in the access log; nil makes no sign-in events.
	SignIn func(r *Request) SignInOutcome
}

// Table returns the named table, or nil.
func (s *Schema) Table(name string) *Table {
	for _, t := range s.Tables {
		if t.Name == name {
			return t
		}
	}
	return nil
}

// TableNames are the published tables, sorted.
func (s *Schema) TableNames() []string {
	out := make([]string, 0, len(s.Tables))
	for _, t := range s.Tables {
		out = append(out, t.Name)
	}
	slices.Sort(out)
	return out
}

// HashValue is how a Hash column's value is kept: enough of a SHA-256 to
// see that it changed.
func HashValue(v string) string {
	sum := sha256.Sum256([]byte(v))
	return "sha256:" + hex.EncodeToString(sum[:8])
}

// rawColumn is a decoded column value: nil for NULL; unchanged is a
// TOASTed value the update didn't touch, which the stream doesn't send.
type rawColumn struct {
	value     *string
	unchanged bool
}

// decode turns a table's raw old and new tuples into a Change, dropping
// every column the table doesn't classify and every value it may not keep.
// It returns false for an update that changed only Ignore columns.
func (t *Table) decode(op Op, old, cur map[string]rawColumn) (*Change, bool) {
	c := &Change{Table: t.Name, Op: op}
	if op == OpUpdate {
		for col, class := range t.Columns {
			if class == Ignore {
				continue
			}
			n, okN := cur[col]
			o, okO := old[col]
			if !okN || n.unchanged {
				continue
			}
			if !okO || !sameValue(o.value, n.value) {
				c.Changed = append(c.Changed, col)
			}
		}
		if len(c.Changed) == 0 {
			return nil, false
		}
		slices.Sort(c.Changed)
	}
	if op != OpInsert {
		c.Old = t.keep(old, nil)
	}
	if op != OpDelete {
		c.New = t.keep(cur, old)
	}
	c.Key = c.Row().Str(t.keyColumn())
	return c, true
}

func sameValue(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// keep is the Row of a tuple. An unchanged TOASTed value is taken from
// fallback, the old tuple, which REPLICA IDENTITY FULL sends whole.
func (t *Table) keep(raw, fallback map[string]rawColumn) Row {
	row := Row{}
	for col, class := range t.Columns {
		v, ok := raw[col]
		if !ok {
			continue
		}
		if v.unchanged {
			if f, ok := fallback[col]; ok && !f.unchanged {
				v = f
			} else {
				continue
			}
		}
		switch class {
		case Keep:
			if v.value != nil {
				s := *v.value
				if tr := t.Transform[col]; tr != nil {
					s = tr(s)
				}
				v.value = &s
			}
			row[col] = v.value
		case Hash:
			if v.value != nil {
				h := HashValue(*v.value)
				v.value = &h
			}
			row[col] = v.value
		}
	}
	return row
}
