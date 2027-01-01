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
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	hapi "github.com/hyperspike/hagane/client"
)

// fieldItems is the items of a Hagane page.
const fieldItems = "items"

// fakeHaganeAPI is the part of Hagane's API the Org and Repo reconcilers use,
// in memory, answering with the status codes of Hagane's OpenAPI document.
type fakeHaganeAPI struct {
	token string

	mu       sync.Mutex
	calls    []string
	orgs     map[string]*hapi.Organization
	orgEnt   map[string]string
	teams    map[string]map[string]*fakeTeam
	orgHooks map[string]*[]hapi.Webhook
	repos    map[string]*fakeRepo

	bots      map[string]*hapi.Bot
	botTokens map[string][]hapi.WorkloadToken
	conns     map[string]hapi.CreateImportConnection
	imports   map[string]*hapi.Import
	// importFail is a source whose import fails.
	importFail string
	scim       map[string]*scimUser
	scimToken  string
	idpGroups  []hapi.IdpGroup

	// people are the enrolled local accounts, disabled those an owner
	// (or the operator) disabled; invites, the open invitations, by
	// login. localPolicy is the enterprise's local_accounts ("" is on),
	// passkeyRequired its passkey policy: the operator's token, a
	// service account, still invites under it, but can't disable.
	people          map[string]bool
	disabled        map[string]bool
	invites         map[string]*fakeInvite
	localPolicy     string
	passkeyRequired bool
	now             func() time.Time

	// trustDomains are the enterprise's SPIFFE trust domains, by name, as
	// the bodies that made or last changed them; svidAudience is the
	// audience an SVID must have. An SVID is "svid:<id>|<audience>"
	// (fakeSVIDs), and acts as the bot bound to id.
	trustDomains map[string]map[string]any
	// orgBots are org bots, by org/login, as the bodies that made or last
	// changed them; orgRoles the org roles setOrgMember gave, by org/login.
	orgBots  map[string]map[string]any
	orgRoles map[string]string
	// botSpiffeScopes are the spiffe_scopes enterprise bots were given.
	botSpiffeScopes map[string][]string
	svidAudience    string
	// svidRefused refuses every SVID.
	svidRefused bool

	// oauthApps are the OAuth apps, by client ID; oauthSecrets their
	// secrets. discovery is the OpenID Connect discovery document, served
	// without a credential; none when nil.
	oauthApps    map[string]*hapi.OAuthApp
	oauthSecrets map[string]string
	discovery    map[string]string
}

type fakeInvite struct {
	hapi.LocalInvitation
	ID        uuid.UUID
	CreatedAt time.Time
}

type fakeTeam struct {
	team    hapi.Team
	members []string
	repos   map[string]string
}

type fakeRepo struct {
	repo     hapi.Repository
	collabs  map[string]string
	keys     []hapi.DeployKey
	labels   []hapi.Label
	rulesets []hapi.Ruleset
	mirrors  []hapi.RepoMirror
	hooks    []hapi.Webhook
	secrets  map[string]string
	vars     map[string]string
}

func newFakeHaganeAPI(token string) *fakeHaganeAPI {
	return &fakeHaganeAPI{token: token, orgs: map[string]*hapi.Organization{}, orgEnt: map[string]string{},
		teams: map[string]map[string]*fakeTeam{}, orgHooks: map[string]*[]hapi.Webhook{}, repos: map[string]*fakeRepo{},
		bots: map[string]*hapi.Bot{}, botTokens: map[string][]hapi.WorkloadToken{}, conns: map[string]hapi.CreateImportConnection{},
		imports: map[string]*hapi.Import{}, scim: map[string]*scimUser{}, scimToken: "hgscim_test",
		people: map[string]bool{}, disabled: map[string]bool{}, invites: map[string]*fakeInvite{}, now: time.Now,
		trustDomains: map[string]map[string]any{}, orgBots: map[string]map[string]any{}, orgRoles: map[string]string{},
		botSpiffeScopes: map[string][]string{}, oauthApps: map[string]*hapi.OAuthApp{}, oauthSecrets: map[string]string{}}
}

// called lists the calls that changed something, as "METHOD path".
func (f *fakeHaganeAPI) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeHaganeAPI) resetCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func problem(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "detail": detail})
}

// problemCoded is a problem with Hagane's machine-readable code.
func problemCoded(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "code": code, "detail": detail})
}

// enrol is the person enrolling with their open invitation.
func (f *fakeHaganeAPI) enrol(login string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.invites, login)
	f.people[login] = true
}

// withdraw is an owner revoking the login's open invitation in Hagane.
func (f *fakeHaganeAPI) withdraw(login string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.invites, login)
}

// disable is an owner disabling the local account in Hagane.
func (f *fakeHaganeAPI) disable(login string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disabled[login] = true
}

func decode[T any](r *http.Request) T {
	var v T
	_ = json.NewDecoder(r.Body).Decode(&v)
	return v
}

func page[T any](items []T) map[string]any {
	if items == nil {
		items = []T{}
	}
	return map[string]any{fieldItems: items, "next_cursor": nil}
}

func (f *fakeHaganeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/scim/v2/") {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.serveSCIM(w, r)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/.well-known/openid-configuration" {
		if f.discovery == nil {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, f.discovery)
		return
	}
	if auth := r.Header.Get("Authorization"); auth != "Bearer "+f.token && !f.svidOK(strings.TrimPrefix(auth, "Bearer ")) {
		problem(w, http.StatusUnauthorized, "bad token")
		return
	}
	if r.Method != http.MethodGet {
		f.calls = append(f.calls, r.Method+" "+strings.TrimPrefix(r.URL.Path, "/api/v1"))
	}
	mux := http.NewServeMux()
	f.routes(mux)
	mux.ServeHTTP(w, r)
}

// svidOK is whether tok is an SVID the fake accepts: for its audience,
// of a bot bound to its ID, in a trust domain it trusts.
func (f *fakeHaganeAPI) svidOK(tok string) bool {
	rest, ok := strings.CutPrefix(tok, "svid:")
	if !ok || f.svidRefused {
		return false
	}
	id, aud, _ := strings.Cut(rest, "|")
	if aud != f.svidAudience {
		return false
	}
	td, _, _ := strings.Cut(strings.TrimPrefix(id, "spiffe://"), "/")
	if f.trustDomains[td] == nil {
		return false
	}
	for _, b := range f.bots {
		if b.SpiffeId != nil && *b.SpiffeId == id {
			return true
		}
	}
	return false
}

// fakeSVIDs gives the fake's SVIDs.
type fakeSVIDs struct{}

func (fakeSVIDs) JWT(_ context.Context, id, aud string) (string, error) {
	return "svid:" + id + "|" + aud, nil
}

//nolint:gocyclo // one handler per route
func (f *fakeHaganeAPI) routes(mux *http.ServeMux) {
	const p = "/api/v1"
	f.oauthAppRoutes(mux, p)
	mux.HandleFunc("POST "+p+"/enterprises/{e}/orgs", func(w http.ResponseWriter, r *http.Request) {
		b := decode[hapi.CreateOrganization](r)
		if _, ok := f.orgs[b.Login]; ok {
			problem(w, http.StatusConflict, "taken")
			return
		}
		o := &hapi.Organization{Id: uuid.New(), Login: b.Login, Name: derefString(b.Name), CreatedAt: time.Now()}
		f.orgs[b.Login], f.orgEnt[b.Login] = o, r.PathValue("e")
		f.teams[b.Login] = map[string]*fakeTeam{}
		writeJSON(w, http.StatusCreated, o)
	})
	org := func(w http.ResponseWriter, r *http.Request) *hapi.Organization {
		o := f.orgs[r.PathValue("org")]
		if o == nil {
			problem(w, http.StatusNotFound, "no org")
		}
		return o
	}
	mux.HandleFunc("GET "+p+"/orgs/{org}", func(w http.ResponseWriter, r *http.Request) {
		if o := org(w, r); o != nil {
			writeJSON(w, http.StatusOK, o)
		}
	})
	mux.HandleFunc("PATCH "+p+"/orgs/{org}", func(w http.ResponseWriter, r *http.Request) {
		if o := org(w, r); o != nil {
			if b := decode[hapi.UpdateOrganization](r); b.Name != nil {
				o.Name = *b.Name
			}
			writeJSON(w, http.StatusOK, o)
		}
	})
	mux.HandleFunc("DELETE "+p+"/orgs/{org}", func(w http.ResponseWriter, r *http.Request) {
		if o := org(w, r); o != nil {
			delete(f.orgs, o.Login)
			w.WriteHeader(http.StatusNoContent)
		}
	})

	mux.HandleFunc("GET "+p+"/orgs/{org}/teams", func(w http.ResponseWriter, r *http.Request) {
		if org(w, r) == nil {
			return
		}
		var out []hapi.Team
		for _, t := range f.teams[r.PathValue("org")] {
			out = append(out, t.team)
		}
		writeJSON(w, http.StatusOK, page(out))
	})
	mux.HandleFunc("POST "+p+"/orgs/{org}/teams", func(w http.ResponseWriter, r *http.Request) {
		if org(w, r) == nil {
			return
		}
		b := decode[hapi.CreateTeam](r)
		t := &fakeTeam{team: hapi.Team{Id: uuid.New(), Name: b.Name, Slug: derefString(b.Slug),
			Description: derefString(b.Description), Org: r.PathValue("org")}, repos: map[string]string{}}
		f.teams[r.PathValue("org")][t.team.Slug] = t
		writeJSON(w, http.StatusCreated, t.team)
	})
	team := func(w http.ResponseWriter, r *http.Request) *fakeTeam {
		t := f.teams[r.PathValue("org")][r.PathValue("team")]
		if t == nil {
			problem(w, http.StatusNotFound, "no team")
		}
		return t
	}
	mux.HandleFunc("PATCH "+p+"/orgs/{org}/teams/{team}", func(w http.ResponseWriter, r *http.Request) {
		if t := team(w, r); t != nil {
			b := decode[hapi.UpdateTeam](r)
			if b.Name != nil {
				t.team.Name = *b.Name
			}
			if b.Description != nil {
				t.team.Description = *b.Description
			}
			writeJSON(w, http.StatusOK, t.team)
		}
	})
	mux.HandleFunc("DELETE "+p+"/orgs/{org}/teams/{team}", func(w http.ResponseWriter, r *http.Request) {
		if team(w, r) != nil {
			delete(f.teams[r.PathValue("org")], r.PathValue("team"))
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("GET "+p+"/orgs/{org}/teams/{team}/members", func(w http.ResponseWriter, r *http.Request) {
		if t := team(w, r); t != nil {
			out := make([]hapi.TeamMember, 0, len(t.members))
			for _, m := range t.members {
				out = append(out, hapi.TeamMember{Login: m, Kind: hapi.TeamMemberKindUser, Role: "member"})
			}
			writeJSON(w, http.StatusOK, page(out))
		}
	})
	mux.HandleFunc("PUT "+p+"/orgs/{org}/teams/{team}/members/{login}", func(w http.ResponseWriter, r *http.Request) {
		if t := team(w, r); t != nil {
			if !slices.Contains(t.members, r.PathValue("login")) {
				t.members = append(t.members, r.PathValue("login"))
			}
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("DELETE "+p+"/orgs/{org}/teams/{team}/members/{login}", func(w http.ResponseWriter, r *http.Request) {
		if t := team(w, r); t != nil {
			t.members = slices.DeleteFunc(t.members, func(m string) bool { return m == r.PathValue("login") })
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("PUT "+p+"/orgs/{org}/teams/{team}/repos/{repo}", func(w http.ResponseWriter, r *http.Request) {
		if t := team(w, r); t != nil {
			t.repos[r.PathValue("repo")] = decode[hapi.SetTeamRepository](r).Role
			writeJSON(w, http.StatusOK, map[string]string{})
		}
	})
	mux.HandleFunc("GET "+p+"/orgs/{org}/idp-groups", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, page(f.idpGroups))
	})
	mux.HandleFunc("PUT "+p+"/orgs/{org}/teams/{team}/idp-group", func(w http.ResponseWriter, r *http.Request) {
		if t := team(w, r); t != nil {
			b := decode[hapi.LinkIdpGroup](r)
			for i := range f.idpGroups {
				if f.idpGroups[i].Id == b.GroupId {
					t.team.IdpGroup = &f.idpGroups[i]
					t.members = nil
				}
			}
			writeJSON(w, http.StatusOK, t.team)
		}
	})
	mux.HandleFunc("GET "+p+"/orgs/{org}/teams/{team}/repos", func(w http.ResponseWriter, r *http.Request) {
		if t := team(w, r); t != nil {
			out := make([]hapi.TeamRepository, 0, len(t.repos))
			for repo, role := range t.repos {
				out = append(out, hapi.TeamRepository{Repository: repo, Role: role})
			}
			writeJSON(w, http.StatusOK, page(out))
		}
	})
	mux.HandleFunc("DELETE "+p+"/orgs/{org}/teams/{team}/repos/{repo}", func(w http.ResponseWriter, r *http.Request) {
		if t := team(w, r); t != nil {
			delete(t.repos, r.PathValue("repo"))
			w.WriteHeader(http.StatusNoContent)
		}
	})

	hooks := func(prefix string, list func(r *http.Request) *[]hapi.Webhook) {
		mux.HandleFunc("GET "+prefix+"/hooks", func(w http.ResponseWriter, r *http.Request) {
			if l := list(r); l != nil {
				writeJSON(w, http.StatusOK, page(*l))
			} else {
				problem(w, http.StatusNotFound, "none")
			}
		})
		mux.HandleFunc("POST "+prefix+"/hooks", func(w http.ResponseWriter, r *http.Request) {
			l := list(r)
			if l == nil {
				problem(w, http.StatusNotFound, "none")
				return
			}
			b := decode[hapi.CreateWebhook](r)
			h := hapi.Webhook{Id: uuid.New(), Url: b.Url, Events: b.Events, Active: b.Active == nil || *b.Active,
				Format: hapi.WebhookHagane}
			if b.Format != nil {
				h.Format = *b.Format
			}
			*l = append(*l, h)
			writeJSON(w, http.StatusCreated, h)
		})
		mux.HandleFunc("PATCH "+prefix+"/hooks/{id}", func(w http.ResponseWriter, r *http.Request) {
			l := list(r)
			i := slices.IndexFunc(*l, func(h hapi.Webhook) bool { return h.Id.String() == r.PathValue("id") })
			if i < 0 {
				problem(w, http.StatusNotFound, "no hook")
				return
			}
			b := decode[hapi.UpdateWebhook](r)
			h := &(*l)[i]
			if b.Url != nil {
				h.Url = *b.Url
			}
			if b.Events != nil {
				h.Events = *b.Events
			}
			if b.Active != nil {
				h.Active = *b.Active
			}
			if b.Format != nil {
				h.Format = *b.Format
			}
			writeJSON(w, http.StatusOK, h)
		})
		mux.HandleFunc("DELETE "+prefix+"/hooks/{id}", func(w http.ResponseWriter, r *http.Request) {
			l := list(r)
			n := len(*l)
			*l = slices.DeleteFunc(*l, func(h hapi.Webhook) bool { return h.Id.String() == r.PathValue("id") })
			if len(*l) == n {
				problem(w, http.StatusNotFound, "no hook")
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
	}
	hooks(p+"/orgs/{org}", func(r *http.Request) *[]hapi.Webhook {
		if f.orgs[r.PathValue("org")] == nil {
			return nil
		}
		if f.orgHooks[r.PathValue("org")] == nil {
			f.orgHooks[r.PathValue("org")] = &[]hapi.Webhook{}
		}
		return f.orgHooks[r.PathValue("org")]
	})

	mux.HandleFunc("POST "+p+"/orgs/{org}/repos", func(w http.ResponseWriter, r *http.Request) {
		o := org(w, r)
		if o == nil {
			return
		}
		b := decode[hapi.CreateRepository](r)
		full := o.Login + "/" + b.Name
		if f.repos[full] != nil {
			problem(w, http.StatusConflict, "taken")
			return
		}
		rp := hapi.Repository{Id: uuid.New(), Name: b.Name, FullName: full, Description: b.Description,
			DefaultBranch: "main", Visibility: hapi.Public, Owner: hapi.OwnerRef{Login: o.Login, Kind: "org"}, Topics: &[]string{}}
		if b.DefaultBranch != nil {
			rp.DefaultBranch = *b.DefaultBranch
		}
		if b.Visibility != nil {
			rp.Visibility = *b.Visibility
		}
		f.repos[full] = &fakeRepo{repo: rp, collabs: map[string]string{}, secrets: map[string]string{}, vars: map[string]string{}}
		writeJSON(w, http.StatusCreated, rp)
	})
	const rp = p + "/repos/{owner}/{repo}"
	repo := func(w http.ResponseWriter, r *http.Request) *fakeRepo {
		x := f.repos[r.PathValue("owner")+"/"+r.PathValue("repo")]
		if x == nil {
			problem(w, http.StatusNotFound, "no repo")
		}
		return x
	}
	mux.HandleFunc("GET "+rp, func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			writeJSON(w, http.StatusOK, x.repo)
		}
	})
	mux.HandleFunc("PATCH "+rp, func(w http.ResponseWriter, r *http.Request) {
		x := repo(w, r)
		if x == nil {
			return
		}
		b := decode[hapi.UpdateRepository](r)
		if b.Description != nil {
			x.repo.Description = b.Description
		}
		if b.Visibility != nil {
			x.repo.Visibility = *b.Visibility
		}
		if b.DefaultBranch != nil {
			x.repo.DefaultBranch = *b.DefaultBranch
		}
		if b.IsTemplate != nil {
			x.repo.IsTemplate = *b.IsTemplate
		}
		if b.Archived != nil {
			x.repo.Archived = *b.Archived
		}
		writeJSON(w, http.StatusOK, x.repo)
	})
	mux.HandleFunc("DELETE "+rp, func(w http.ResponseWriter, r *http.Request) {
		if repo(w, r) != nil {
			delete(f.repos, r.PathValue("owner")+"/"+r.PathValue("repo"))
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("PUT "+rp+"/topics", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			t := decode[hapi.Topics](r).Topics
			x.repo.Topics = &t
			writeJSON(w, http.StatusOK, hapi.Topics{Topics: t})
		}
	})
	mux.HandleFunc("GET "+rp+"/collaborators", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			out := make([]hapi.Collaborator, 0, len(x.collabs))
			for l, role := range x.collabs {
				out = append(out, hapi.Collaborator{Login: l, Role: role, Kind: hapi.CollaboratorKindUser, Active: true})
			}
			writeJSON(w, http.StatusOK, page(out))
		}
	})
	mux.HandleFunc("PUT "+rp+"/collaborators/{login}", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			x.collabs[r.PathValue("login")] = decode[hapi.SetCollaborator](r).Role
			writeJSON(w, http.StatusOK, map[string]string{})
		}
	})
	mux.HandleFunc("DELETE "+rp+"/collaborators/{login}", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			delete(x.collabs, r.PathValue("login"))
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("GET "+rp+"/deploy-keys", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			writeJSON(w, http.StatusOK, map[string]any{fieldItems: orNil(x.keys)})
		}
	})
	mux.HandleFunc("POST "+rp+"/deploy-keys", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			b := decode[hapi.AddDeployKey](r)
			k := hapi.DeployKey{Id: uuid.New(), Title: b.Title, PublicKey: b.Key, Write: b.Write != nil && *b.Write}
			x.keys = append(x.keys, k)
			writeJSON(w, http.StatusCreated, k)
		}
	})
	mux.HandleFunc("DELETE "+rp+"/deploy-keys/{id}", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			x.keys = slices.DeleteFunc(x.keys, func(k hapi.DeployKey) bool { return k.Id.String() == r.PathValue("id") })
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("GET "+rp+"/labels", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			writeJSON(w, http.StatusOK, page(x.labels))
		}
	})
	mux.HandleFunc("POST "+rp+"/labels", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			b := decode[hapi.CreateLabel](r)
			l := hapi.Label{Id: uuid.New(), Name: b.Name, Color: b.Color, Description: derefString(b.Description),
				Exclusive: b.Exclusive != nil && *b.Exclusive}
			x.labels = append(x.labels, l)
			writeJSON(w, http.StatusCreated, l)
		}
	})
	mux.HandleFunc("PATCH "+rp+"/labels/{id}", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			i := slices.IndexFunc(x.labels, func(l hapi.Label) bool { return l.Id.String() == r.PathValue("id") })
			b := decode[hapi.UpdateLabel](r)
			if b.Color != nil {
				x.labels[i].Color = *b.Color
			}
			if b.Description != nil {
				x.labels[i].Description = *b.Description
			}
			writeJSON(w, http.StatusOK, x.labels[i])
		}
	})
	mux.HandleFunc("DELETE "+rp+"/labels/{id}", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			x.labels = slices.DeleteFunc(x.labels, func(l hapi.Label) bool { return l.Id.String() == r.PathValue("id") })
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("GET "+rp+"/rulesets", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			writeJSON(w, http.StatusOK, page(x.rulesets))
		}
	})
	mux.HandleFunc("POST "+rp+"/rulesets", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			b := decode[hapi.CreateRuleset](r)
			rs := hapi.Ruleset{Id: uuid.New(), Name: b.Name, Level: hapi.RulesetLevelRepo, Conditions: b.Conditions, Rules: b.Rules,
				Enforcement: hapi.RulesetEnforcementActive, Target: hapi.RulesetTargetBranch}
			if b.Enforcement != nil {
				rs.Enforcement = *b.Enforcement
			}
			if b.Target != nil {
				rs.Target = *b.Target
			}
			if b.BypassActors != nil {
				rs.BypassActors = *b.BypassActors
			}
			x.rulesets = append(x.rulesets, rs)
			writeJSON(w, http.StatusCreated, rs)
		}
	})
	mux.HandleFunc("PATCH "+rp+"/rulesets/{id}", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			i := slices.IndexFunc(x.rulesets, func(rs hapi.Ruleset) bool { return rs.Id.String() == r.PathValue("id") })
			if b := decode[hapi.UpdateRuleset](r); b.Rules != nil {
				x.rulesets[i].Rules = *b.Rules
			}
			writeJSON(w, http.StatusOK, x.rulesets[i])
		}
	})
	mux.HandleFunc("DELETE "+rp+"/rulesets/{id}", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			x.rulesets = slices.DeleteFunc(x.rulesets, func(rs hapi.Ruleset) bool { return rs.Id.String() == r.PathValue("id") })
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("GET "+rp+"/mirrors", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			writeJSON(w, http.StatusOK, map[string]any{fieldItems: orNil(x.mirrors)})
		}
	})
	mux.HandleFunc("POST "+rp+"/mirrors", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			b := decode[hapi.CreateRepoMirror](r)
			m := hapi.RepoMirror{Id: uuid.New(), Url: b.Url, Direction: hapi.RepoMirrorDirection(b.Direction), Enabled: true}
			x.mirrors = append(x.mirrors, m)
			writeJSON(w, http.StatusCreated, m)
		}
	})
	mux.HandleFunc("DELETE "+rp+"/mirrors/{id}", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			x.mirrors = slices.DeleteFunc(x.mirrors, func(m hapi.RepoMirror) bool { return m.Id.String() == r.PathValue("id") })
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("PUT "+rp+"/actions/secrets/{name}", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			x.secrets[r.PathValue("name")] = decode[hapi.PutActionsSecret](r).Value
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("DELETE "+rp+"/actions/secrets/{name}", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			delete(x.secrets, r.PathValue("name"))
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("GET "+rp+"/actions/variables", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			out := make([]hapi.ActionsVariable, 0, len(x.vars))
			for n, v := range x.vars {
				out = append(out, hapi.ActionsVariable{Name: n, Value: v})
			}
			writeJSON(w, http.StatusOK, map[string]any{fieldItems: orNil(out)})
		}
	})
	mux.HandleFunc("PUT "+rp+"/actions/variables/{name}", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			_, had := x.vars[r.PathValue("name")]
			x.vars[r.PathValue("name")] = decode[hapi.PutActionsVariable](r).Value
			if had {
				w.WriteHeader(http.StatusNoContent)
			} else {
				w.WriteHeader(http.StatusCreated)
			}
		}
	})
	mux.HandleFunc("DELETE "+rp+"/actions/variables/{name}", func(w http.ResponseWriter, r *http.Request) {
		if x := repo(w, r); x != nil {
			delete(x.vars, r.PathValue("name"))
			w.WriteHeader(http.StatusNoContent)
		}
	})
	f.enterpriseRoutes(mux)
	f.orgBotRoutes(mux)
	hooks(rp, func(r *http.Request) *[]hapi.Webhook {
		x := f.repos[r.PathValue("owner")+"/"+r.PathValue("repo")]
		if x == nil {
			return nil
		}
		return &x.hooks
	})
}

func orNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

//nolint:gocyclo // one handler per route
func (f *fakeHaganeAPI) enterpriseRoutes(mux *http.ServeMux) {
	const e = "/api/v1/enterprises/{e}"
	mux.HandleFunc("GET /api/v1/users/{login}", func(w http.ResponseWriter, r *http.Request) {
		login := r.PathValue("login")
		switch {
		case f.people[login]:
			writeJSON(w, http.StatusOK, hapi.UserProfile{Login: login, Kind: "user"})
		case f.bots[login] != nil:
			writeJSON(w, http.StatusOK, hapi.UserProfile{Login: login, Kind: "bot"})
		default:
			problem(w, http.StatusNotFound, "no user")
		}
	})
	mux.HandleFunc("POST "+e+"/local-accounts", func(w http.ResponseWriter, r *http.Request) {
		b := decode[hapi.InviteLocalAccount](r)
		// No passkey_required: the operator's token is a service
		// account, which may invite a non-owner under that policy.
		switch {
		case f.localPolicy == string(hapi.LocalAccountsOff):
			problemCoded(w, http.StatusConflict, "local_accounts_off", "Local accounts are off in this enterprise: turn them on first.")
		case f.localPolicy == string(hapi.LocalAccountsOwners):
			problemCoded(w, http.StatusConflict, "owners_only", "Local accounts are for the enterprise's owners only.")
		case f.people[b.Login] || f.bots[b.Login] != nil || f.orgs[b.Login] != nil:
			problemCoded(w, http.StatusConflict, "taken", "The name "+b.Login+" is taken by a user, bot, agent or org.")
		default:
			inv := &fakeInvite{LocalInvitation: hapi.LocalInvitation{Login: b.Login,
				Url:       "https://hg.example.com/login?provider=local#invitation=" + uuid.NewString(),
				ExpiresAt: f.now().Add(7 * 24 * time.Hour), Mailed: derefString(b.Email) != ""},
				ID: uuid.New(), CreatedAt: f.now()}
			f.invites[b.Login] = inv // replacing any open one
			writeJSON(w, http.StatusCreated, inv.LocalInvitation)
		}
	})
	mux.HandleFunc("GET "+e+"/local-accounts/{login}", func(w http.ResponseWriter, r *http.Request) {
		login := r.PathValue("login")
		st := hapi.LocalAccountState{Login: login}
		if inv := f.invites[login]; inv != nil {
			st.State = hapi.LocalAccountInvited
			st.Invitation = &hapi.OpenLocalInvitation{Id: inv.ID, Login: login, CreatedAt: inv.CreatedAt, CreatedBy: "hagane",
				ExpiresAt: inv.ExpiresAt, Expired: !f.now().Before(inv.ExpiresAt)}
		}
		if f.people[login] {
			st.State = hapi.LocalAccountEnrolled
			status := hapi.LocalAccountStatus("active")
			if f.disabled[login] {
				st.State, status = hapi.LocalAccountStateDisabled, "disabled"
			}
			st.Account = &hapi.LocalAccount{Login: login, Status: status}
		}
		if st.State == "" {
			problem(w, http.StatusNotFound, "The enterprise has no local account or open invitation "+login+".")
			return
		}
		writeJSON(w, http.StatusOK, st)
	})
	mux.HandleFunc("POST "+e+"/local-accounts/{login}/disable", func(w http.ResponseWriter, r *http.Request) {
		login := r.PathValue("login")
		switch {
		case f.passkeyRequired:
			problemCoded(w, http.StatusForbidden, "passkey_required",
				"The enterprise requires a passkey for this, so it can't be done with a token: do it in the browser.")
		case !f.people[login]:
			problem(w, http.StatusNotFound, "no local account "+login)
		default:
			f.disabled[login] = true
			delete(f.invites, login)
			writeJSON(w, http.StatusOK, hapi.LocalAccount{Login: login, Status: "disabled"})
		}
	})
	mux.HandleFunc("DELETE "+e+"/local-invitations/{id}", func(w http.ResponseWriter, r *http.Request) {
		for login, inv := range f.invites {
			if inv.ID.String() == r.PathValue("id") {
				delete(f.invites, login)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		problem(w, http.StatusNotFound, "No open invitation has that id: it was used or replaced, or never was.")
	})
	mux.HandleFunc("GET "+e+"/bots/{login}", func(w http.ResponseWriter, r *http.Request) {
		if b := f.bots[r.PathValue("login")]; b != nil {
			writeJSON(w, http.StatusOK, b)
		} else {
			problem(w, http.StatusNotFound, "no bot")
		}
	})
	mux.HandleFunc("POST "+e+"/bots", func(w http.ResponseWriter, r *http.Request) {
		b := decode[hapi.CreateBot](r)
		bot := &hapi.Bot{Login: b.Login, DisplayName: derefString(b.DisplayName)}
		f.bots[b.Login] = bot
		writeJSON(w, http.StatusCreated, bot)
	})
	mux.HandleFunc("PATCH "+e+"/bots/{login}", func(w http.ResponseWriter, r *http.Request) {
		b := f.bots[r.PathValue("login")]
		if b == nil {
			problem(w, http.StatusNotFound, "no bot")
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var u hapi.UpdateBot
		_ = json.Unmarshal(raw, &u)
		var scopes struct {
			Scopes *[]string `json:"spiffe_scopes"`
		}
		_ = json.Unmarshal(raw, &scopes)
		if u.SpiffeId != nil && *u.SpiffeId != "" {
			for login, o := range f.bots {
				if login != r.PathValue("login") && o.SpiffeId != nil && *o.SpiffeId == *u.SpiffeId {
					problemCoded(w, http.StatusConflict, "spiffe_id_taken", "Another bot is bound to that SPIFFE ID.")
					return
				}
			}
		}
		if u.DisplayName != nil {
			b.DisplayName = *u.DisplayName
		}
		if u.SpiffeId != nil {
			if *u.SpiffeId == "" {
				b.SpiffeId = nil
			} else {
				id := *u.SpiffeId
				b.SpiffeId = &id
			}
		}
		if scopes.Scopes != nil {
			f.botSpiffeScopes[r.PathValue("login")] = *scopes.Scopes
		}
		writeJSON(w, http.StatusOK, b)
	})
	mux.HandleFunc("DELETE "+e+"/bots/{login}", func(w http.ResponseWriter, r *http.Request) {
		delete(f.bots, r.PathValue("login"))
		delete(f.botTokens, r.PathValue("login"))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET "+e+"/bots/{login}/tokens", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{fieldItems: orNil(f.botTokens[r.PathValue("login")])})
	})
	mux.HandleFunc("POST "+e+"/bots/{login}/tokens", func(w http.ResponseWriter, r *http.Request) {
		b := decode[hapi.CreateWorkloadToken](r)
		t := hapi.WorkloadToken{Id: uuid.New(), Name: derefString(b.Name), CreatedAt: time.Now(),
			Permissions: b.Scopes, Repositories: b.Repositories}
		f.botTokens[r.PathValue("login")] = append(f.botTokens[r.PathValue("login")], t)
		writeJSON(w, http.StatusCreated, hapi.NewWorkloadToken{Id: t.Id, Name: t.Name, Token: "hgbot_" + t.Id.String()})
	})
	mux.HandleFunc("DELETE "+e+"/bots/{login}/tokens/{id}", func(w http.ResponseWriter, r *http.Request) {
		ts := f.botTokens[r.PathValue("login")]
		for i := range ts {
			if ts[i].Id.String() == r.PathValue("id") {
				ts[i].Revoked = true
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	f.trustDomainRoutes(mux, e)
	mux.HandleFunc("POST "+e+"/import-connections", func(w http.ResponseWriter, r *http.Request) {
		b := decode[hapi.CreateImportConnection](r)
		id := uuid.New()
		f.conns[id.String()] = b
		writeJSON(w, http.StatusCreated, hapi.ImportConnection{Id: id, Name: b.Name})
	})
	mux.HandleFunc("DELETE "+e+"/import-connections/{id}", func(w http.ResponseWriter, r *http.Request) {
		delete(f.conns, r.PathValue("id"))
		w.WriteHeader(http.StatusNoContent)
	})
	const o = "/api/v1/orgs/{org}/imports"
	mux.HandleFunc("POST "+o, func(w http.ResponseWriter, r *http.Request) {
		b := decode[hapi.CreateImport](r)
		if _, ok := f.conns[b.ConnectionId.String()]; !ok {
			problem(w, http.StatusNotFound, "no connection")
			return
		}
		var repos []hapi.ImportRepo
		for _, rp := range b.Repos {
			repos = append(repos, hapi.ImportRepo{Id: uuid.New(), Source: rp.Source, Name: derefString(rp.Name),
				State: hapi.ImportRepoStatePlanning})
		}
		imp := &hapi.Import{Id: uuid.New(), State: hapi.ImportStatePlanning, Repos: &repos}
		f.imports[imp.Id.String()] = imp
		writeJSON(w, http.StatusCreated, imp)
	})
	mux.HandleFunc("GET "+o+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		imp := f.imports[r.PathValue("id")]
		if imp == nil {
			problem(w, http.StatusNotFound, "no import")
			return
		}
		// Planning and importing end by themselves, a read later.
		switch imp.State {
		case hapi.ImportStatePlanning:
			imp.State = hapi.ImportStatePlanned
		case hapi.ImportStateImporting:
			imp.State = hapi.ImportStateImported
			for i := range *imp.Repos {
				rp := &(*imp.Repos)[i]
				if rp.Source == f.importFail {
					rp.State, rp.Problem = hapi.ImportRepoStateFailed, "the source is gone"
					continue
				}
				rp.State = hapi.ImportRepoStateImported
				org := r.PathValue("org")
				f.repos[org+"/"+rp.Name] = &fakeRepo{repo: hapi.Repository{Id: uuid.New(), Name: rp.Name, FullName: org + "/" + rp.Name,
					Visibility: hapi.Private, Topics: &[]string{}}, collabs: map[string]string{}, secrets: map[string]string{},
					vars: map[string]string{}}
			}
		}
		writeJSON(w, http.StatusOK, imp)
	})
	step := func(verb string, from, to hapi.ImportState) {
		mux.HandleFunc("POST "+o+"/{id}/"+verb, func(w http.ResponseWriter, r *http.Request) {
			imp := f.imports[r.PathValue("id")]
			if imp == nil || (from != "" && imp.State != from) {
				problem(w, http.StatusConflict, "not now")
				return
			}
			imp.State = to
			writeJSON(w, http.StatusOK, imp)
		})
	}
	step("start", hapi.ImportStatePlanned, hapi.ImportStateImporting)
	step("finish", hapi.ImportStateImported, hapi.ImportStateFinished)
	step("cancel", "", hapi.ImportStateCancelled)
	mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/mirrors/{id}/sync", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
}

// syncMirrors marks every pull mirror synced, with status.
func (f *fakeHaganeAPI) syncMirrors(status hapi.RepoMirrorLastStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.repos {
		for i := range x.mirrors {
			x.mirrors[i].LastStatus = &status
		}
	}
}

// serveSCIM is the part of Hagane's SCIM service the User reconciler
// uses, for the operator's SCIM token.
func (f *fakeHaganeAPI) serveSCIM(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+f.scimToken {
		problem(w, http.StatusUnauthorized, "bad token")
		return
	}
	if r.Method != http.MethodGet {
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	}
	id := strings.TrimPrefix(r.URL.Path, "/scim/v2/Users/")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/scim/v2/Users":
		var out []scimUser
		for _, u := range f.scim {
			if r.URL.Query().Get("filter") == `externalId eq "`+u.ExternalID+`"` {
				out = append(out, *u)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"Resources": orNil(out), "totalResults": len(out)})
	case r.Method == http.MethodPost && r.URL.Path == "/scim/v2/Users":
		u := decode[scimUser](r)
		for _, x := range f.scim {
			if x.ExternalID == u.ExternalID || strings.EqualFold(x.UserName, u.UserName) {
				problem(w, http.StatusConflict, "taken")
				return
			}
		}
		u.ID = uuid.NewString()
		f.scim[u.ID] = &u
		writeJSON(w, http.StatusCreated, u)
	case f.scim[id] == nil:
		problem(w, http.StatusNotFound, "no user")
	case r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, f.scim[id])
	case r.Method == http.MethodPut:
		u := decode[scimUser](r)
		u.ID = id
		f.scim[id] = &u
		writeJSON(w, http.StatusOK, u)
	case r.Method == http.MethodDelete:
		f.scim[id].Active = false
		w.WriteHeader(http.StatusNoContent)
	}
}

// trustDomainRoutes are the enterprise's SPIFFE trust domains, at e.
func (f *fakeHaganeAPI) trustDomainRoutes(mux *http.ServeMux, e string) {
	mux.HandleFunc("GET "+e+"/trust-domains/{td}", func(w http.ResponseWriter, r *http.Request) {
		td := f.trustDomains[r.PathValue("td")]
		if td == nil {
			problem(w, http.StatusNotFound, "not trusted")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{fieldName: r.PathValue("td"), "keys": []any{}, "refresh_error": "",
			"created_at": time.Now()})
	})
	mux.HandleFunc("POST "+e+"/trust-domains", func(w http.ResponseWriter, r *http.Request) {
		b := decode[map[string]any](r)
		name, _ := b[fieldName].(string)
		if f.trustDomains[name] != nil {
			problem(w, http.StatusConflict, "already trusted")
			return
		}
		f.trustDomains[name] = b
		writeJSON(w, http.StatusCreated, map[string]any{fieldName: name, "keys": []any{}, "refresh_error": "", "created_at": time.Now()})
	})
	mux.HandleFunc("PATCH "+e+"/trust-domains/{td}", func(w http.ResponseWriter, r *http.Request) {
		td := f.trustDomains[r.PathValue("td")]
		if td == nil {
			problem(w, http.StatusNotFound, "not trusted")
			return
		}
		maps.Copy(td, decode[map[string]any](r))
		writeJSON(w, http.StatusOK, map[string]any{fieldName: r.PathValue("td"), "keys": []any{}, "refresh_error": "", "created_at": time.Now()})
	})
	mux.HandleFunc("DELETE "+e+"/trust-domains/{td}", func(w http.ResponseWriter, r *http.Request) {
		delete(f.trustDomains, r.PathValue("td"))
		w.WriteHeader(http.StatusNoContent)
	})
}

// orgBotRoutes are an org's bots, and giving one an org role.
func (f *fakeHaganeAPI) orgBotRoutes(mux *http.ServeMux) {
	const o = "/api/v1/orgs/{org}"
	key := func(r *http.Request) string { return r.PathValue("org") + "/" + r.PathValue("login") }
	bot := func(b map[string]any) map[string]any {
		out := map[string]any{fieldLogin: b[fieldLogin], "display_name": b["display_name"], "description": b["description"],
			"spiffe_id": b["spiffe_id"], "created_at": time.Now()}
		if sc, ok := b["spiffe_scopes"].([]any); ok && len(sc) > 0 {
			perms := make([]string, 0, len(sc))
			for _, s := range sc {
				perms = append(perms, strings.ReplaceAll(s.(string), ":", ".")+".write")
			}
			out["spiffe_permissions"] = perms
		}
		return out
	}
	mux.HandleFunc("GET "+o+"/bots/{login}", func(w http.ResponseWriter, r *http.Request) {
		b := f.orgBots[key(r)]
		if b == nil {
			problem(w, http.StatusNotFound, "no bot")
			return
		}
		writeJSON(w, http.StatusOK, bot(b))
	})
	mux.HandleFunc("POST "+o+"/bots", func(w http.ResponseWriter, r *http.Request) {
		b := decode[map[string]any](r)
		k := r.PathValue("org") + "/" + b[fieldLogin].(string)
		if f.orgBots[k] != nil {
			problem(w, http.StatusConflict, "taken")
			return
		}
		f.orgBots[k] = b
		writeJSON(w, http.StatusCreated, bot(b))
	})
	mux.HandleFunc("PATCH "+o+"/bots/{login}", func(w http.ResponseWriter, r *http.Request) {
		b := f.orgBots[key(r)]
		if b == nil {
			problem(w, http.StatusNotFound, "no bot")
			return
		}
		maps.Copy(b, decode[map[string]any](r))
		writeJSON(w, http.StatusOK, bot(b))
	})
	mux.HandleFunc("DELETE "+o+"/bots/{login}", func(w http.ResponseWriter, r *http.Request) {
		if f.orgBots[key(r)] == nil {
			problem(w, http.StatusNotFound, "no bot")
			return
		}
		delete(f.orgBots, key(r))
		delete(f.orgRoles, key(r))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT "+o+"/members/{login}", func(w http.ResponseWriter, r *http.Request) {
		m := decode[hapi.SetOrgMember](r)
		role := "member"
		if m.Role != nil {
			role = *m.Role
		}
		f.orgRoles[key(r)] = role
		writeJSON(w, http.StatusOK, map[string]any{fieldLogin: r.PathValue(fieldLogin), "role": role})
	})
}

// oauthAppRoutes are the enterprise's OAuth apps.
func (f *fakeHaganeAPI) oauthAppRoutes(mux *http.ServeMux, p string) {
	apps := p + "/enterprises/{e}/oauth-apps"
	mux.HandleFunc("GET "+apps, func(w http.ResponseWriter, _ *http.Request) {
		out := make([]hapi.OAuthApp, 0, len(f.oauthApps))
		for _, id := range slices.Sorted(maps.Keys(f.oauthApps)) {
			out = append(out, *f.oauthApps[id])
		}
		writeJSON(w, http.StatusOK, page(out))
	})
	mux.HandleFunc("POST "+apps, func(w http.ResponseWriter, r *http.Request) {
		b := decode[hapi.CreateOAuthApp](r)
		if b.Name == "" || len(b.RedirectUris) == 0 {
			problem(w, http.StatusBadRequest, "name and redirect_uris are required")
			return
		}
		now := f.now()
		a := &hapi.OAuthApp{ClientId: uuid.NewString(), Name: b.Name, RedirectUris: b.RedirectUris,
			Confidential: b.Confidential == nil || *b.Confidential, Trusted: b.Trusted != nil && *b.Trusted,
			CreatedAt: now, UpdatedAt: now}
		made := hapi.OAuthAppCreated{ClientId: a.ClientId, Name: a.Name, RedirectUris: a.RedirectUris,
			Confidential: a.Confidential, Trusted: a.Trusted, CreatedAt: now, UpdatedAt: now}
		if a.Confidential {
			sec := "hgoa_" + uuid.NewString()
			f.oauthSecrets[a.ClientId] = sec
			a.SecretCreatedAt, made.SecretCreatedAt, made.ClientSecret = &now, &now, &sec
		}
		f.oauthApps[a.ClientId] = a
		writeJSON(w, http.StatusCreated, made)
	})
	app := func(w http.ResponseWriter, r *http.Request) *hapi.OAuthApp {
		a := f.oauthApps[r.PathValue("id")]
		if a == nil {
			problem(w, http.StatusNotFound, "no OAuth app")
		}
		return a
	}
	mux.HandleFunc("GET "+apps+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		if a := app(w, r); a != nil {
			writeJSON(w, http.StatusOK, a)
		}
	})
	mux.HandleFunc("PATCH "+apps+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		a := app(w, r)
		if a == nil {
			return
		}
		b := decode[hapi.UpdateOAuthApp](r)
		if b.Name != nil {
			a.Name = *b.Name
		}
		if b.RedirectUris != nil {
			a.RedirectUris = *b.RedirectUris
		}
		if b.Trusted != nil {
			a.Trusted = *b.Trusted
		}
		a.UpdatedAt = f.now()
		writeJSON(w, http.StatusOK, a)
	})
	mux.HandleFunc("DELETE "+apps+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		if a := app(w, r); a != nil {
			delete(f.oauthApps, a.ClientId)
			delete(f.oauthSecrets, a.ClientId)
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("POST "+apps+"/{id}/secret", func(w http.ResponseWriter, r *http.Request) {
		a := app(w, r)
		if a == nil {
			return
		}
		if !a.Confidential {
			problem(w, http.StatusBadRequest, "a public app has no secret")
			return
		}
		now := f.now()
		sec := "hgoa_" + uuid.NewString()
		f.oauthSecrets[a.ClientId], a.SecretCreatedAt = sec, &now
		writeJSON(w, http.StatusOK, hapi.OAuthAppSecret{ClientId: a.ClientId, ClientSecret: sec, SecretCreatedAt: now})
	})
}
