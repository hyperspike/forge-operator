package client

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode"
)

// TestB2UserPolicySize checks a Gitea's user can hold its bucket, backup
// and restore grants: B2 limits a user's inline policies to 2,048
// characters in all, not counting whitespace.
func TestB2UserPolicySize(t *testing.T) {
	// The longest bucket names S3 allows.
	bucket := strings.Repeat("b", 63)
	total := 0
	for _, build := range []func(string, string) (string, error){bucketAccess, backupAccess, restoreAccess} {
		doc, err := build(bucket, "")
		if err != nil {
			t.Fatal(err)
		}
		total += len(strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, doc))
	}
	if total > 2048 {
		t.Fatalf("a B2 user's policies are %d characters, over B2's 2,048", total)
	}
}

func TestB2TrustPolicy(t *testing.T) {
	doc, err := b2TrustPolicy("arn:aws:iam::000000000000:oidc-provider/oidc.example.com/c", "https://oidc.example.com/c/",
		&RoleOpts{Namespace: "code", ServiceAccount: "forge"})
	if err != nil {
		t.Fatal(err)
	}
	var policy struct {
		Statement []struct {
			Principal map[string]string
			Action    []string
			Condition map[string]map[string]string
		}
	}
	if err := json.Unmarshal([]byte(doc), &policy); err != nil {
		t.Fatal(err)
	}
	if len(policy.Statement) != 1 {
		t.Fatalf("statements: %s", doc)
	}
	s := policy.Statement[0]
	want := map[string]string{
		"oidc.example.com/c:sub": "system:serviceaccount:code:forge",
		"oidc.example.com/c:aud": B2Audience,
	}
	for k, v := range want {
		if s.Condition["StringEquals"][k] != v {
			t.Errorf("condition %s = %q, want %q", k, s.Condition["StringEquals"][k], v)
		}
	}
	if s.Principal["Federated"] == "" || len(s.Action) != 1 || s.Action[0] != "sts:AssumeRoleWithWebIdentity" {
		t.Errorf("statement: %s", doc)
	}
}
