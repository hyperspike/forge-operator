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
	"reflect"
	"slices"
	"testing"

	"code.forgejo.org/xorm/xorm/caches"
	"code.forgejo.org/xorm/xorm/dialects"
	"code.forgejo.org/xorm/xorm/names"
	"code.forgejo.org/xorm/xorm/schemas"
	"code.forgejo.org/xorm/xorm/tags"

	"forgejo.org/models/asymkey"
	auth "forgejo.org/models/auth"
	git "forgejo.org/models/git"
	"forgejo.org/models/organization"
	repo "forgejo.org/models/repo"
	"forgejo.org/models/secret"
	user "forgejo.org/models/user"
	"forgejo.org/models/webhook"

	"hyperspike.io/forge-operator/anvil/internal/audit"
)

// auditModels are the Forgejo models behind the audited tables.
var auditModels = []any{
	&auth.AccessToken{}, &auth.AccessTokenResourceRepo{}, &auth.TwoFactor{}, &auth.WebAuthnCredential{},
	&user.User{}, &user.EmailAddress{}, &organization.OrgUser{}, &organization.TeamUser{}, &organization.Team{},
	&organization.TeamUnit{}, &repo.Collaboration{}, &git.ProtectedBranch{}, &git.ProtectedTag{},
	&asymkey.DeployKey{}, &asymkey.PublicKey{}, &asymkey.GPGKey{}, &auth.OAuth2Application{}, &auth.Source{},
	&secret.Secret{}, &webhook.Webhook{}, &repo.Repository{}, &auth.AuthorizedIntegration{},
}

// TestAuditSchemaColumns checks the schema against the Forgejo models anvil
// is built with, as xorm names their columns: every table is audited, every
// column is classified, and no classified column is gone. It fails on a
// FORGEJO_VERSION bump that adds a column, until someone decides whether
// the audit trail may keep it. make check-forgejo runs it.
func TestAuditSchemaColumns(t *testing.T) {
	s := auditSchema()
	parser := tags.NewParser("xorm", dialects.QueryDialect(schemas.POSTGRES),
		names.GonicMapper{}, names.GonicMapper{}, caches.NewManager())
	var seen []string
	for _, m := range auditModels {
		ti, err := parser.Parse(reflect.ValueOf(m))
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, ti.Name)
		table := s.Table(ti.Name)
		if table == nil {
			t.Errorf("table %s isn't in the audit schema", ti.Name)
			continue
		}
		var cols []string
		for _, c := range ti.Columns() {
			cols = append(cols, c.Name)
			if _, ok := table.Columns[c.Name]; !ok {
				t.Errorf("%s.%s has no audit class: decide whether the trail may keep it", ti.Name, c.Name)
			}
		}
		for c := range table.Columns {
			if !slices.Contains(cols, c) {
				t.Errorf("%s.%s is classified but Forgejo has no such column", ti.Name, c)
			}
		}
		if _, ok := table.Columns["id"]; !ok || table.Columns["id"] != audit.Keep {
			t.Errorf("%s: id must be kept, for deduplication", ti.Name)
		}
	}
	slices.Sort(seen)
	if names := s.TableNames(); !slices.Equal(names, seen) {
		t.Errorf("audit schema tables %v, models %v", names, seen)
	}
}

// TestAuditSchemaSecrets checks that no column holding a secret is kept.
func TestAuditSchemaSecrets(t *testing.T) {
	never := map[string][]string{
		"access_token":           {"token_hash", "token_salt"},
		"two_factor":             {"secret", "scratch_salt", "scratch_hash", "last_used_passcode"},
		"webauthn_credential":    {"public_key", "credential_id"},
		tUser:                    {"passwd", "passwd_hash_algo", "salt", "rands"},
		"oauth2_application":     {"client_secret"},
		"login_source":           {"cfg"},
		tSecret:                  {"data"},
		tWebhook:                 {tSecret, "meta", "header_authorization_encrypted"},
		"authorized_integration": {"claim_rules"},
		"repository":             {"original_url"},
	}
	s := auditSchema()
	for table, cols := range never {
		for _, c := range cols {
			if s.Table(table).Columns[c] == audit.Keep {
				t.Errorf("%s.%s is kept", table, c)
			}
		}
	}
}

const (
	tUser, tSecret, tWebhook = "user", "secret", "webhook"
	org, orgRepo             = "acme", "acme/api"
	cName, cActive, cPrivate = "name", "is_active", "is_private"
	cAdmin                   = "is_admin"
)

func str(s string) *string { return &s }

type fakeNames struct{}

func (fakeNames) User(id int64) audit.EntityRef {
	if id == 9 {
		return audit.EntityRef{Type: audit.TypeOrganization, ID: id, Name: org}
	}
	return audit.EntityRef{Type: audit.TypeUser, ID: id, Name: "triage-bot"}
}

func (fakeNames) Repo(id int64) audit.EntityRef {
	return audit.EntityRef{Type: audit.TypeRepository, ID: id, Name: orgRepo}
}

func TestAuditEvents(t *testing.T) {
	s := auditSchema()
	for _, tc := range []struct {
		name  string
		c     audit.Change
		want  []string
		scope string
	}{
		{"token added", audit.Change{Table: "access_token", Op: audit.OpInsert,
			New: audit.Row{"id": str("1"), "uid": str("7"), cName: str("agent")}},
			[]string{"user:accesstoken:add"}, "triage-bot"},
		{"admin and active", audit.Change{Table: tUser, Op: audit.OpUpdate,
			Old:     audit.Row{"id": str("7"), cName: str("bob"), cAdmin: str("f"), cActive: str("f")},
			New:     audit.Row{"id": str("7"), cName: str("bob"), cAdmin: str("t"), cActive: str("t")},
			Changed: []string{cActive, cAdmin}},
			[]string{"user:status:admin", "user:status:active"}, "bob"},
		{"password", audit.Change{Table: tUser, Op: audit.OpUpdate,
			Old: audit.Row{"id": str("7"), cName: str("bob")}, New: audit.Row{"id": str("7"), cName: str("bob")},
			Changed: []string{"passwd", "salt"}},
			[]string{"user:password"}, "bob"},
		{"org created", audit.Change{Table: tUser, Op: audit.OpInsert,
			New: audit.Row{"id": str("9"), cName: str("acme"), "type": str("1")}},
			[]string{"organization:create"}, org},
		{"org secret", audit.Change{Table: tSecret, Op: audit.OpInsert,
			New: audit.Row{"id": str("3"), "owner_id": str("9"), "repo_id": str("0"), cName: str("TOKEN")}},
			[]string{"organization:secret:add"}, org},
		{"repo webhook", audit.Change{Table: tWebhook, Op: audit.OpDelete,
			Old: audit.Row{"id": str("3"), "repo_id": str("4"), "url": str("hooks.example.com")}},
			[]string{"repository:webhook:remove"}, orgRepo},
		{"system webhook", audit.Change{Table: tWebhook, Op: audit.OpInsert,
			New: audit.Row{"id": str("3"), "is_system_webhook": str("t")}},
			[]string{"system:webhook:add"}, ""},
		{"deploy public key skipped", audit.Change{Table: "public_key", Op: audit.OpInsert,
			New: audit.Row{"id": str("3"), "type": str("2")}}, nil, ""},
		{"made private", audit.Change{Table: "repository", Op: audit.OpUpdate,
			Old:     audit.Row{"id": str("4"), "owner_name": str("acme"), cName: str("api"), cPrivate: str("f")},
			New:     audit.Row{"id": str("4"), "owner_name": str("acme"), cName: str("api"), cPrivate: str("t")},
			Changed: []string{cPrivate}},
			[]string{"repository:visibility:update"}, orgRepo},
		{"team member", audit.Change{Table: "team_user", Op: audit.OpInsert,
			New: audit.Row{"id": str("1"), "org_id": str("9"), "team_id": str("2"), "uid": str("7")}},
			[]string{"organization:team:member:add"}, org},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evs := s.Table(tc.c.Table).Events(&tc.c, fakeNames{})
			var got []string
			for _, ev := range evs {
				got = append(got, ev.Action)
				if ev.Scope.Name != tc.scope {
					t.Errorf("%s: scope %q, want %q", ev.Action, ev.Scope.Name, tc.scope)
				}
				if ev.Message == "" {
					t.Errorf("%s: no message", ev.Action)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("actions %v, want %v", got, tc.want)
			}
		})
	}
}

func TestURLHost(t *testing.T) {
	if got := urlHost("https://hooks.example.com/p?token=x"); got != "hooks.example.com" {
		t.Errorf("urlHost = %q", got)
	}
	if got := urlHost("not a url"); got != "" {
		t.Errorf("urlHost(bad) = %q", got)
	}
}
