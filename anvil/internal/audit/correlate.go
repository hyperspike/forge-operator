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
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Route is a request the forge serves and the actions it can cause.
type Route struct {
	// Method is the HTTP method; empty matches any.
	Method string
	// Path matches the request's path.
	Path *regexp.Regexp
	// Actions are the action prefixes it can cause, such as
	// "user:accesstoken" or "repository". A forgejo: prefix on the
	// action is ignored when matching.
	Actions []string
}

// Allows is whether r can cause action.
func (rt *Route) Allows(r *Request, action string) bool {
	if rt.Method != "" && rt.Method != r.Method || !rt.Path.MatchString(r.Path) {
		return false
	}
	action = strings.TrimPrefix(action, "forgejo:")
	return slices.ContainsFunc(rt.Actions, func(p string) bool {
		return action == p || strings.HasPrefix(action, p+":")
	})
}

// SignInOutcome is what a request says about a sign-in.
type SignInOutcome int

const (
	// NotSignIn: the request isn't a sign-in.
	NotSignIn SignInOutcome = iota
	// SignInSucceeded: the forge signed someone in.
	SignInSucceeded
	// SignInFailed: a password, token or OAuth sign-in failed.
	SignInFailed
	// TwoFactorFailed: a second factor failed.
	TwoFactorFailed
)

// Sign-in actions. Gitea has an action for a failed second factor only;
// the others are Forgejo's.
const (
	ActionSignIn          = "forgejo:authentication:success"
	ActionSignInFail      = "forgejo:authentication:fail"
	ActionTwoFactorFail   = "user:authentication:fail:twofactor"
	sourceAccessLog       = "accesslog"
	metaUserAgent         = "user_agent"
	maxCandidates         = 5
	clockSkew             = 2 * time.Second
	requestRetention      = 2 * time.Minute
	maxRequests           = 50000
	signInFollowUpTimeout = 10 * time.Second
)

// UserResolver finds a user by name, as of now.
type UserResolver interface {
	UserByName(name string) (ref EntityRef, admin, ok bool)
}

// Correlator attributes the change feed's events to the requests in the
// forge's access log that made them, and turns sign-ins, which change no
// audited row, into events of their own. Add is called by the access
// log's connections; everything else by the feed's goroutine.
type Correlator struct {
	Forge  string
	Window time.Duration
	Routes []Route
	// SignIn classifies a request as a sign-in; nil makes none.
	SignIn func(r *Request) SignInOutcome

	mu       sync.Mutex
	requests []Request
	signIns  []Request
	bots     map[string]bool
	lastLine time.Time
}

// Add records a finished request.
func (c *Correlator) Add(r Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastLine = r.Arrived
	c.requests = append(c.requests, r)
	cut := 0
	for cut < len(c.requests) && (len(c.requests)-cut > maxRequests || r.Arrived.Sub(c.requests[cut].Arrived) > requestRetention) {
		cut++
	}
	c.requests = c.requests[cut:]
	if c.SignIn != nil && c.SignIn(&r) != NotSignIn {
		c.signIns = append(c.signIns, r)
	}
}

// LastLine is when the last access-log line arrived, zero before the
// first.
func (c *Correlator) LastLine() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastLine
}

// SetBots replaces the names of the forge's bot users.
func (c *Correlator) SetBots(names []string) {
	bots := make(map[string]bool, len(names))
	for _, n := range names {
		bots[strings.ToLower(n)] = true
	}
	c.mu.Lock()
	c.bots = bots
	c.mu.Unlock()
}

func (c *Correlator) actorKind(name string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bots[strings.ToLower(name)] {
		return "bot"
	}
	return "human"
}

// attribute sets the actor of ev, an event of change ch committed at
// commit, from the requests that could have made it. It runs once the
// window after the commit has passed, so that the line of the request
// that made the change, written when the request finished, has arrived.
func (c *Correlator) attribute(ev *Event, ch *Change, commit time.Time, users UserResolver) {
	if len(ch.Messages) > 0 {
		// anvil's own: attributed by the feed.
		return
	}
	c.mu.Lock()
	var cands []Request
	for i := range c.requests {
		r := &c.requests[i]
		if r.Status >= 400 || r.User == "" ||
			r.Start.After(commit.Add(clockSkew)) || r.Arrived.Before(commit.Add(-clockSkew)) ||
			r.Arrived.After(commit.Add(c.Window+clockSkew)) {
			continue
		}
		if !slices.ContainsFunc(c.Routes, func(rt Route) bool { return rt.Allows(r, ev.Action) }) {
			continue
		}
		cands = append(cands, *r)
	}
	c.mu.Unlock()
	cands = slices.DeleteFunc(cands, func(r Request) bool { return !fits(ev, &r, users) })
	switch {
	case len(cands) == 0:
		return
	case len(cands) == 1:
		c.setActor(ev, &cands[0], users, AttributionExact)
		ev.IPAddress = cands[0].IP
		ev.Metadata[metaUserAgent] = cands[0].UserAgent
		if cands[0].RequestID != "" {
			ev.Metadata[MetaRequestID] = cands[0].RequestID
		}
	case sameUser(cands):
		c.setActor(ev, &cands[0], users, AttributionInferred)
		if sameIP(cands) {
			ev.IPAddress = cands[0].IP
		}
	default:
		ev.Metadata[MetaAttribution] = AttributionAmbiguous
		var names []map[string]any
		for _, r := range cands[:min(len(cands), maxCandidates)] {
			names = append(names, map[string]any{
				"user": r.User, "ip_address": r.IP, "method": r.Method, "path": r.Path, MetaRequestID: r.RequestID,
			})
		}
		ev.Metadata[MetaCandidates] = names
	}
}

func (c *Correlator) setActor(ev *Event, r *Request, users UserResolver, attribution string) {
	ref, _, ok := users.UserByName(r.User)
	if !ok {
		ref = EntityRef{Type: TypeUser, Name: r.User}
	}
	ev.Actor = ref
	ev.Origin = r.Origin()
	ev.Metadata[MetaAttribution] = attribution
	ev.Metadata[MetaActorKind] = c.actorKind(r.User)
}

// fits is whether r's user could have made a change in ev's scope: a
// change to a user is the user's own, or a site admin's.
func fits(ev *Event, r *Request, users UserResolver) bool {
	if ev.Scope.Type != TypeUser || ev.Scope.ID == 0 {
		return true
	}
	ref, admin, ok := users.UserByName(r.User)
	return !ok || admin || ref.ID == ev.Scope.ID
}

func sameUser(rs []Request) bool {
	return !slices.ContainsFunc(rs, func(r Request) bool { return !strings.EqualFold(r.User, rs[0].User) })
}

func sameIP(rs []Request) bool {
	return !slices.ContainsFunc(rs, func(r Request) bool { return r.IP != rs[0].IP })
}

// signInEvents are the sign-ins whose window has passed. A sign-in
// request is anonymous (the forge signs the user in while serving it), so
// a success is attributed to the user of the next signed-in request from
// the same address and client, which is the browser following the
// redirect; a failure has no actor.
func (c *Correlator) signInEvents(now time.Time, users UserResolver) []Event {
	if c.SignIn == nil {
		return nil
	}
	c.mu.Lock()
	var due []Request
	for len(c.signIns) > 0 && now.Sub(c.signIns[0].Arrived) >= c.Window {
		due = append(due, c.signIns[0])
		c.signIns = c.signIns[1:]
	}
	requests := slices.Clone(c.requests)
	c.mu.Unlock()
	var out []Event
	for i := range due {
		r := &due[i]
		ev := NewEvent("", EntityRef{Type: TypeUser}, "")
		ev.Time = r.Start.UTC()
		ev.IPAddress = r.IP
		ev.Origin = r.Origin()
		ev.Actor = EntityRef{Type: TypeUser}
		ev.Metadata[MetaSource] = sourceAccessLog
		ev.Metadata[MetaForge] = c.Forge
		ev.Metadata[MetaAttribution] = AttributionInferred
		ev.Metadata[metaUserAgent] = r.UserAgent
		ev.Metadata["path"] = r.Path
		ev.Metadata["status"] = r.Status
		if r.RequestID != "" {
			ev.Metadata[MetaRequestID] = r.RequestID
		}
		user := r.User
		outcome := c.SignIn(r)
		if outcome == SignInSucceeded && user == "" {
			user = followUpUser(requests, r)
		}
		if user != "" {
			ref, _, ok := users.UserByName(user)
			if !ok {
				ref = EntityRef{Type: TypeUser, Name: user}
			}
			ev.Actor, ev.Scope = ref, ref
			ev.Metadata[MetaActorKind] = c.actorKind(user)
		}
		who := ev.Scope.Name
		if who == "" {
			who = "an unknown user"
		}
		switch outcome {
		case SignInSucceeded:
			ev.Action, ev.Message = ActionSignIn, "Signed in "+who+" from "+r.IP+"."
		case SignInFailed:
			ev.Action, ev.Message = ActionSignInFail, "Failed sign-in of "+who+" from "+r.IP+"."
		case TwoFactorFailed:
			ev.Action, ev.Message = ActionTwoFactorFail, "Failed two-factor authentication for user "+who+" from "+r.IP+"."
		default:
			continue
		}
		out = append(out, ev)
	}
	return out
}

// followUpUser is the user of the first signed-in request after r from
// r's address and client.
func followUpUser(requests []Request, r *Request) string {
	for i := range requests {
		f := &requests[i]
		if f.User != "" && f.IP == r.IP && f.UserAgent == r.UserAgent &&
			!f.Start.Before(r.Start) && f.Start.Sub(r.Start) <= signInFollowUpTimeout {
			return f.User
		}
	}
	return ""
}
