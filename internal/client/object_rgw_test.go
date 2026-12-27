package client

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestRGWPrincipal(t *testing.T) {
	for user, want := range map[string]string{
		"obc-default-git-0b9c": "arn:aws:iam:::user/obc-default-git-0b9c",
		"team$obc-default-git": "arn:aws:iam::team:user/obc-default-git",
	} {
		if got := rgwPrincipal(user); !reflect.DeepEqual(got, map[string][]string{"AWS": {want}}) {
			t.Errorf("rgwPrincipal(%q) = %v, want %s", user, got, want)
		}
	}
}

func TestRGWStatements(t *testing.T) {
	actions := func(access RGWAccess) []string {
		var all []string
		for _, st := range rgwStatements("b", "u", access) {
			if !strings.HasPrefix(st.Sid, rgwSid("u")) {
				t.Errorf("statement %s isn't marked as u's", st.Sid)
			}
			all = append(all, st.Action...)
		}
		return all
	}
	for _, access := range []RGWAccess{RGWBackup, RGWRestore} {
		for _, a := range actions(access) {
			if strings.Contains(a, "Delete") {
				t.Errorf("access %d grants %s", access, a)
			}
		}
	}
	if !slices.Contains(actions(RGWBackup), "s3:PutObject") {
		t.Error("backup access can't write")
	}
	if slices.Contains(actions(RGWRestore), "s3:PutObject") {
		t.Error("restore access can write")
	}
	if got := rgwStatements("b", "u", RGWNone); len(got) != 0 {
		t.Errorf("RGWNone grants %v", got)
	}
	if rgwSid("a") == rgwSid("b") {
		t.Error("two users share a Sid")
	}
}
