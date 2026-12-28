//go:build integration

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

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/jackc/pgx/v5"

	"hyperspike.io/forge-operator/anvil/internal/audit"
	anvil "hyperspike.io/forge-operator/anvil/internal/backend"
	"hyperspike.io/forge-operator/anvil/internal/forgetest"
)

// collect is a Sink that keeps the events, through JSON as stdout gets
// them.
type collect struct {
	mu     sync.Mutex
	lines  []string
	events []audit.Event
}

func (c *collect) Write(evs []audit.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ev := range evs {
		b, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		c.lines = append(c.lines, string(b))
		c.events = append(c.events, ev)
	}
	return nil
}

// wait waits for an event with the action whose message contains text.
func (c *collect) wait(t *testing.T, action, text string) audit.Event {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		for _, ev := range c.events {
			if ev.Action == action && strings.Contains(ev.Message, text) {
				c.mu.Unlock()
				return ev
			}
		}
		c.mu.Unlock()
		time.Sleep(200 * time.Millisecond)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Fatalf("no %s event about %q in:\n%s", action, text, strings.Join(c.lines, "\n"))
	return audit.Event{}
}

// memReporter keeps the status, shared across feed restarts as the
// ConfigMap is.
type memReporter struct {
	mu sync.Mutex
	s  audit.Status
}

func (r *memReporter) Load(context.Context) (audit.Status, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.s, nil
}

func (r *memReporter) Report(_ context.Context, s audit.Status) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.s = s
	return nil
}

func (r *memReporter) state() audit.Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.s
}

// TestAuditChangeFeed runs the change feed against Postgres that the
// Forgejo image migrated, with wal_level=logical as the operator sets it:
// the allowlist matches the migrated schema, anvil's own writes are
// attributed to it, secrets stay out of the trail, changes made while the
// feed is down arrive when it returns, and a lost slot is reported as a
// gap.
//
// The allowlist follows the Forgejo anvil is built with. Against another
// release (FORGEJO_IMAGE, as test-integration-minimum sets it) tables and
// columns may be missing, so the exact schema check is skipped and the feed
// may stream in SchemaDrift, as it does on such a forge.
func TestAuditChangeFeed(t *testing.T) {
	root := t.TempDir()
	image := forgetest.Image("FORGEJO_IMAGE", defaultImage)
	ini, pg := forgetest.MigratedDBContainer(t, image,
		"\n[repository]\nROOT = "+root+"\n", "-c", "wal_level=logical")
	t.Setenv("GITEA_APP_INI", ini)
	t.Setenv(audit.EnvAudit, "changefeed")
	ctx := t.Context()
	host, err := pg.PortEndpoint(ctx, "5432/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := pgx.Connect(ctx, "postgres://forge:forge@"+host+"/forge?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close(context.Background()) }()
	// The Postgres operator creates the replication role, as a superuser:
	// the forge's role can't.
	super, err := pgx.Connect(ctx, "postgres://"+forgetest.Superuser+":"+forgetest.Superuser+"@"+host+"/forge?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = super.Close(context.Background()) }()
	if _, err := super.Exec(ctx, `CREATE ROLE forge_audit LOGIN REPLICATION PASSWORD 'audit'`); err != nil {
		t.Fatal(err)
	}
	// As CloudNativePG does for the database it bootstraps: only roles
	// granted CONNECT may connect, so the feed must grant it to the audit
	// role.
	if _, err := super.Exec(ctx, `REVOKE CONNECT ON DATABASE forge FROM PUBLIC`); err != nil {
		t.Fatal(err)
	}

	t.Run("schema", func(t *testing.T) {
		if image != defaultImage {
			t.Skipf("the allowlist follows %s, not %s", defaultImage, image)
		}
		checkMigratedSchema(t, owner)
	})

	creds := t.TempDir()
	for k, v := range map[string]string{"username": "forge_audit", "password": "audit"} {
		if err := os.WriteFile(filepath.Join(creds, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := audit.Config{
		Host: host, Database: "forge", SSLMode: "disable", OwnerUser: "forge", OwnerPassword: "forge",
		CredentialsDir: creds, Slot: audit.SlotName, Publication: audit.PublicationName,
	}
	sink := &collect{}
	reporter := &memReporter{}
	schema := auditSchema()
	correlator := &audit.Correlator{Forge: schema.Forge, Window: time.Second, Routes: schema.Routes, SignIn: schema.SignIn}
	start := func() context.CancelFunc {
		fctx, cancel := context.WithCancel(ctx)
		f := &audit.Feed{Schema: schema, Config: cfg, Sink: sink, Reporter: reporter, Correlator: correlator,
			Log: testr.New(t)}
		done := make(chan struct{})
		go func() { _ = f.Start(fctx); close(done) }()
		deadline := time.Now().Add(60 * time.Second)
		streaming := func() bool {
			st := reporter.state().State
			return st == audit.StateDerived || (image != defaultImage && st == audit.StateSchemaDrift)
		}
		for !streaming() {
			if time.Now().After(deadline) {
				cancel()
				t.Fatalf("feed not streaming: %+v", reporter.state())
			}
			time.Sleep(100 * time.Millisecond)
		}
		return func() { cancel(); <-done }
	}
	stop := start()

	b := backend{}
	resetDBOnCleanup(t)
	if err := b.InitDB(ctx); err != nil {
		t.Fatal(err)
	}

	// EnsureAdmin runs in an init container, before the feed: unattributed.
	if err := b.EnsureAdmin(ctx, anvil.Admin{Username: adminName, Password: adminPassword}); err != nil {
		t.Fatal(err)
	}
	created := sink.wait(t, "user:create", adminName)
	if created.Metadata[audit.MetaAttribution] != audit.AttributionNone || created.Scope.Name != adminName {
		t.Errorf("admin created: %+v", created)
	}
	// ResetAdmin is anvil's: attributed to it.
	if err := b.ResetAdmin(ctx, anvil.Admin{Username: adminName, Password: "another-Passw0rd"}); err != nil {
		t.Fatal(err)
	}
	reset := sink.wait(t, "user:password", adminName)
	if reset.Metadata[audit.MetaAttribution] != audit.AttributionSystem || reset.Metadata[audit.MetaAnvilOp] != "ResetAdmin" {
		t.Errorf("reset: %+v", reset)
	}
	if _, _, err := b.EnsureOAuth2Source(ctx, anvil.OAuth2Source{Name: "keycloak", Provider: "github",
		ClientID: "forge", ClientSecret: "client-s3cret"}); err != nil {
		t.Fatal(err)
	}
	src := sink.wait(t, "system:authenticationsource:add", "keycloak")
	if src.Metadata[audit.MetaAttribution] != audit.AttributionSystem {
		t.Errorf("login source: %+v", src)
	}

	// Someone else's writes: a token made through the API, whose request
	// the access log reports as it finishes, and a promotion that no
	// request explains.
	admin := account(ctx, t, "lower_name = ?", adminName)
	started := time.Now()
	tok := addToken(t, owner, admin.ID, "agent", "write:repository")
	correlator.Add(audit.Request{Start: started, Arrived: time.Now(), IP: "203.0.113.9", User: adminName,
		Method: "POST", Path: "/api/v1/users/" + adminName + "/tokens", Status: 201, RequestID: "req-1"})
	added := sink.wait(t, "user:accesstoken:add", "agent")
	if added.Metadata["token_last_eight"] != tok.TokenLastEight || added.Metadata[audit.MetaAttribution] != audit.AttributionExact ||
		added.Actor.Name != adminName || added.Actor.ID != admin.ID || added.IPAddress != "203.0.113.9" ||
		added.Origin != audit.OriginAPI || added.Metadata[audit.MetaRequestID] != "req-1" {
		t.Errorf("token: %+v", added)
	}
	if _, err := owner.Exec(ctx, `UPDATE "user" SET is_restricted = true WHERE id = $1`, admin.ID); err != nil {
		t.Fatal(err)
	}
	if ev := sink.wait(t, "user:status:restricted", adminName); ev.Metadata[audit.MetaAttribution] != audit.AttributionNone {
		t.Errorf("unexplained change: %+v", ev)
	}

	// Down: changes wait in the slot.
	stop()
	if _, err := owner.Exec(ctx, `UPDATE "user" SET is_restricted = false WHERE id = $1`, admin.ID); err != nil {
		t.Fatal(err)
	}
	tok2 := addToken(t, owner, admin.ID, "while-down", "read:issue")
	stop = start()
	sink.wait(t, "user:accesstoken:add", "while-down")
	sink.wait(t, "user:status:restricted", "Unrestricted")
	sink.mu.Lock()
	for _, ev := range sink.events {
		if ev.Action == audit.ActionGap {
			t.Errorf("gap after a clean restart: %+v", ev)
		}
	}
	sink.mu.Unlock()

	// Lost: the slot is dropped while the feed is down.
	stop()
	if _, err := super.Exec(ctx, `SELECT pg_drop_replication_slot($1)`, audit.SlotName); err != nil {
		t.Fatal(err)
	}
	if reporter.state().LastConfirmed == nil {
		s := reporter.state()
		now := time.Now()
		s.LastConfirmed = &now
		_ = reporter.Report(ctx, s)
	}
	stop = start()
	defer stop()
	sink.wait(t, audit.ActionGap, "lost changes")

	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, line := range sink.lines {
		for _, secret := range []string{tok.Token, tok2.Token, "client-s3cret", "another-Passw0rd", tok.TokenHash} {
			if secret != "" && strings.Contains(line, secret) {
				t.Errorf("a secret reached the trail: %s", line)
			}
		}
	}
}

// testToken is an access token addToken wrote.
type testToken struct{ Token, TokenHash, TokenLastEight string }

// addToken writes an access token as Forgejo does, in SQL rather than
// through Forgejo's models: those follow the Forgejo anvil is built with,
// and write columns an older release (FORGEJO_IMAGE) doesn't have.
func addToken(t *testing.T, conn *pgx.Conn, uid int64, name, scope string) testToken {
	t.Helper()
	random := func(n int) string {
		b := make([]byte, n)
		_, _ = rand.Read(b)
		return hex.EncodeToString(b)
	}
	tok := testToken{Token: random(20), TokenHash: random(50)}
	tok.TokenLastEight = tok.Token[len(tok.Token)-8:]
	now := time.Now().Unix()
	if _, err := conn.Exec(t.Context(), `INSERT INTO access_token
		(uid, name, token_hash, token_salt, token_last_eight, scope, created_unix, updated_unix)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`,
		uid, name, tok.TokenHash, random(5), tok.TokenLastEight, scope, now); err != nil {
		t.Fatal(err)
	}
	return tok
}

// checkMigratedSchema checks the allowlist against the schema the Forgejo
// image migrated: every audited table and classified column exists, and no
// column of an audited table is unclassified.
func checkMigratedSchema(t *testing.T, conn *pgx.Conn) {
	s := auditSchema()
	rows, err := conn.Query(t.Context(), `SELECT table_name, column_name FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = ANY($1)`, s.TableNames())
	if err != nil {
		t.Fatal(err)
	}
	have := map[string][]string{}
	for rows.Next() {
		var table, col string
		if err := rows.Scan(&table, &col); err != nil {
			t.Fatal(err)
		}
		have[table] = append(have[table], col)
	}
	rows.Close()
	for _, table := range s.Tables {
		cols, ok := have[table.Name]
		if !ok {
			t.Errorf("table %s doesn't exist", table.Name)
			continue
		}
		for _, c := range cols {
			if _, ok := table.Columns[c]; !ok {
				t.Errorf("%s.%s has no audit class", table.Name, c)
			}
		}
		for c := range table.Columns {
			if !slices.Contains(cols, c) {
				t.Errorf("%s.%s is classified but missing", table.Name, c)
			}
		}
	}
}
