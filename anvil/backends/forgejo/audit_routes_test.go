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
	"slices"
	"testing"

	"hyperspike.io/forge-operator/anvil/internal/audit"
)

const (
	post, get     = http.MethodPost, http.MethodGet
	actAdmin      = "user:status:admin"
	actTokenAdd   = "user:accesstoken:add"
	actVisibility = "repository:visibility:update"
	login         = "/user/login"
	twoFactor     = "/user/two_factor"
	callback      = "/user/oauth2/keycloak/callback"
)

func TestAuditRoutes(t *testing.T) {
	allowed := func(method, path, action string) bool {
		r := &audit.Request{Method: method, Path: path}
		return slices.ContainsFunc(auditRoutes, func(rt audit.Route) bool { return rt.Allows(r, action) })
	}
	for _, tc := range []struct {
		method, path, action string
		want                 bool
	}{
		{post, "/api/v1/users/triage-bot/tokens", actTokenAdd, true},
		{http.MethodDelete, "/api/v1/users/triage-bot/tokens/agent", "user:accesstoken:remove", true},
		{post, "/user/settings/applications", actTokenAdd, true},
		{post, "/user/settings/applications", "forgejo:oauth2application:add", true},
		{post, "/user/settings/security/two_factor/enroll", "user:twofactor:enable", true},
		{post, "/acme/api/settings/collaboration", "repository:collaborator:add", true},
		{post, "/acme/api/settings/branches/edit", "repository:branch:protection:add", true},
		{post, "/org/acme/teams/owners/action/add", "organization:team:member:add", true},
		{post, "/admin/users/7/edit", actAdmin, true},
		{post, "/admin/auths/new", "system:authenticationsource:add", true},
		{http.MethodPatch, "/api/v1/repos/acme/api", actVisibility, true},
		{post, "/api/v1/user/keys", "user:key:ssh:add", true},
		// Requests that can't make the change.
		{get, "/acme/api", actVisibility, false},
		{post, "/api/v1/users/triage-bot/tokens", actAdmin, false},
		{post, "/acme/api/issues/new", "repository:collaborator:add", false},
	} {
		if got := allowed(tc.method, tc.path, tc.action); got != tc.want {
			t.Errorf("%s %s may cause %s: %v, want %v", tc.method, tc.path, tc.action, got, tc.want)
		}
	}
}

func TestAuditSignIn(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		status       int
		location     string
		want         audit.SignInOutcome
	}{
		{post, login, 303, "/", audit.SignInSucceeded},
		{post, login, 200, "", audit.SignInFailed},
		{post, login, 303, twoFactor, audit.NotSignIn},
		{post, twoFactor, 303, "/explore", audit.SignInSucceeded},
		{post, twoFactor, 200, "", audit.TwoFactorFailed},
		{get, callback, 303, "/", audit.SignInSucceeded},
		{get, callback, 303, login, audit.SignInFailed},
		{get, callback, 303, "/user/link_account", audit.NotSignIn},
		{get, login, 200, "", audit.NotSignIn},
		{get, "/api/v1/user", 401, "", audit.NotSignIn},
	} {
		r := &audit.Request{Method: tc.method, Path: tc.path, Status: tc.status, Location: tc.location}
		if got := auditSignIn(r); got != tc.want {
			t.Errorf("%s %s %d %s: %v, want %v", tc.method, tc.path, tc.status, tc.location, got, tc.want)
		}
	}
}
