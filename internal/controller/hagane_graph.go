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
	"context"
	"net/url"
	"strconv"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// The code graph (Hagane's docs/design/s5-graph.md): Codeboard's database,
// codeboard, on the install's Cluster. Its migrations need two things only
// a superuser may do, and CloudNativePG does both as one:
//   - the untrusted graph extension (and vector), made by the Database's
//     extensions before the migrations' CREATE EXTENSION IF NOT EXISTS;
//   - codeboard_graph_reader, NOLOGIN BYPASSRLS, a managed role of the
//     Cluster, which the database's owner is a member of so the migrations
//     can make it their functions' owner.
// The owner is a managed role too, hagane_graph_owner, with CREATEROLE for
// the groups the migrations make and the logins setup-roles makes in them.

const (
	graphDatabase   = "codeboard"
	graphOwnerRole  = "hagane_graph_owner"
	graphReaderRole = "codeboard_graph_reader"
)

// graphLogin is one of the graph's logins: its group, as setup-roles'
// --graph-login names it, its user, the key of its password and DSN in the
// database Secret, and the variable serve reads it from.
type graphLogin struct{ group, user, key, env string }

// haganeGraphLogins are the logins serve uses: the web's, analytics', and
// the dependency graphs' unless spec.graph.dependencies is false. The
// embedding worker's needs a model (HAGANE_OLLAMA_URL), so it isn't made.
func haganeGraphLogins(h *hyperv1.Hagane) []graphLogin {
	logins := []graphLogin{
		{"app", "hagane_graph_app", "graph-app", "HAGANE_GRAPH_DATABASE_URL"},
		{"graph", "hagane_graph_analytics", "graph-analytics", "HAGANE_GRAPH_ANALYTICS_DATABASE_URL"},
	}
	if d := h.Spec.Graph.Dependencies; d == nil || *d {
		logins = append(logins, graphLogin{"reference", "hagane_graph_reference", "graph-reference",
			"HAGANE_GRAPH_REFERENCE_DATABASE_URL"})
	}
	return logins
}

func haganeGraphOn(h *hyperv1.Hagane) bool      { return h.Spec.Graph != nil }
func haganeGraphOwner(h *hyperv1.Hagane) string { return h.Name + "-graph-owner" }

// haganeGraphRoles are the Cluster's managed roles for the graph.
func haganeGraphRoles(h *hyperv1.Hagane) []cnpgv1.RoleConfiguration {
	return []cnpgv1.RoleConfiguration{
		{Name: graphReaderRole, Comment: "Codeboard's graph reader (BYPASSRLS, made by the superuser)",
			Ensure: cnpgv1.EnsurePresent, BypassRLS: true},
		{Name: graphOwnerRole, Comment: "the code graph's schema owner", Ensure: cnpgv1.EnsurePresent,
			Login: true, CreateRole: true, InRoles: []string{graphReaderRole},
			PasswordSecret: &cnpgv1.LocalObjectReference{Name: haganeGraphOwner(h)}},
	}
}

// withGraphRoles sets the graph's managed roles in spec, keeping any
// others, and drops them when the graph is off: CloudNativePG then leaves
// the roles as they are.
func withGraphRoles(h *hyperv1.Hagane, managed *cnpgv1.ManagedConfiguration) *cnpgv1.ManagedConfiguration {
	var roles []cnpgv1.RoleConfiguration
	if managed != nil {
		for _, r := range managed.Roles {
			if r.Name != graphReaderRole && r.Name != graphOwnerRole {
				roles = append(roles, r)
			}
		}
	}
	if haganeGraphOn(h) {
		roles = append(roles, haganeGraphRoles(h)...)
	}
	if len(roles) == 0 && (managed == nil || managed.Services == nil) {
		return nil
	}
	out := &cnpgv1.ManagedConfiguration{Roles: roles}
	if managed != nil {
		out.Services = managed.Services
	}
	return out
}

// upsertGraphOwner keeps hagane_graph_owner's password, a basic-auth
// Secret as CloudNativePG wants it.
func (r *HaganeReconciler) upsertGraphOwner(ctx context.Context, h *hyperv1.Hagane) (string, error) {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: haganeGraphOwner(h), Namespace: h.Namespace}}
	err := r.upsert(ctx, h, s, "database", func() error {
		if s.CreationTimestamp.IsZero() {
			s.Type = corev1.SecretTypeBasicAuth
		}
		if s.Data == nil {
			s.Data = map[string][]byte{}
		}
		if len(s.Data[corev1.BasicAuthPasswordKey]) == 0 {
			p, err := randString(32)
			if err != nil {
				return err
			}
			s.Data[corev1.BasicAuthPasswordKey] = []byte(p)
		}
		s.Data[corev1.BasicAuthUsernameKey] = []byte(graphOwnerRole)
		return nil
	})
	return string(s.Data[corev1.BasicAuthPasswordKey]), err
}

// graphDSN is a password login to the graph's database.
func graphDSN(h *hyperv1.Hagane, user, password string) string {
	u := url.URL{Scheme: schemePostgres, User: url.UserPassword(user, password), Host: haganeDBHost(h) + ":5432",
		Path: "/" + graphDatabase, RawQuery: "sslmode=verify-full&sslrootcert=" + haganePGCAPath}
	return u.String()
}

// fillGraphLogins puts the graph's passwords and DSNs in the database
// Secret's data: each login's, made once, and the owner's for migrate.
func fillGraphLogins(h *hyperv1.Hagane, data map[string][]byte, ownerPassword string) error {
	data["graph-migrate-url"] = []byte(graphDSN(h, graphOwnerRole, ownerPassword))
	for _, l := range haganeGraphLogins(h) {
		if len(data[l.key+"-password"]) == 0 {
			p, err := randString(32)
			if err != nil {
				return err
			}
			data[l.key+"-password"] = []byte(p)
		}
		data[l.key+"-url"] = []byte(graphDSN(h, l.user, string(data[l.key+"-password"])))
	}
	return nil
}

// haganeGraphEnv is the graph's settings for serve.
func haganeGraphEnv(h *hyperv1.Hagane) []corev1.EnvVar {
	if !haganeGraphOn(h) {
		return nil
	}
	var env []corev1.EnvVar
	for _, l := range haganeGraphLogins(h) {
		env = append(env, secretEnv(l.env, haganeDBSecret(h), l.key+"-url"))
	}
	if b := h.Spec.Graph.Builders; b != nil {
		env = append(env, corev1.EnvVar{Name: "HAGANE_GRAPH_BUILDERS", Value: strconv.Itoa(int(*b))})
	}
	if a := h.Spec.Graph.Analysis; a != nil && !*a {
		env = append(env, corev1.EnvVar{Name: "HAGANE_GRAPH_ANALYSIS", Value: pgOff})
	}
	return env
}

// graphSetupArgs are setup-roles' --graph-login flags, and the database
// Secret's keys their password files come from.
func graphSetupArgs(h *hyperv1.Hagane) (args, keys []string) {
	if !haganeGraphOn(h) {
		return nil, nil
	}
	for _, l := range haganeGraphLogins(h) {
		args = append(args, "--graph-login", l.group+"="+l.user+":/etc/hagane/db/"+l.key+"-password")
		keys = append(keys, l.key+"-password")
	}
	return args, keys
}
