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

package audit

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/go-logr/logr"
)

// render runs AccessLogTemplate as Forgejo's access logger does
// (services/context/access_log.go), with its pointer fields.
func render(t *testing.T, req *http.Request, identity string, status int, location string) string {
	t.Helper()
	tpl := template.Must(template.New("log").Parse(AccessLogTemplate))
	rec := httptest.NewRecorder()
	if location != "" {
		rec.Header().Set("Location", location)
	}
	rec.WriteHeader(status)
	start := time.Unix(1700000000, 42)
	rid := "-"
	var buf bytes.Buffer
	err := tpl.Execute(&buf, struct {
		Identity       *string
		Start          *time.Time
		ResponseWriter statusRecorder
		Ctx            map[string]any
		RequestID      *string
	}{&identity, &start, statusRecorder{rec}, map[string]any{"RemoteHost": "203.0.113.9", "Req": req}, &rid})
	if err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

type statusRecorder struct{ *httptest.ResponseRecorder }

func (s statusRecorder) Status() int { return s.Code }

func TestAccessLogRoundTrip(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/users/triage-bot/tokens?token=s3cret&page=2", nil)
	req.Header.Set("User-Agent", "evil \"agent\"\tand\nnewline")
	line := render(t, req, "triage-bot", 201, "")
	if strings.ContainsAny(line, "\t\n") {
		t.Fatalf("a field broke the line: %q", line)
	}
	r, redacted, err := ParseAccessLine(line, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !redacted || strings.Contains(r.URI, "s3cret") || !strings.Contains(r.URI, "page=2") {
		t.Errorf("URI %q not redacted", r.URI)
	}
	if r.User != "triage-bot" || r.IP != "203.0.113.9" || r.Method != http.MethodPost || r.Status != 201 ||
		r.Path != "/api/v1/users/triage-bot/tokens" || r.UserAgent != "evil \"agent\"\tand\nnewline" ||
		r.RequestID != "" || r.Start != time.Unix(1700000000, 42) || r.Origin() != OriginAPI {
		t.Errorf("parsed %+v", r)
	}

	anon := render(t, httptest.NewRequest(http.MethodPost, loginPath, nil), "-", 303, "/explore?code=abc")
	r, redacted, err = ParseAccessLine(anon, time.Now())
	if err != nil || r.User != "" || !redacted || strings.Contains(r.Location, "abc") || r.Origin() != OriginUI {
		t.Errorf("anonymous %+v %v %v", r, redacted, err)
	}
}

func TestAccessLogMalformed(t *testing.T) {
	for _, line := range []string{"", "1 2 3", "x a b GET / 200 - - -", "1 a b GET / ok - - -", "1 %zz b GET / 200 - - -"} {
		if _, _, err := ParseAccessLine(line, time.Now()); err == nil {
			t.Errorf("%q parsed", line)
		}
	}
}

func TestAccessLogSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.sock")
	c := &Correlator{Window: time.Second}
	a := &AccessLog{Path: path, Correlator: c, Log: logr.Discard()}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- a.Start(ctx) }()
	line := render(t, httptest.NewRequest(http.MethodGet, "/", nil), alice, 200, "")
	deadline := time.Now().Add(5 * time.Second)
	for c.LastLine().IsZero() && time.Now().Before(deadline) {
		if conn, err := net.Dial("unix", path); err == nil {
			_, _ = conn.Write([]byte(line + "\n"))
			_ = conn.Close()
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c.LastLine().IsZero() {
		t.Fatal("no line arrived")
	}
}

const (
	alice     = "alice"
	aliceIP   = "10.0.0.1"
	loginPath = "/user/login"
)

// users is a UserResolver for tests: alice (1), bob (2) and root (3, an
// admin).
type users struct{}

func (users) UserByName(name string) (EntityRef, bool, bool) {
	ids := map[string]int64{alice: 1, "bob": 2, "root": 3}
	id, ok := ids[name]
	return EntityRef{Type: TypeUser, ID: id, Name: name}, name == "root", ok
}

func TestCorrelate(t *testing.T) {
	commit := time.Now()
	routes := []Route{
		{Method: http.MethodPost, Path: regexp.MustCompile(`^/api/v1/users/[^/]+/tokens$`), Actions: []string{"user:accesstoken"}},
		{Method: http.MethodPost, Path: regexp.MustCompile(`^/user/settings/applications$`), Actions: []string{"user:accesstoken"}},
	}
	req := func(user, ip, path string, startOff, arriveOff time.Duration) Request {
		return Request{User: user, IP: ip, Method: http.MethodPost, Path: path, Status: 201,
			Start: commit.Add(startOff), Arrived: commit.Add(arriveOff), RequestID: "r-" + user}
	}
	tokenEvent := func(owner int64) (*Event, *Change) {
		ev := NewEvent("user:accesstoken:add", EntityRef{Type: TypeUser, ID: owner}, "")
		attributeFromFeed(&ev, &Change{})
		return &ev, &Change{Table: "access_token"}
	}
	for _, tc := range []struct {
		name     string
		requests []Request
		owner    int64
		want     string
		actor    string
		ip       string
	}{
		{"one request", []Request{req(alice, aliceIP, "/api/v1/users/alice/tokens", -time.Second, time.Second)},
			1, AttributionExact, alice, aliceIP},
		{"two by one user", []Request{
			req(alice, aliceIP, "/api/v1/users/alice/tokens", -time.Second, time.Second),
			req(alice, "10.0.0.2", "/user/settings/applications", -time.Second, time.Second),
		}, 1, AttributionInferred, alice, ""},
		{"an admin and the user", []Request{
			req(alice, aliceIP, "/api/v1/users/alice/tokens", -time.Second, time.Second),
			req("root", "10.0.0.3", "/api/v1/users/alice/tokens", -time.Second, time.Second),
		}, 1, AttributionAmbiguous, "", ""},
		{"another user can't", []Request{req("bob", "10.0.0.2", "/api/v1/users/alice/tokens", -time.Second, time.Second)},
			1, AttributionNone, "", ""},
		{"a route that makes no tokens", []Request{req(alice, aliceIP, "/api/v1/repos/a/b", -time.Second, time.Second)},
			1, AttributionNone, "", ""},
		{"outside the window", []Request{req(alice, aliceIP, "/api/v1/users/alice/tokens", -time.Minute, -50*time.Second)},
			1, AttributionNone, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Correlator{Window: 5 * time.Second, Routes: routes}
			c.SetBots([]string{alice})
			for _, r := range tc.requests {
				c.Add(r)
			}
			ev, ch := tokenEvent(tc.owner)
			c.attribute(ev, ch, commit, users{})
			if ev.Metadata[MetaAttribution] != tc.want || ev.Actor.Name != tc.actor || ev.IPAddress != tc.ip {
				t.Errorf("got %v %+v %q", ev.Metadata[MetaAttribution], ev.Actor, ev.IPAddress)
			}
			if tc.want == AttributionExact && (ev.Actor.ID != 1 || ev.Origin != OriginAPI ||
				ev.Metadata[MetaActorKind] != "bot" || ev.Metadata[MetaRequestID] != "r-alice") {
				t.Errorf("exact %+v", ev)
			}
			if tc.want == AttributionAmbiguous && len(ev.Metadata[MetaCandidates].([]map[string]any)) != 2 {
				t.Errorf("candidates %v", ev.Metadata[MetaCandidates])
			}
		})
	}

	t.Run("anvil's own", func(t *testing.T) {
		c := &Correlator{Window: 5 * time.Second, Routes: routes}
		c.Add(req(alice, aliceIP, "/api/v1/users/alice/tokens", -time.Second, time.Second))
		ev := NewEvent("user:accesstoken:add", EntityRef{Type: TypeUser, ID: 1}, "")
		ch := &Change{Messages: []string{"ResetAdmin"}}
		attributeFromFeed(&ev, ch)
		c.attribute(&ev, ch, commit, users{})
		if ev.Metadata[MetaAttribution] != AttributionSystem {
			t.Errorf("%+v", ev)
		}
	})
}

func TestSignIns(t *testing.T) {
	now := time.Now()
	c := &Correlator{Forge: "forgejo", Window: time.Second, SignIn: func(r *Request) SignInOutcome {
		if r.Path != loginPath {
			return NotSignIn
		}
		if r.Status == 200 {
			return SignInFailed
		}
		return SignInSucceeded
	}}
	c.Add(Request{Path: loginPath, Method: http.MethodPost, Status: 303, IP: aliceIP, UserAgent: "ff",
		Start: now, Arrived: now})
	c.Add(Request{Path: "/", Method: http.MethodGet, Status: 200, IP: aliceIP, UserAgent: "ff", User: alice,
		Start: now.Add(100 * time.Millisecond), Arrived: now.Add(200 * time.Millisecond)})
	c.Add(Request{Path: loginPath, Method: http.MethodPost, Status: 200, IP: "10.0.0.9", Start: now, Arrived: now})
	if evs := c.signInEvents(now, users{}); len(evs) != 0 {
		t.Fatalf("emitted before the window: %v", evs)
	}
	evs := c.signInEvents(now.Add(2*time.Second), users{})
	if len(evs) != 2 {
		t.Fatalf("%d events", len(evs))
	}
	if evs[0].Action != ActionSignIn || evs[0].Actor.Name != "alice" || evs[0].Actor.ID != 1 ||
		evs[0].IPAddress != aliceIP || evs[0].Metadata[MetaAttribution] != AttributionInferred {
		t.Errorf("success %+v", evs[0])
	}
	if evs[1].Action != ActionSignInFail || evs[1].Actor.Name != "" || evs[1].IPAddress != "10.0.0.9" {
		t.Errorf("failure %+v", evs[1])
	}
}
