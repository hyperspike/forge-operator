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

package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestAdminID(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		want    int64
		wantErr bool
	}{
		{name: "the admin's ID", status: http.StatusOK, body: `{"id":3,"login":"gitea","is_admin":true}`, want: 3},
		{name: "wrong password", status: http.StatusUnauthorized, body: `{"message":"user's password is invalid"}`, wantErr: true},
		{name: "no ID", status: http.StatusOK, body: `{"login":"gitea"}`, wantErr: true},
		{name: "not JSON", status: http.StatusOK, body: `<html>`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/user" {
					t.Errorf("request %s %s, want GET /api/v1/user", r.Method, r.URL.Path)
				}
				if u, p, ok := r.BasicAuth(); !ok || u != Gitea || p != "s3cret" {
					t.Errorf("basic auth %q:%q, want the Secret's username and password", u, p)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			got, err := adminID(t.Context(), srv.Client(), srv.URL, Gitea, "s3cret")
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("adminID = %d, %v; want %d, error %t", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestNewAdminToken(t *testing.T) {
	for _, tc := range []struct {
		name         string
		deleteStatus int
		postStatus   int
		postBody     string
		want         string
		wantErr      bool
	}{
		{name: "replaces the old token", deleteStatus: http.StatusNoContent, postStatus: http.StatusCreated,
			postBody: `{"id":2,"name":"admin","sha1":"t0ken"}`, want: "t0ken"},
		{name: "no old token", deleteStatus: http.StatusNotFound, postStatus: http.StatusCreated,
			postBody: `{"id":1,"name":"admin","sha1":"t0ken"}`, want: "t0ken"},
		{name: "delete refused", deleteStatus: http.StatusUnauthorized, wantErr: true},
		{name: "create refused", deleteStatus: http.StatusNotFound, postStatus: http.StatusBadRequest,
			postBody: `{"message":"bad scope"}`, wantErr: true},
		{name: "no token in the response", deleteStatus: http.StatusNotFound, postStatus: http.StatusCreated,
			postBody: `{"id":1,"name":"admin"}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.Path)
				if u, p, ok := r.BasicAuth(); !ok || u != Gitea || p != "s3cret" {
					t.Errorf("basic auth %q:%q, want the Secret's username and password", u, p)
				}
				switch r.Method + " " + r.URL.Path {
				case "DELETE /api/v1/users/gitea/tokens/admin":
					w.WriteHeader(tc.deleteStatus)
				case "POST /api/v1/users/gitea/tokens":
					var opt struct {
						Name   string   `json:"name"`
						Scopes []string `json:"scopes"`
					}
					if err := json.NewDecoder(r.Body).Decode(&opt); err != nil {
						t.Errorf("token request: %v", err)
					}
					if opt.Name != adminTokenName || !slices.Contains(opt.Scopes, "write:issue") {
						t.Errorf("token request %+v, want %q with write:issue", opt, adminTokenName)
					}
					w.WriteHeader(tc.postStatus)
					_, _ = w.Write([]byte(tc.postBody))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusTeapot)
				}
			}))
			defer srv.Close()
			got, err := newAdminToken(t.Context(), srv.Client(), srv.URL, Gitea, "s3cret")
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("newAdminToken = %q, %v; want %q, error %t", got, err, tc.want, tc.wantErr)
			}
			if len(calls) == 0 || calls[0] != "DELETE /api/v1/users/gitea/tokens/admin" {
				t.Errorf("requests %v, want the old token deleted first", calls)
			}
		})
	}
}

func TestAdminTokenCurrent(t *testing.T) {
	scopes := []byte(strings.Join(adminTokenScopes, ","))
	for _, tc := range []struct {
		name string
		data map[string][]byte
		want bool
	}{
		{name: "no token", data: map[string][]byte{adminTokenScopesKey: scopes}},
		{name: "from v0.10.4 or earlier, no scopes recorded", data: map[string][]byte{adminTokenKey: []byte("t")}},
		{name: "other scopes", data: map[string][]byte{adminTokenKey: []byte("t"),
			adminTokenScopesKey: []byte("write:admin,write:organization,write:repository,write:user")}},
		{name: "current", data: map[string][]byte{adminTokenKey: []byte("t"), adminTokenScopesKey: scopes}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := adminTokenCurrent(&corev1.Secret{Data: tc.data}); got != tc.want {
				t.Errorf("adminTokenCurrent = %t, want %t", got, tc.want)
			}
		})
	}
}
