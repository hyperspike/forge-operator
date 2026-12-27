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
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pglogrepl"
)

const (
	tokenTable = "access_token"
	cfgCol     = "cfg"
	botName    = "bot"
	nameCol    = "name"
	hashCol    = "token_hash"
	uidCol     = "uid"
	updCol     = "updated_unix"
	forgejo    = "forgejo"
	cfgValue   = "cfg"
)

// tokens is a cut-down access_token table.
var tokens = &Table{
	Name: tokenTable,
	Columns: map[string]Class{
		"id": Keep, uidCol: Keep, nameCol: Keep, hashCol: Secret, cfgCol: Hash, updCol: Ignore,
	},
	Transform: map[string]func(string) string{"name": strings.ToUpper},
	Events: func(c *Change, n Names) []Event {
		return []Event{NewEvent("user:accesstoken:"+string(c.Op), n.User(c.Row().Int(uidCol)), "token "+c.Row().Str(nameCol))}
	},
}

func testSchema() *Schema { return &Schema{Forge: forgejo, Tables: []*Table{tokens}} }

func text(s string) *pglogrepl.TupleDataColumn {
	return &pglogrepl.TupleDataColumn{DataType: pglogrepl.TupleDataTypeText, Data: []byte(s)}
}

var (
	toast   = &pglogrepl.TupleDataColumn{DataType: pglogrepl.TupleDataTypeToast}
	null    = &pglogrepl.TupleDataColumn{DataType: pglogrepl.TupleDataTypeNull}
	relCols = []string{"id", uidCol, nameCol, hashCol, cfgCol, updCol, "added_later"}
)

func tuple(cols ...*pglogrepl.TupleDataColumn) *pglogrepl.TupleData {
	return &pglogrepl.TupleData{ColumnNum: uint16(len(cols)), Columns: cols}
}

func relation(id uint32, name string) *pglogrepl.RelationMessageV2 {
	r := &pglogrepl.RelationMessageV2{}
	r.RelationID, r.Namespace, r.RelationName = id, "public", name
	for _, c := range relCols {
		r.Columns = append(r.Columns, &pglogrepl.RelationMessageColumn{Name: c})
	}
	return r
}

func insert(rel uint32, t *pglogrepl.TupleData) *pglogrepl.InsertMessageV2 {
	m := &pglogrepl.InsertMessageV2{}
	m.RelationID, m.Tuple = rel, t
	return m
}

func update(rel uint32, old, cur *pglogrepl.TupleData) *pglogrepl.UpdateMessageV2 {
	m := &pglogrepl.UpdateMessageV2{}
	m.RelationID, m.OldTuple, m.NewTuple = rel, old, cur
	return m
}

func message(content string) *pglogrepl.LogicalDecodingMessageV2 {
	m := &pglogrepl.LogicalDecodingMessageV2{}
	m.Transactional, m.Prefix, m.Content = true, MessagePrefix, []byte(content)
	return m
}

func run(t *testing.T, d *decoder, msgs ...pglogrepl.Message) *commit {
	t.Helper()
	var tx *commit
	for _, m := range msgs {
		got, err := d.handle(m)
		if err != nil {
			t.Fatal(err)
		}
		if got != nil {
			tx = got
		}
	}
	return tx
}

var commitTime = time.Date(2026, 12, 4, 15, 2, 11, 0, time.UTC)

func begin() *pglogrepl.BeginMessage { return &pglogrepl.BeginMessage{CommitTime: commitTime} }
func end(lsn uint64) *pglogrepl.CommitMessage {
	return &pglogrepl.CommitMessage{CommitLSN: pglogrepl.LSN(lsn), TransactionEndLSN: pglogrepl.LSN(lsn + 8), CommitTime: commitTime}
}

func TestDecode(t *testing.T) {
	d := newDecoder(testSchema())
	tx := run(t, d, relation(1, tokenTable), relation(2, "issue"), begin(),
		insert(1, tuple(text("5"), text("7"), text("agent"), text("hash!"), text("cfg!"), text("123"), text("new"))),
		insert(2, tuple(text("1"))),
		message("ResetAdmin"),
		end(100))
	if tx == nil || len(tx.Changes) != 1 {
		t.Fatalf("commit %+v", tx)
	}
	c := tx.Changes[0]
	if c.Op != OpInsert || c.Key != "5" || c.LSN != 100 || tx.End != 108 {
		t.Errorf("change %+v", c)
	}
	if c.New.Str(nameCol) != "AGENT" {
		t.Errorf("transform: name %q", c.New.Str(nameCol))
	}
	for _, col := range []string{hashCol, updCol, "added_later"} {
		if _, ok := c.New[col]; ok {
			t.Errorf("%s kept", col)
		}
	}
	if got := c.New.Str(cfgCol); got != HashValue("cfg!") || strings.Contains(got, "cfg!") {
		t.Errorf("cfg %q", got)
	}
	if !slices.Equal(c.Messages, []string{"ResetAdmin"}) {
		t.Errorf("messages %v", c.Messages)
	}
}

func TestDecodeUpdate(t *testing.T) {
	d := newDecoder(testSchema())
	old := tuple(text("5"), text("7"), text("agent"), text("h1"), text(cfgValue), text("1"), text("x"))
	// Only updated_unix changed: no event.
	tx := run(t, d, relation(1, tokenTable), begin(),
		update(1, old, tuple(text("5"), text("7"), text("agent"), text("h1"), toast, text("2"), text("y"))),
		end(200))
	if len(tx.Changes) != 0 {
		t.Errorf("bookkeeping update kept: %+v", tx.Changes[0])
	}
	// A secret and a TOASTed column the update didn't touch.
	tx = run(t, d, begin(),
		update(1, old, tuple(text("5"), text("7"), text("agent"), text("h2"), toast, text("2"), text("x"))),
		end(300))
	if len(tx.Changes) != 1 {
		t.Fatalf("changes %+v", tx.Changes)
	}
	c := tx.Changes[0]
	if !slices.Equal(c.Changed, []string{hashCol}) {
		t.Errorf("changed %v", c.Changed)
	}
	if c.New.Str(cfgCol) != HashValue(cfgValue) {
		t.Errorf("TOASTed cfg not taken from the old row: %q", c.New.Str(cfgCol))
	}
	// NULL to a value.
	tx = run(t, d, begin(),
		update(1, tuple(text("5"), null, text("agent"), text("h"), null, null, null),
			tuple(text("5"), text("8"), text("agent"), text("h"), null, null, null)),
		end(400))
	if len(tx.Changes) != 1 || !tx.Changes[0].Has(uidCol) || tx.Changes[0].Old[uidCol] != nil {
		t.Errorf("NULL update %+v", tx.Changes)
	}
}

func TestDecodeErrors(t *testing.T) {
	d := newDecoder(testSchema())
	if _, err := d.handle(insert(1, tuple())); err == nil {
		t.Error("insert outside a transaction")
	}
	if _, err := d.handle(begin()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.handle(insert(9, tuple())); err == nil {
		t.Error("insert before its relation")
	}
	if _, err := newDecoder(testSchema()).handle(end(1)); err == nil {
		t.Error("commit without begin")
	}
}

type names struct{}

func (names) User(id int64) EntityRef { return EntityRef{Type: TypeUser, ID: id, Name: botName} }
func (names) Repo(id int64) EntityRef { return EntityRef{Type: TypeRepository, ID: id} }

func TestEvents(t *testing.T) {
	s := testSchema()
	row := Row{"id": strp("5"), uidCol: strp("7"), nameCol: strp("agent")}
	tx := &commit{LSN: 0x3A1F2B8, Time: commitTime, Changes: []*Change{
		{Table: tokenTable, Op: OpInsert, New: row},
		{Table: tokenTable, Op: OpDelete, Old: row, Messages: []string{"EnsureOAuth2Source"}},
	}}
	evs := s.events(tx, names{}, feedAttributor{})
	if len(evs) != 2 {
		t.Fatalf("events %+v", evs)
	}
	ev := evs[0]
	if ev.Action != "user:accesstoken:insert" || ev.Scope.Name != botName || !ev.Time.Equal(commitTime) {
		t.Errorf("event %+v", ev)
	}
	if ev.Metadata[MetaAttribution] != AttributionNone || ev.Metadata[MetaLSN] != "0/3A1F2B8" ||
		ev.Metadata[MetaForge] != forgejo || ev.Metadata[MetaSource] != SourceChangefeed || ev.Actor.Type != TypeSystem {
		t.Errorf("metadata %+v actor %+v", ev.Metadata, ev.Actor)
	}
	if evs[1].Metadata[MetaAttribution] != AttributionSystem || evs[1].Actor.Name != "anvil" || evs[1].Origin != OriginSystem ||
		evs[1].Metadata[MetaAnvilOp] != "EnsureOAuth2Source" {
		t.Errorf("anvil's write %+v", evs[1])
	}
}

func strp(s string) *string { return &s }

func TestJSONSinkFormat(t *testing.T) {
	var buf bytes.Buffer
	n := 0
	sink := NewJSONSink(&buf, func(Event) { n++ })
	ev := NewEvent("user:accesstoken:add", EntityRef{Type: TypeUser, ID: 7, Name: botName}, "Added")
	ev.Time = commitTime
	ev.Actor = systemActor("")
	if err := sink.Write([]Event{ev, gapEvent(forgejo, "its replication slot was missing", commitTime, commitTime.Add(time.Hour))}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 || n != 2 {
		t.Fatalf("lines %q, counted %d", lines, n)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"action", "actor", "scope", "message", "time", "ip_address", "origin"} {
		if _, ok := got[k]; !ok {
			t.Errorf("no %s in %s", k, lines[0])
		}
	}
	if !strings.Contains(lines[1], `"action":"system:audit:gap"`) || !strings.Contains(lines[1], "2026-12-04T15:02:11Z") {
		t.Errorf("gap %s", lines[1])
	}
}

func TestDrift(t *testing.T) {
	s := &Schema{Tables: []*Table{tokens, {Name: "two_factor", Columns: map[string]Class{"id": Keep}}}}
	present, missing := s.drift(map[string][]string{tokenTable: {"id", uidCol, hashCol, cfgValue, updCol}})
	if !slices.Equal(present, []string{tokenTable}) || !slices.Equal(missing, []string{"access_token." + nameCol, "two_factor"}) {
		t.Errorf("present %v missing %v", present, missing)
	}
}

func TestConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GITEA__DATABASE__HOST", "forge-forge.ns.svc:5432")
	t.Setenv("GITEA__DATABASE__NAME", "forge")
	t.Setenv("GITEA__DATABASE__USER", "forge")
	t.Setenv("GITEA__DATABASE__PASSWD", "p@ss/word")
	t.Setenv(EnvCredentials, dir)
	t.Setenv(EnvFailover, "true")
	t.Setenv(EnvWALKeep, "2147483648")
	c, err := ConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if !c.Failover || c.WALKeepBytes != 2<<30 || c.SSLMode != "require" {
		t.Errorf("config %+v", c)
	}
	if _, _, err := c.credentials(); err != errNoCredentials {
		t.Errorf("credentials before the Secret: %v", err)
	}
	for k, v := range map[string]string{"username": "forge_audit\n", "password": "s3cret"} {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	u, p, err := c.credentials()
	if err != nil || u != "forge_audit" || p != "s3cret" {
		t.Errorf("credentials %q %q %v", u, p, err)
	}
	dsn := c.dsn("forge", "p@ss/word", true)
	for _, want := range []string{"replication=database", "sslmode=require", "p%40ss%2Fword@forge-forge.ns.svc:5432/forge"} {
		if !strings.Contains(dsn, want) {
			t.Errorf("dsn %s lacks %s", dsn, want)
		}
	}
	t.Setenv("GITEA__DATABASE__HOST", "")
	if _, err := ConfigFromEnv(); err == nil {
		t.Error("no host accepted")
	}
}
