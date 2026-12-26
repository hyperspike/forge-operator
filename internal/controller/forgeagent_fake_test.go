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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Strings the ForgeAgent tests share.
const (
	faAgent    = "agent"
	faLaptop   = "laptop"
	faShared   = "shared"
	faOther    = "other"
	faForgeURL = "https://git.example.com"
	faTeam     = "team"
	faRepoKey  = "repo"
	faLogin    = "login"
	faType     = "type"
	faName     = "name"
	faMessage  = "message"
	faForge    = "forge"
)

// fakeAgentForge is the part of a forge's API a ForgeAgent uses, with
// state, so a reconcile sees what the one before did. forgejo answers as
// Forgejo does: its version, and runners listed bare with their scope.
type fakeAgentForge struct {
	*httptest.Server
	mu      sync.Mutex
	forgejo bool
	repos   map[string]*fakeAgentRepo
	// orgRunners are each org's runners; instanceRunners the forge's own.
	orgRunners      map[string][]fakeAgentRunner
	instanceRunners []fakeAgentRunner
	// failRunners makes the runner lists fail, as with an org owner's
	// token.
	failRunners  bool
	failDispatch bool
	dispatches   []map[string]any
	nextID       int64
}

type fakeAgentRunner struct {
	name   string
	labels []string
}

type fakeAgentRepo struct {
	full          string
	fork          bool
	parent        string
	hasActions    bool
	defaultBranch string
	branches      map[string]bool
	files         map[string]string
	hooks         map[int64]map[string]any
	collaborators map[string]string
	issues        []fakeAgentIssue
	// pullsFrom are the repositories open PRs come from.
	pullsFrom []string
}

type fakeAgentIssue struct {
	number int64
	labels []string
	pull   bool
}

func newFakeAgentForge(forgejo bool) *fakeAgentForge {
	f := &fakeAgentForge{forgejo: forgejo, repos: map[string]*fakeAgentRepo{}, orgRunners: map[string][]fakeAgentRunner{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// addRepo adds owner/name, with Actions on.
func (f *fakeAgentForge) addRepo(full string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addRepoLocked(full)
}

func (f *fakeAgentForge) addRepoLocked(full string) *fakeAgentRepo {
	r := &fakeAgentRepo{full: full, hasActions: true, defaultBranch: forgeAgentHomeBranch,
		branches: map[string]bool{forgeAgentHomeBranch: true}, files: map[string]string{},
		hooks: map[int64]map[string]any{}, collaborators: map[string]string{}}
	f.repos[strings.ToLower(full)] = r
	return r
}

// repo returns a copy of owner/name, or nil.
func (f *fakeAgentForge) repo(full string) *fakeAgentRepo {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.repos[strings.ToLower(full)]
	if !ok {
		return nil
	}
	out := *r
	out.branches = maps.Clone(r.branches)
	out.collaborators = maps.Clone(r.collaborators)
	return &out
}

func (f *fakeAgentForge) update(fn func(f *fakeAgentForge)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeAgentForge) dispatched() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.dispatches)
}

func (f *fakeAgentForge) runnersJSON(runners []fakeAgentRunner, ownerID int64) any {
	out := make([]map[string]any, 0, len(runners))
	for i, r := range runners {
		m := map[string]any{"id": i + 1, faName: r.name}
		if f.forgejo {
			m["labels"] = r.labels
			m["owner_id"], m["repo_id"] = ownerID, 0
		} else {
			var labels []map[string]any
			for _, l := range r.labels {
				labels = append(labels, map[string]any{"id": 0, faName: l, faType: "custom"})
			}
			m["labels"] = labels
		}
		out = append(out, m)
	}
	if f.forgejo {
		return out
	}
	return map[string]any{"runners": out, "total_count": len(out)}
}

//nolint:gocyclo // a fake forge's router
func (f *fakeAgentForge) serve(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if body != nil {
			_ = json.NewEncoder(w).Encode(body)
		}
	}
	notFound := func() { reply(http.StatusNotFound, map[string]string{faMessage: "not found"}) }
	var in map[string]any
	_ = json.NewDecoder(req.Body).Decode(&in)
	path, m := req.URL.Path, req.Method

	switch {
	case path == "/api/v1/version":
		v := "1.24.0"
		if f.forgejo {
			v = "11.0.0+gitea-1.22.0"
		}
		reply(http.StatusOK, map[string]string{"version": v})
		return
	case path == "/api/v1/user":
		reply(http.StatusOK, map[string]string{faLogin: "root"})
		return
	case path == "/api/v1/admin/actions/runners":
		if f.failRunners {
			reply(http.StatusForbidden, map[string]string{faMessage: "forbidden"})
			return
		}
		all := slices.Clone(f.instanceRunners)
		if !f.forgejo {
			// Gitea's admin list has every runner.
			for _, rs := range f.orgRunners {
				all = append(all, rs...)
			}
			reply(http.StatusOK, f.runnersJSON(all, 0))
			return
		}
		reply(http.StatusOK, f.runnersJSON(all, 0))
		return
	case strings.HasPrefix(path, "/api/v1/orgs/") && strings.HasSuffix(path, "/actions/runners"):
		if f.failRunners {
			reply(http.StatusForbidden, map[string]string{faMessage: "forbidden"})
			return
		}
		org := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/orgs/"), "/actions/runners")
		reply(http.StatusOK, f.runnersJSON(f.orgRunners[org], 7))
		return
	case !strings.HasPrefix(path, "/api/v1/repos/"):
		notFound()
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(path, "/api/v1/repos/"), "/", 3)
	if len(parts) < 2 {
		notFound()
		return
	}
	full, rest := parts[0]+"/"+parts[1], ""
	if len(parts) == 3 {
		rest = parts[2]
	}
	repo := f.repos[strings.ToLower(full)]
	if repo == nil {
		notFound()
		return
	}
	repoJSON := func(r *fakeAgentRepo) map[string]any {
		out := map[string]any{"full_name": r.full, "fork": r.fork, "has_actions": r.hasActions, "default_branch": r.defaultBranch}
		if r.parent != "" {
			out["parent"] = map[string]string{"full_name": r.parent}
		}
		return out
	}
	switch {
	case rest == "" && m == http.MethodGet:
		reply(http.StatusOK, repoJSON(repo))
	case rest == "" && m == http.MethodPatch:
		if v, ok := in["has_actions"].(bool); ok {
			repo.hasActions = v
		}
		reply(http.StatusOK, repoJSON(repo))
	case rest == "" && m == http.MethodDelete:
		delete(f.repos, strings.ToLower(full))
		reply(http.StatusNoContent, nil)
	case rest == "forks" && m == http.MethodPost:
		name := fmt.Sprint(in["organization"]) + "/" + fmt.Sprint(in[faName])
		if f.repos[strings.ToLower(name)] != nil {
			reply(http.StatusConflict, map[string]string{faMessage: "exists"})
			return
		}
		fork := f.addRepoLocked(name)
		fork.fork, fork.parent, fork.defaultBranch = true, repo.full, repo.defaultBranch
		// A fork copies the repository's branches; Actions stays on.
		fork.branches = maps.Clone(repo.branches)
		reply(http.StatusAccepted, repoJSON(fork))
	case strings.HasPrefix(rest, "collaborators/"):
		user, perm := strings.TrimPrefix(rest, "collaborators/"), false
		user, perm = strings.CutSuffix(user, "/permission")
		switch {
		case perm:
			p, ok := repo.collaborators[user]
			if !ok {
				notFound()
				return
			}
			reply(http.StatusOK, map[string]string{"permission": p})
		case m == http.MethodPut:
			repo.collaborators[user] = fmt.Sprint(in["permission"])
			reply(http.StatusNoContent, nil)
		case m == http.MethodDelete:
			delete(repo.collaborators, user)
			reply(http.StatusNoContent, nil)
		}
	case strings.HasPrefix(rest, "contents/"):
		file := strings.TrimPrefix(rest, "contents/")
		switch m {
		case http.MethodGet:
			c, ok := repo.files[file]
			if !ok {
				notFound()
				return
			}
			reply(http.StatusOK, map[string]string{"sha": gitBlobSHA(c)})
		case http.MethodPost, http.MethodPut:
			_, exists := repo.files[file]
			if exists != (m == http.MethodPut) {
				reply(http.StatusUnprocessableEntity, map[string]string{faMessage: "wrong method"})
				return
			}
			b, _ := base64.StdEncoding.DecodeString(fmt.Sprint(in["content"]))
			repo.files[file] = string(b)
			reply(http.StatusCreated, map[string]any{})
		}
	case rest == "branches" && m == http.MethodPost:
		name := fmt.Sprint(in["new_branch_name"])
		if repo.branches[name] {
			reply(http.StatusConflict, map[string]string{faMessage: "exists"})
			return
		}
		repo.branches[name] = true
		reply(http.StatusCreated, map[string]string{faName: name})
	case strings.HasPrefix(rest, "branches/"):
		name := strings.TrimPrefix(rest, "branches/")
		if !repo.branches[name] {
			notFound()
			return
		}
		if m == http.MethodDelete {
			delete(repo.branches, name)
			reply(http.StatusNoContent, nil)
			return
		}
		reply(http.StatusOK, map[string]string{faName: name})
	case rest == "actions/workflows/"+forgeAgentWorkflowFile+"/dispatches" && m == http.MethodPost:
		if f.failDispatch || repo.files[forgeAgentWorkflowPath] == "" {
			reply(http.StatusInternalServerError, map[string]string{faMessage: "no workflow"})
			return
		}
		f.dispatches = append(f.dispatches, in)
		reply(http.StatusNoContent, nil)
	case rest == "issues" && m == http.MethodGet:
		label := req.URL.Query().Get("labels")
		page, _ := strconv.Atoi(req.URL.Query().Get("page"))
		var out []map[string]any
		if page <= 1 {
			for _, i := range repo.issues {
				if slices.Contains(i.labels, label) {
					o := map[string]any{"number": i.number}
					if i.pull {
						o["pull_request"] = map[string]any{"merged": false}
					}
					out = append(out, o)
				}
			}
		}
		reply(http.StatusOK, out)
	case rest == "pulls" && m == http.MethodGet:
		out := []map[string]any{}
		for _, from := range repo.pullsFrom {
			out = append(out, map[string]any{"head": map[string]any{faRepoKey: map[string]string{"full_name": from}}})
		}
		reply(http.StatusOK, out)
	case rest == "hooks" && m == http.MethodGet:
		out := []map[string]any{}
		for id, h := range repo.hooks {
			out = append(out, map[string]any{"id": id, "config": h["config"]})
		}
		reply(http.StatusOK, out)
	case rest == "hooks" && m == http.MethodPost:
		f.nextID++
		repo.hooks[f.nextID] = in
		reply(http.StatusCreated, map[string]any{"id": f.nextID})
	case strings.HasPrefix(rest, "hooks/") && m == http.MethodDelete:
		id, _ := strconv.ParseInt(strings.TrimPrefix(rest, "hooks/"), 10, 64)
		if _, ok := repo.hooks[id]; !ok {
			notFound()
			return
		}
		delete(repo.hooks, id)
		reply(http.StatusNoContent, nil)
	default:
		notFound()
	}
}
