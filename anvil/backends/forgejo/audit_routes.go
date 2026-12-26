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
	"net/http"
	"regexp"
	"strings"

	"hyperspike.io/forge-operator/anvil/internal/audit"
)

// route is shorthand for an audit.Route; method "" matches any write.
func route(method, path string, actions ...string) audit.Route {
	return audit.Route{Method: method, Path: regexp.MustCompile("^" + path + "$"), Actions: actions}
}

// Path segments as Forgejo's router matches them.
const (
	seg  = `[^/]+`
	rest = `(/.*)?`
)

// auditRoutes are Forgejo v17's requests that change audited rows
// (routers/web/web.go and routers/api/v1/api.go), with the actions each can
// cause. A change is attributed only to a request whose route allows its
// action, so a page view or a git fetch in the window can't take the
// credit. Repository and organization settings are matched whole: their
// pages change many kinds of row.
var auditRoutes = []audit.Route{
	// The web UI.
	route(http.MethodPost, `/user/sign_up`, "user:create", "user:email"),
	route(http.MethodPost, `/user/link_account_signup`, "user:create", "user:email"),
	route(http.MethodGet, `/user/oauth2/`+seg+`/callback`, "user:create", "user:email"),
	route(http.MethodGet, `/user/activate`, "user:status:active", "user:email:activate"),
	route(http.MethodPost, `/user/activate`, "user:status:active", "user:email:activate", "user:password"),
	route(http.MethodGet, `/user/activate_email`, "user:email"),
	route(http.MethodPost, `/user/reset_password`, "user:password", "user:twofactor"),
	route(http.MethodPost, `/user/settings`, "user:name", "user:visibility", "user:email"),
	route(http.MethodPost, `/user/settings/account`+rest, "user:password", "user:email", "user:delete"),
	route(http.MethodPost, `/user/settings/security`+rest, "user:twofactor", "user:webauth"),
	route(http.MethodPost, `/user/settings/applications`+rest,
		"user:accesstoken", "oauth2application", "authorizedintegration"),
	route(http.MethodPost, `/user/settings/keys`+rest, "user:key"),
	route(http.MethodPost, `/user/settings/actions`+rest, "user:secret"),
	route(http.MethodPost, `/user/settings/hooks`+rest, "user:webhook"),
	route(http.MethodPost, `/user/settings/integrations`+rest, "authorizedintegration"),
	route(http.MethodPost, `/admin/users`+rest, "user", "repository:create"),
	route(http.MethodPost, `/admin/emails`+rest, "user:email"),
	route(http.MethodPost, `/admin/auths`+rest, "system:authenticationsource"),
	route(http.MethodPost, `/admin/hooks`+rest, "system:webhook"),
	route(http.MethodPost, `/admin/system-hooks`+rest, "system:webhook"),
	route(http.MethodPost, `/admin/default-hooks`+rest, "system:webhook"),
	route(http.MethodPost, `/admin/applications`+rest, "oauth2application"),
	route(http.MethodPost, `/admin/actions`+rest, "system:secret"),
	route(http.MethodPost, `/admin/orgs`+rest, "organization"),
	route(http.MethodPost, `/admin/repos`+rest, "repository"),
	route(http.MethodPost, `/org/create`, "organization:create", "organization:member", "organization:team"),
	route(http.MethodPost, `/org/`+seg+`/members/action/`+seg, "organization:member", "organization:team:member"),
	route(http.MethodPost, `/org/`+seg+`/teams`+rest, "organization:team", "organization:member"),
	route(http.MethodPost, `/org/`+seg+`/settings`+rest, "organization", "user:name", "user:visibility"),
	route(http.MethodPost, `/repo/create`, "repository:create", "repository:collaborator"),
	route(http.MethodPost, `/repo/migrate`, "repository:create", "repository:mirror"),
	route(http.MethodPost, `/repo/fork/`+seg, "repository:fork", "repository:create"),
	route(http.MethodPost, `/`+seg+`/`+seg+`/settings`+rest, "repository"),
	route(http.MethodPost, `/`+seg+`/`+seg+`/action/`+seg, "repository:transfer"),
	// The API.
	route("", `/api/v1/users/`+seg+`/tokens`+rest, "user:accesstoken"),
	route("", `/api/v1/user/keys`+rest, "user:key"),
	route("", `/api/v1/user/gpg_keys`+rest, "user:key"),
	route("", `/api/v1/user/emails`+rest, "user:email"),
	route("", `/api/v1/user/settings`, "user:visibility", "user:name"),
	route("", `/api/v1/user/applications`+rest, "oauth2application"),
	route("", `/api/v1/user/hooks`+rest, "user:webhook"),
	route("", `/api/v1/user/actions`+rest, "user:secret"),
	route("", `/api/v1/user/repos`, "repository:create"),
	route("", `/api/v1/user/integrations`+rest, "authorizedintegration"),
	route("", `/api/v1/repos/migrate`, "repository:create", "repository:mirror"),
	route("", `/api/v1/repos/`+seg+`/`+seg+rest, "repository"),
	route("", `/api/v1/orgs`, "organization:create", "organization:member", "organization:team"),
	route("", `/api/v1/orgs/`+seg+`/repos`, "repository:create"),
	route("", `/api/v1/orgs/`+seg+rest, "organization"),
	route("", `/api/v1/teams/`+seg+rest, "organization:team"),
	route("", `/api/v1/admin/users`+rest, "user", "repository:create", "organization:create"),
	route("", `/api/v1/admin/emails`+rest, "user:email"),
	route("", `/api/v1/admin/hooks`+rest, "system:webhook"),
	route("", `/api/v1/admin/actions`+rest, "system:secret"),
	route("", `/api/v1/admin/unadopted`+rest, "repository:create"),
}

// auditSignIn tells Forgejo's sign-ins from their responses (routers/web
// /auth): a success redirects (303) away from the sign-in pages, a failure
// shows the form again (200). A password accepted before a second factor
// redirects to it and isn't a sign-in yet. API requests that get 401 are
// left out: the log can't tell bad credentials from none.
func auditSignIn(r *audit.Request) audit.SignInOutcome {
	redirect := r.Status >= 300 && r.Status < 400
	to := r.Location
	switch {
	case r.Method == http.MethodPost && r.Path == "/user/login":
		switch {
		case r.Status == 200:
			return audit.SignInFailed
		case redirect && !strings.Contains(to, "/user/two_factor") && !strings.Contains(to, "/user/webauthn") &&
			!strings.Contains(to, "/user/login"):
			return audit.SignInSucceeded
		}
	case r.Method == http.MethodPost && (r.Path == "/user/two_factor" || r.Path == "/user/two_factor/scratch"):
		switch {
		case r.Status == 200:
			return audit.TwoFactorFailed
		case redirect && !strings.Contains(to, "/user/two_factor") && !strings.Contains(to, "/user/login"):
			return audit.SignInSucceeded
		}
	case r.Method == http.MethodPost && r.Path == "/user/webauthn/assertion":
		switch r.Status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return audit.TwoFactorFailed
		case http.StatusOK:
			return audit.SignInSucceeded
		}
	case r.Method == http.MethodGet && strings.HasPrefix(r.Path, "/user/oauth2/") &&
		strings.HasSuffix(r.Path, "/callback"):
		switch {
		case !redirect:
		case strings.Contains(to, "/user/login"):
			return audit.SignInFailed
		case !strings.Contains(to, "/user/two_factor") && !strings.Contains(to, "/user/webauthn") &&
			!strings.Contains(to, "/user/link_account"):
			return audit.SignInSucceeded
		}
	}
	return audit.NotSignIn
}
