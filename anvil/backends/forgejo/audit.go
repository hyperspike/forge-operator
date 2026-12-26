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
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"

	"forgejo.org/models/db"
	"forgejo.org/modules/log"

	"hyperspike.io/forge-operator/anvil/internal/audit"
)

// The Forgejo audit schema: the tables the change feed publishes, a class
// for every column of each (TestAuditSchemaColumns checks the list against
// the models anvil compiles, so a column a Forgejo release adds fails the
// test until it is classified), and how a change becomes Gitea 28's
// events. Forgejo-only objects use a forgejo: action prefix.

// Action prefixes of objects owned by a user, an organization or a
// repository.
const (
	prefixUser = "user"
	prefixOrg  = "organization"
	prefixRepo = "repository"
)

// Values of Forgejo enums the mapping reads.
const (
	userTypeOrganization = 1
	keyTypeDeploy        = 2
	keyTypePrincipal     = 3
)

// classes builds a column map from space-separated column names per
// class.
func classes(keep, hash, secret, ignore string) map[string]audit.Class {
	m := map[string]audit.Class{}
	lists := map[audit.Class]string{audit.Keep: keep, audit.Hash: hash, audit.Secret: secret, audit.Ignore: ignore}
	for class, cols := range lists {
		for _, c := range strings.Fields(cols) {
			m[c] = class
		}
	}
	return m
}

// pick is the action for the change's operation.
func pick(c *audit.Change, add, update, remove string) string {
	switch c.Op {
	case audit.OpInsert:
		return add
	case audit.OpDelete:
		return remove
	}
	return update
}

func verb(c *audit.Change) string {
	return pick(c, "Added", "Changed", "Removed")
}

// one is a single event, or none for an empty action.
func one(action string, scope audit.EntityRef, format string, args ...any) []audit.Event {
	if action == "" {
		return nil
	}
	return []audit.Event{audit.NewEvent(action, scope, fmt.Sprintf(format, args...))}
}

// ownerScope is the scope of an object owned by a user or an
// organization, and the prefix of its actions.
func ownerScope(n audit.Names, owner int64) (audit.EntityRef, string) {
	ref := n.User(owner)
	if ref.Type == audit.TypeOrganization {
		return ref, prefixOrg
	}
	return ref, prefixUser
}

// urlHost keeps only a webhook URL's host: its path and query can carry
// tokens.
func urlHost(v string) string {
	u, err := url.Parse(v)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host
}

// AuditSchema is the schema the change feed audits Forgejo with.
func (backend) AuditSchema() *audit.Schema { return auditSchema() }

const timestamps = "created_unix updated_unix"

func auditSchema() *audit.Schema {
	return &audit.Schema{Forge: "forgejo", Routes: auditRoutes, SignIn: auditSignIn, Tables: []*audit.Table{
		{
			Name: "access_token",
			Columns: classes(
				"id uid name scope resource_all_repos token_last_eight created_unix",
				"",
				"token_hash token_salt",
				// updated_unix changes every time the token is used.
				"updated_unix",
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				ev := one(pick(c, "user:accesstoken:add", "forgejo:user:accesstoken:update", "user:accesstoken:remove"),
					n.User(r.Int("uid")), "%s access token %s with scope %s.", verb(c), r.Str("name"), r.Str("scope"))
				for i := range ev {
					ev[i].Metadata["token"] = r.Str("name")
					ev[i].Metadata["token_scope"] = r.Str("scope")
					ev[i].Metadata["token_last_eight"] = r.Str("token_last_eight")
				}
				return ev
			},
		},
		{
			Name: "access_token_resource_repo",
			Columns: classes(
				"id token_id repo_id",
				"",
				"",
				"created_unix",
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				repo := n.Repo(r.Int("repo_id"))
				return one(pick(c, "forgejo:user:accesstoken:repository:add", "forgejo:user:accesstoken:repository:update",
					"forgejo:user:accesstoken:repository:remove"),
					repo, "%s repository %s to access token %d's repositories.", verb(c), repo.Name, r.Int("token_id"))
			},
		},
		{
			Name: "two_factor",
			Columns: classes(
				"id uid created_unix",
				"",
				"secret scratch_salt scratch_hash",
				// last_used_passcode changes on every sign-in with a code.
				"last_used_passcode updated_unix",
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				return one(pick(c, "user:twofactor:enable", "user:twofactor:regenerate", "user:twofactor:disable"),
					n.User(c.Row().Int("uid")), "%s two-factor authentication.", pick(c, "Enabled", "Regenerated", "Disabled"))
			},
		},
		{
			Name: "webauthn_credential",
			Columns: classes(
				"id name user_id",
				"",
				"public_key credential_id attestation_type",
				"lower_name aaguid sign_count clone_warning backup_eligible backup_state legacy "+
					"created_unix updated_unix",
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				return one(pick(c, "user:webauth:add", "forgejo:user:webauth:update", "user:webauth:remove"),
					n.User(r.Int("user_id")), "%s security key %s.", verb(c), r.Str("name"))
			},
		},
		{
			Name: "user",
			Columns: classes(
				"id name type email is_admin is_active is_restricted prohibit_login must_change_password "+
					"visibility login_source login_type login_name allow_git_hook allow_import_local "+
					"allow_create_organization max_repo_creation",
				"",
				"passwd passwd_hash_algo salt rands",
				"lower_name full_name keep_email_private email_notifications_preference location website "+
					"pronouns language description created_unix updated_unix last_login_unix "+
					"last_repo_visibility avatar avatar_email use_custom_avatar num_followers num_following "+
					"num_stars num_repos num_teams num_members repo_admin_change_team_access diff_view_style "+
					"theme keep_activity_private keep_pronouns_private enable_repo_unit_hints",
			),
			Events: userEvents,
		},
		{
			Name: "email_address",
			Columns: classes(
				"id uid email is_activated is_primary",
				"",
				"",
				"lower_email",
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				scope := n.User(r.Int("uid"))
				switch {
				case c.Op != audit.OpUpdate:
					return one(pick(c, "user:email:add", "", "user:email:remove"), scope,
						"%s email address %s.", verb(c), r.Str("email"))
				case c.Went("is_primary", true):
					return one("user:email:primary", scope, "Made %s the primary email address.", r.Str("email"))
				case c.Went("is_activated", true):
					return one("user:email:activate", scope, "Activated email address %s.", r.Str("email"))
				}
				return one("forgejo:user:email:update", scope, "Changed email address %s.", r.Str("email"))
			},
		},
		{
			Name: "org_user",
			Columns: classes(
				"id uid org_id is_public",
				"",
				"",
				"",
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				member := n.User(r.Int("uid"))
				return one(pick(c, "forgejo:organization:member:add", "forgejo:organization:member:visibility",
					"organization:member:remove"), n.User(r.Int("org_id")), "%s member %s.", verb(c), member.Name)
			},
		},
		{
			Name: "team_user",
			Columns: classes(
				"id org_id team_id uid",
				"",
				"",
				"",
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				member := n.User(r.Int("uid"))
				ev := one(pick(c, "organization:team:member:add", "forgejo:organization:team:member:update",
					"organization:team:member:remove"), n.User(r.Int("org_id")),
					"%s %s %s team %d.", verb(c), member.Name, pick(c, "to", "in", "from"), r.Int("team_id"))
				for i := range ev {
					ev[i].Metadata["member"] = member.Name
				}
				return ev
			},
		},
		{
			Name: "team",
			Columns: classes(
				"id org_id lower_name name authorize includes_all_repositories can_create_org_repo",
				"",
				"",
				"description num_repos num_members",
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				org := n.User(r.Int("org_id"))
				if c.Op != audit.OpUpdate {
					return one(pick(c, "organization:team:add", "", "organization:team:remove"), org,
						"%s team %s.", verb(c), r.Str("name"))
				}
				if c.Has("authorize", "includes_all_repositories", "can_create_org_repo") {
					return one("organization:team:permission", org, "Changed the permissions of team %s.", r.Str("name"))
				}
				return one("organization:team:update", org, "Changed team %s.", r.Str("name"))
			},
		},
		{
			Name: "team_unit",
			Columns: classes(
				"id org_id team_id type access_mode",
				"",
				"",
				"",
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				return one("organization:team:permission", n.User(r.Int("org_id")),
					"%s team %d's access to unit %d.", verb(c), r.Int("team_id"), r.Int("type"))
			},
		},
		{
			Name: "collaboration",
			Columns: classes(
				"id repo_id user_id mode",
				"",
				"",
				timestamps,
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				who := n.User(r.Int("user_id"))
				return one(pick(c, "repository:collaborator:add", "repository:collaborator:access",
					"repository:collaborator:remove"),
					n.Repo(r.Int("repo_id")), "%s collaborator %s with access mode %d.", verb(c), who.Name, r.Int("mode"))
			},
		},
		{
			Name: "protected_branch",
			Columns: classes(
				"id repo_id branch_name can_push enable_whitelist whitelist_user_i_ds whitelist_team_i_ds "+
					"enable_merge_whitelist whitelist_deploy_keys merge_whitelist_user_i_ds "+
					"merge_whitelist_team_i_ds enable_status_check status_check_contexts "+
					"enable_approvals_whitelist approvals_whitelist_user_i_ds approvals_whitelist_team_i_ds "+
					"required_approvals block_on_rejected_reviews block_on_official_review_requests "+
					"block_on_outdated_branch dismiss_stale_approvals ignore_stale_approvals "+
					"require_signed_commits protected_file_patterns unprotected_file_patterns apply_to_admins",
				"",
				"",
				timestamps,
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				return one(pick(c, "repository:branch:protection:add", "repository:branch:protection:update",
					"repository:branch:protection:remove"), n.Repo(r.Int("repo_id")),
					"%s branch protection %s.", verb(c), r.Str("branch_name"))
			},
		},
		{
			Name: "protected_tag",
			Columns: classes(
				"id repo_id name_pattern allowlist_user_i_ds allowlist_team_i_ds",
				"",
				"",
				timestamps,
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				return one(pick(c, "repository:tag:protection:add", "repository:tag:protection:update",
					"repository:tag:protection:remove"), n.Repo(r.Int("repo_id")),
					"%s tag protection %s.", verb(c), r.Str("name_pattern"))
			},
		},
		{
			Name: "deploy_key",
			Columns: classes(
				"id key_id repo_id name fingerprint mode",
				"",
				"",
				timestamps,
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				return one(pick(c, "repository:deploykey:add", "forgejo:repository:deploykey:update",
					"repository:deploykey:remove"),
					n.Repo(r.Int("repo_id")), "%s deploy key %s (%s).", verb(c), r.Str("name"), r.Str("fingerprint"))
			},
		},
		{
			Name: "public_key",
			Columns: classes(
				"id owner_id name fingerprint mode type login_source_id verified",
				"",
				"content",
				timestamps,
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				// A deploy key's public_key row is audited through deploy_key.
				if r.Int("type") == keyTypeDeploy {
					return nil
				}
				kind := "ssh"
				if r.Int("type") == keyTypePrincipal {
					kind = "principal"
				}
				action := pick(c, "user:key:"+kind+":add", "", "user:key:"+kind+":remove")
				if c.Op == audit.OpUpdate && c.Has("verified", "content", "fingerprint", "mode") {
					action = "forgejo:user:key:" + kind + ":update"
				}
				return one(action, n.User(r.Int("owner_id")), "%s SSH key %s (%s).", verb(c), r.Str("name"), r.Str("fingerprint"))
			},
		},
		{
			Name: "gpg_key",
			Columns: classes(
				"id owner_id key_id primary_key_id expired_unix verified",
				"",
				"content emails",
				"created_unix added_unix can_sign can_encrypt_comms can_encrypt_storage can_certify",
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				// Subkeys come and go with their primary key.
				if r.Str("primary_key_id") != "" {
					return nil
				}
				return one(pick(c, "user:key:gpg:add", "forgejo:user:key:gpg:update", "user:key:gpg:remove"),
					n.User(r.Int("owner_id")), "%s GPG key %s.", verb(c), r.Str("key_id"))
			},
		},
		{
			Name: "oauth2_application",
			Columns: classes(
				"id uid name client_id confidential_client redirect_uris",
				"",
				"client_secret",
				timestamps,
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				action := pick(c, "forgejo:oauth2application:add", "forgejo:oauth2application:update",
					"forgejo:oauth2application:remove")
				if c.Op == audit.OpUpdate && c.Has("client_secret") {
					action = "forgejo:oauth2application:secret:regenerate"
				}
				return one(action, n.User(r.Int("uid")), "%s OAuth2 application %s (client %s).",
					verb(c), r.Str("name"), r.Str("client_id"))
			},
		},
		{
			Name: "login_source",
			// cfg holds client secrets; only its hash shows it changed.
			Columns: classes(
				"id type name is_active is_sync_enabled",
				"cfg",
				"",
				timestamps,
			),
			Events: func(c *audit.Change, _ audit.Names) []audit.Event {
				r := c.Row()
				return one(pick(c, "system:authenticationsource:add", "system:authenticationsource:update",
					"system:authenticationsource:remove"), audit.SystemScope(), "%s authentication source %s.", verb(c), r.Str("name"))
			},
		},
		{
			Name: "secret",
			Columns: classes(
				"id owner_id repo_id name",
				"",
				"data",
				"created_unix",
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				scope, prefix := ownerScope(n, r.Int("owner_id"))
				if id := r.Int("repo_id"); id > 0 {
					scope, prefix = n.Repo(id), prefixRepo
				}
				return one(pick(c, prefix+":secret:add", prefix+":secret:update", prefix+":secret:remove"),
					scope, "%s Actions secret %s.", verb(c), r.Str("name"))
			},
		},
		{
			Name: "webhook",
			Columns: classes(
				"id repo_id owner_id is_system_webhook url http_method content_type events is_active type",
				"",
				"secret meta header_authorization_encrypted",
				"last_status created_unix updated_unix",
			),
			Transform: map[string]func(string) string{"url": urlHost},
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				scope, prefix := audit.SystemScope(), "system"
				switch {
				case r.Bool("is_system_webhook"):
				case r.Int("repo_id") > 0:
					scope, prefix = n.Repo(r.Int("repo_id")), prefixRepo
				case r.Int("owner_id") > 0:
					scope, prefix = ownerScope(n, r.Int("owner_id"))
				}
				return one(pick(c, prefix+":webhook:add", prefix+":webhook:update", prefix+":webhook:remove"),
					scope, "%s webhook to %s.", verb(c), r.Str("url"))
			},
		},
		{
			Name: "repository",
			Columns: classes(
				"id owner_id owner_name lower_name name is_private is_archived is_mirror is_fork fork_id "+
					"is_template default_branch trust_model",
				"",
				"",
				"description website original_service_type original_url wiki_branch num_watches num_stars "+
					"num_forks num_milestones num_closed_milestones num_projects num_closed_projects is_empty "+
					"status template_id size git_size lfs_size is_fsck_enabled "+
					"close_issues_via_commit_in_any_branch topics object_format_name avatar created_unix "+
					"updated_unix archived_unix",
			),
			Events: repoEvents,
		},
		{
			Name: "authorized_integration",
			// claim_rules decide who may act as the user; only a hash is kept.
			Columns: classes(
				"id user_id scope resource_all_repos name issuer audience",
				"claim_rules",
				"",
				"description ui created_unix updated_unix",
			),
			Events: func(c *audit.Change, n audit.Names) []audit.Event {
				r := c.Row()
				return one(pick(c, "forgejo:authorizedintegration:add", "forgejo:authorizedintegration:update",
					"forgejo:authorizedintegration:remove"), n.User(r.Int("user_id")),
					"%s authorized integration %s for issuer %s.", verb(c), r.Str("name"), r.Str("issuer"))
			},
		},
	}}
}

// userEvents covers users and organizations, which share the user table.
func userEvents(c *audit.Change, _ audit.Names) []audit.Event {
	r := c.Row()
	org := r.Int("type") == userTypeOrganization
	kind, prefix := prefixUser, prefixUser
	scope := audit.EntityRef{Type: audit.TypeUser, ID: r.Int("id"), Name: r.Str("name")}
	if org {
		kind, prefix = prefixOrg, prefixOrg
		scope.Type = audit.TypeOrganization
	}
	if c.Op != audit.OpUpdate {
		return one(pick(c, prefix+":create", "", prefix+":delete"), scope,
			"%s %s %s.", pick(c, "Created", "", "Deleted"), kind, r.Str("name"))
	}
	var out []audit.Event
	add := func(action, format string, args ...any) {
		out = append(out, one(action, scope, format, args...)...)
	}
	if c.Has("name") {
		add(prefix+":name:update", "Renamed %s %s to %s.", kind, c.Old.Str("name"), r.Str("name"))
	}
	if c.Has("visibility") {
		if org {
			add("organization:visibility", "Changed the visibility of %s.", r.Str("name"))
		} else {
			add("user:visibility:update", "Changed the visibility of %s.", r.Str("name"))
		}
	}
	if c.Has("type") {
		add("user:type:update", "Changed the type of %s to %d.", r.Str("name"), r.Int("type"))
	}
	if c.Has("is_admin") {
		add("user:status:admin", "%s %s an administrator.", onOff(r.Bool("is_admin"), "Made", "Stopped"), r.Str("name"))
	}
	if c.Has("is_active") {
		add("user:status:active", "%s %s.", onOff(r.Bool("is_active"), "Activated", "Deactivated"), r.Str("name"))
	}
	if c.Has("is_restricted") {
		add("user:status:restricted", "%s %s.", onOff(r.Bool("is_restricted"), "Restricted", "Unrestricted"), r.Str("name"))
	}
	if c.Has("prohibit_login") {
		add("forgejo:user:status:prohibitlogin", "%s %s from signing in.",
			onOff(r.Bool("prohibit_login"), "Prohibited", "Allowed"), r.Str("name"))
	}
	if c.Has("must_change_password") && r.Bool("must_change_password") {
		add("forgejo:user:password:mustchange", "Required %s to change their password.", r.Str("name"))
	}
	if c.Has("passwd", "passwd_hash_algo", "salt") {
		add("user:password", "Changed the password of %s.", r.Str("name"))
	}
	if c.Has("login_source", "login_type", "login_name") {
		add("user:authentication:source:update", "Changed the authentication source of %s.", r.Str("name"))
	}
	if c.Has("email") {
		add("user:email:primary", "Changed the primary email address of %s.", r.Str("name"))
	}
	if c.Has("allow_git_hook", "allow_import_local", "allow_create_organization", "max_repo_creation") {
		add("forgejo:user:permission:update",
			"Changed what %s may do: git hooks, local imports, organizations or repositories.", r.Str("name"))
	}
	return out
}

func repoEvents(c *audit.Change, n audit.Names) []audit.Event {
	r := c.Row()
	scope := audit.EntityRef{Type: audit.TypeRepository, ID: r.Int("id"), Name: r.Str("owner_name") + "/" + r.Str("name")}
	if c.Op != audit.OpUpdate {
		create := "repository:create"
		if r.Bool("is_fork") {
			create = "repository:fork:create"
		}
		return one(pick(c, create, "", "repository:delete"), scope,
			"%s repository %s.", pick(c, "Created", "", "Deleted"), scope.Name)
	}
	var out []audit.Event
	add := func(action, format string, args ...any) {
		out = append(out, one(action, scope, format, args...)...)
	}
	if c.Has("owner_id") {
		add("repository:transfer:finish", "Transferred repository %s from %s.",
			scope.Name, n.User(c.Old.Int("owner_id")).Name)
	}
	if c.Has("lower_name", "name") {
		add("repository:name:update", "Renamed repository %s/%s to %s.",
			c.Old.Str("owner_name"), c.Old.Str("name"), scope.Name)
	}
	if c.Has("is_private") {
		add("repository:visibility:update", "Made repository %s %s.",
			scope.Name, onOff(r.Bool("is_private"), "private", "public"))
	}
	if c.Has("is_archived") {
		add(onOff(r.Bool("is_archived"), "repository:archive", "repository:unarchive"), "%s repository %s.",
			onOff(r.Bool("is_archived"), "Archived", "Unarchived"), scope.Name)
	}
	if c.Went("is_mirror", false) {
		add("repository:mirror:convert", "Converted mirror %s to a repository.", scope.Name)
	}
	if c.Went("is_fork", false) {
		add("repository:fork:convert", "Converted fork %s to a repository.", scope.Name)
	}
	if c.Has("default_branch") {
		add("repository:branch:default", "Changed the default branch of %s to %s.", scope.Name, r.Str("default_branch"))
	}
	if c.Has("trust_model") {
		add("repository:signingverification", "Changed the signature trust model of %s.", scope.Name)
	}
	if c.Has("is_template") {
		add("forgejo:repository:template:update", "%s repository %s a template.",
			onOff(r.Bool("is_template"), "Made", "Stopped making"), scope.Name)
	}
	return out
}

func onOff(b bool, on, off string) string {
	if b {
		return on
	}
	return off
}

// auditMessages says whether anvil may name its writes in the change feed:
// the feed is on, and the forge's role may call pg_logical_emit_message.
var auditMessages struct {
	sync.Once
	ok bool
}

// audited runs fn in a transaction that also emits a logical decoding
// message naming op, so the feed attributes the transaction's changes to
// anvil instead of leaving them unattributed. Without the feed, or without
// the privilege, fn runs as it is.
func audited(ctx context.Context, op string, fn func(ctx context.Context) error) error {
	if !audit.Enabled() {
		return fn(ctx)
	}
	auditMessages.Do(func() {
		ok, err := db.GetEngine(ctx).SQL(`SELECT COALESCE(bool_or(has_function_privilege(oid, 'execute')), false)
			FROM pg_proc WHERE proname = 'pg_logical_emit_message'`).Get(&auditMessages.ok)
		if err != nil || !ok {
			auditMessages.ok = false
		}
		if !auditMessages.ok {
			slog.Warn("the forge's database role can't call pg_logical_emit_message; "+
				"anvil's own writes stay unattributed in the audit trail", slog.Any("error", err))
		}
	})
	if !auditMessages.ok {
		return fn(ctx)
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		e := db.GetEngine(ctx)
		if _, err := e.Exec("SELECT pg_logical_emit_message(true, ?, ?)", audit.MessagePrefix, op); err != nil {
			return fmt.Errorf("naming %s in the audit trail: %w", op, err)
		}
		return fn(ctx)
	})
}

// logToStderr moves Forgejo's own logs, its SQL errors among them, from
// stdout, where Forgejo writes them by default, to stderr with anvil's:
// stdout carries the audit events alone.
func logToStderr() {
	for _, name := range []string{log.DEFAULT, "xorm"} {
		log.GetManager().GetLogger(name).ReplaceAllWriters(log.NewEventWriterConsole("console", log.WriterMode{
			Level:        log.INFO,
			Flags:        log.FlagsFromBits(log.LstdFlags),
			WriterOption: log.WriterConsoleOption{Stderr: true},
		}))
	}
}
