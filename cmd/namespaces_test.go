package main

import (
	"reflect"
	"slices"
	"testing"
)

func TestCacheNamespaces(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		operator string
		want     []string // nil means all namespaces
	}{
		{name: "empty watches all", in: "", want: nil},
		{name: "only separators watches all", in: " , ,", want: nil},
		{name: "single namespace adds cert-manager", in: "git", want: []string{"cert-manager", "git"}},
		{name: "trims and dedupes", in: " git, default ,git", want: []string{"cert-manager", "default", "git"}},
		{name: "cert-manager already listed", in: "cert-manager,git", want: []string{"cert-manager", "git"}},
		{
			name: "restricted adds the operator's", in: "code", operator: "forge-system",
			want: []string{"cert-manager", "code", "forge-system"},
		},
		{name: "all namespaces include the operator's", in: "", operator: "forge-system", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := cacheNamespaces(tt.in, tt.operator)
			if tt.want == nil {
				if got != nil {
					t.Fatalf("expected nil (all namespaces), got %v", got)
				}
				return
			}
			keys := make([]string, 0, len(got))
			for k := range got {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			if !reflect.DeepEqual(keys, tt.want) {
				t.Fatalf("got %v, want %v", keys, tt.want)
			}
		})
	}
}

func TestRunnerWebhookHost(t *testing.T) {
	const svcURL = "http://forge-operator-runner-webhook.forge-operator-system.svc:9444"
	ns := cacheNamespaces("git", "")
	host, err := runnerWebhookHost(svcURL, ns)
	if err != nil || host != "forge-operator-runner-webhook.forge-operator-system.svc" {
		t.Fatalf("got %q, %v", host, err)
	}
	if _, ok := ns["forge-operator-system"]; !ok {
		t.Fatalf("the webhook Service's namespace isn't cached: %v", ns)
	}
	// Watching every namespace already covers it.
	if _, err := runnerWebhookHost(svcURL, nil); err != nil {
		t.Fatal(err)
	}
	ns = cacheNamespaces("git", "")
	if _, err := runnerWebhookHost("https://hooks.example.com", ns); err != nil || len(ns) != 2 {
		t.Fatalf("a public host changed the cache: %v, %v", ns, err)
	}
	if host, err := runnerWebhookHost("", ns); host != "" || err != nil {
		t.Fatalf("got %q, %v without a URL", host, err)
	}
	if _, err := runnerWebhookHost("hooks.example.com", ns); err == nil {
		t.Fatal("a URL without a scheme was accepted")
	}
}
