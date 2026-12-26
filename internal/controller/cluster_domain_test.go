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
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Tests don't read the machine's own resolv.conf: one that does sets
// resolvConfPath itself.
func init() { resolvConfPath = filepath.Join(os.TempDir(), "forge-operator-no-resolv.conf") }

// tempDirT is what withResolvConf needs of a *testing.T or GinkgoT().
type tempDirT interface {
	Helper()
	TempDir() string
	Fatal(args ...any)
	Cleanup(func())
}

// withResolvConf points resolvConfPath at a file holding content for t.
func withResolvConf(t tempDirT, content string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "resolv.conf")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	old := resolvConfPath
	resolvConfPath = p
	t.Cleanup(func() { resolvConfPath = old })
}

func TestSearchListDomain(t *testing.T) {
	for _, tc := range []struct {
		name, content, want string
		ok                  bool
	}{
		{name: "a pod's", content: "search forge-operator-system.svc.cluster.north svc.cluster.north cluster.north\nnameserver 10.96.0.10\noptions ndots:5\n",
			want: "cluster.north", ok: true},
		{name: "the default", content: "nameserver 10.96.0.10\nsearch ns.svc.cluster.local svc.cluster.local cluster.local\n", want: "cluster.local", ok: true},
		{name: "trailing dots", content: "search ns.svc.corp.internal. svc.corp.internal. corp.internal.\n", want: "corp.internal", ok: true},
		{name: "a workstation's", content: "search lan example.com\nnameserver 192.168.1.1\n"},
		{name: "no search line", content: "nameserver 10.96.0.10\n"},
		{name: "a bare svc", content: "search svc.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withResolvConf(t, tc.content)
			got, ok := searchListDomain(resolvConfPath)
			if got != tc.want || ok != tc.ok {
				t.Errorf("searchListDomain = %q, %t; want %q, %t", got, ok, tc.want, tc.ok)
			}
		})
	}
	if _, ok := searchListDomain(filepath.Join(t.TempDir(), "missing")); ok {
		t.Error("a missing file named a domain")
	}
}

func TestFallbackClusterDomain(t *testing.T) {
	t.Setenv("CLUSTER_DOMAIN", "")
	if got := fallbackClusterDomain(); got != defaultClusterDomain {
		t.Errorf("without a search list: %q, want %q", got, defaultClusterDomain)
	}
	withResolvConf(t, "search ns.svc.cluster.north svc.cluster.north cluster.north\n")
	if got := fallbackClusterDomain(); got != "cluster.north" {
		t.Errorf("from the search list: %q, want cluster.north", got)
	}
	if got := agentClusterDomain(nil); got != "cluster.north" {
		t.Errorf("agentClusterDomain from the search list: %q, want cluster.north", got)
	}
	t.Setenv("CLUSTER_DOMAIN", "corp.internal")
	if got := fallbackClusterDomain(); got != "corp.internal" {
		t.Errorf("$CLUSTER_DOMAIN: %q, want it over the search list", got)
	}
}

func TestClusterNameservers(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		want          []string
	}{
		{name: "a pod's", content: "search ns.svc.cluster.local svc.cluster.local cluster.local\nnameserver 10.96.0.10\n",
			want: []string{"10.96.0.10"}},
		{name: "two", content: "nameserver 10.96.0.10\nnameserver fd00::a\nsearch ns.svc.cluster.local svc.cluster.local\n",
			want: []string{"10.96.0.10", "fd00::a"}},
		{name: "a workstation's", content: "search lan\nnameserver 192.168.1.1\n"},
		{name: "a node's", content: "nameserver 169.254.169.253\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withResolvConf(t, tc.content)
			if got := clusterNameservers(resolvConfPath); !slices.Equal(got, tc.want) {
				t.Errorf("clusterNameservers() = %v, want %v", got, tc.want)
			}
		})
	}
}
