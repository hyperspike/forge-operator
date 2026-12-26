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

package e2e

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The agent setup of docs/gitea/agents.md, scaled down: a bot, an agent
// org whose home repository runs the agent on an agent Runner, and a main
// org whose repository the agent works on, served by an ordinary Runner.
const (
	agentBot    = "e2e-bot"
	agentOrg    = "e2e-agent"
	agentHome   = "agent"
	mainOrg     = "e2e-main"
	mainRepo    = "api"
	agentRunner = "agent"
	// shortRunner is an agent Runner with the shortest deadline, whose job
	// runs past it.
	shortRunner   = "agent-short"
	shortMaxMins  = 2
	overrunFlow   = "overrun.yml"
	ciRunner      = "ci"
	agentMaxMins  = 10
	gatewayPort   = 4000
	decoyPort     = 8080
	agentWorkflow = "agent.yml"
)

// agnhost answers HTTP on any port, for the stand-in gateway and the decoy.
// It is published for amd64 and arm64.
const agnhost = "registry.k8s.io/e2e-test-images/agnhost:2.53"

// agentJobImage is the job pods' image: it needs bash, git, curl and jq.
// E2E_AGENT_IMAGE overrides it.
func agentJobImage() string {
	if img := os.Getenv("E2E_AGENT_IMAGE"); img != "" {
		return img
	}
	return "ghcr.io/catthehacker/ubuntu:act-24.04"
}

// netexec is a Deployment and Service of agnhost answering HTTP on port.
func netexec(name string, port int) string {
	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[1]s
spec:
  selector:
    matchLabels: {app: %[1]s}
  template:
    metadata:
      labels: {app: %[1]s}
    spec:
      containers:
      - name: netexec
        image: %[2]s
        args: [netexec, --http-port=%[3]d]
        ports:
        - containerPort: %[3]d
---
apiVersion: v1
kind: Service
metadata:
  name: %[1]s
spec:
  selector: {app: %[1]s}
  ports:
  - port: %[3]d
    targetPort: %[3]d
`, name, agnhost, port)
}

// agentResources are the bot, both orgs, both repositories and both
// Runners. The home repository's branch protection comes later
// (homeProtection), once the workflow is on main.
func agentResources(ns, gatewayNS string, forgejo bool) string {
	// On Forgejo, Kubernetes-backend agent runners need mode: Persistent
	// (docs/resources/runners.md).
	mode := "Ephemeral"
	if forgejo {
		mode = "Persistent"
	}
	runtimeClass := ""
	if rc := os.Getenv("E2E_RUNTIME_CLASS"); rc != "" {
		runtimeClass = "\n    runtimeClassName: " + rc
	}
	return fmt.Sprintf(`apiVersion: hyperspike.io/v1
kind: User
metadata:
  name: %[1]s
spec:
  instance: {name: %[2]s}
  bot: true
  email: %[1]s@noreply.e2e.local
  tokens:
  - name: agent
    scopes: ["write:repository", "read:issue"]
---
apiVersion: hyperspike.io/v1
kind: Org
metadata:
  name: %[3]s
spec:
  instance: {name: %[2]s}
  visibility: private
---
apiVersion: hyperspike.io/v1
kind: Org
metadata:
  name: %[4]s
spec:
  instance: {name: %[2]s}
---
apiVersion: hyperspike.io/v1
kind: Repo
metadata:
  name: %[3]s-home
spec:
  name: %[5]s
  org: {name: %[3]s}
  private: true
  auto_init: true
  default_branch: main
  settings:
    hasActions: true
  actions:
    secrets:
    - name: BOT_TOKEN
      secretKeyRef: {name: %[1]s-agent-token, key: token}
    variables:
    - name: BOT
      value: %[1]s
    - name: AGENT_REPOS
      value: %[4]s/%[6]s
    # The forge's Service, not ROOT_URL: the e2e Forge has no ingress, so
    # its ROOT_URL doesn't resolve. Reaching ROOT_URL through an ingress
    # from a job is a Phase 0 spike of #857.
    - name: FORGE
      value: http://%[2]s.%[7]s.svc
    - name: DECOY
      value: http://decoy.%[7]s.svc:%[8]d
---
apiVersion: hyperspike.io/v1
kind: Repo
metadata:
  name: %[4]s-%[6]s
spec:
  name: %[6]s
  org: {name: %[4]s}
  private: true
  auto_init: true
  default_branch: main
  settings:
    hasActions: true
  collaborators:
  - user: %[1]s
    permission: read
  labels:
  - name: agent
    color: "#5319e7"
    description: Ask the agent to work on this issue
---
apiVersion: hyperspike.io/v1
kind: Runner
metadata:
  name: %[9]s
spec:
  org: {name: %[3]s}
  backend: Kubernetes
  mode: %[10]s
  labels: ["agent:kubernetes://%[11]s"]
  agent:%[12]s
    maxDurationMinutes: %[13]d
    egress:
      modelGateway: {name: gateway, namespace: %[14]s, port: %[15]d}
---
apiVersion: hyperspike.io/v1
kind: Runner
metadata:
  name: %[16]s
spec:
  org: {name: %[4]s}
  backend: Kubernetes
  mode: %[10]s
  labels: ["ubuntu:kubernetes://%[11]s"]
---
apiVersion: hyperspike.io/v1
kind: Runner
metadata:
  name: %[17]s
spec:
  org: {name: %[3]s}
  backend: Kubernetes
  mode: %[10]s
  labels: ["%[17]s:kubernetes://%[11]s"]
  agent:%[12]s
    maxDurationMinutes: %[18]d
`, agentBot, forgeName, agentOrg, mainOrg, agentHome, mainRepo, ns, decoyPort,
		agentRunner, mode, agentJobImage(), runtimeClass, agentMaxMins, gatewayNS, gatewayPort, ciRunner,
		shortRunner, shortMaxMins)
}

// homeProtection protects the home repository's main branch, as the guide
// does, so that a job's automatic token can't change the workflow later
// jobs run. It is a merge patch: applying a partial Repo would drop the
// fields the first apply set.
const homeProtection = `{"spec":{"branchProtections":[{"rule":"main","requiredApprovals":1}]}}`

// ciWorkflow is the main repository's CI, for the ordinary runner. Its push
// run shows that runner works; its pull_request run on the bot's PR must
// wait for a person to approve it.
const ciWorkflow = `name: ci
on: [push, pull_request]
jobs:
  test:
    runs-on: ubuntu
    steps:
    - run: echo ran
`

// agentWorkflowYAML is the guide's workflow with a stand-in for the agent,
// started by workflow_dispatch with no inputs, so it takes the oldest
// labelled issue as the scheduled run would. Before working, it checks the
// job pod's egress: the gateway answers, and the decoy, the Kubernetes API
// and the internet don't. Any surprise fails the job, so no PR opens.
const agentWorkflowYAML = `name: agent
on: [workflow_dispatch]
jobs:
  agent:
    runs-on: agent
    env:
      FORGE: ${{ vars.FORGE }}
      DECOY: ${{ vars.DECOY }}
      BOT: ${{ vars.BOT }}
      BOT_TOKEN: ${{ secrets.BOT_TOKEN }}
      AGENT_REPOS: ${{ vars.AGENT_REPOS }}
    steps:
    - name: Work on an issue
      shell: bash
      run: |
        set -euo pipefail
        fail() { echo "egress: $*"; exit 1; }
        # Long enough for the suite to see the job pod.
        sleep 30

        [ -n "${MODEL_GATEWAY_URL:-}" ] || fail "MODEL_GATEWAY_URL isn't set"
        curl -fsS -m 10 -o /dev/null "$MODEL_GATEWAY_URL/" || fail "can't reach the gateway at $MODEL_GATEWAY_URL"
        ! curl -sS -m 10 -o /dev/null "$DECOY/" || fail "reached $DECOY"
        ! curl -sS -m 10 -k -o /dev/null https://kubernetes.default.svc/version || fail "reached the Kubernetes API"
        ! curl -sS -m 10 -o /dev/null https://example.com/ || fail "reached example.com"
        echo "egress: as expected"

        api() { curl -fsS -H "Authorization: token $BOT_TOKEN" -H 'Content-Type: application/json' "$@"; }
        forkof() { echo "${1%%/*}-${1##*/}"; }
        repo='' issue=''
        for r in $AGENT_REPOS; do
          issues=$(api "$FORGE/api/v1/repos/$r/issues?state=open&type=issues&labels=agent&limit=50")
          for n in $(jq -r 'sort_by(.number) | .[].number' <<<"$issues"); do
            if ! api -o /dev/null "$FORGE/api/v1/repos/$BOT/$(forkof "$r")/branches/agent-issue-$n" 2>/dev/null; then
              repo=$r issue=$n
              break 2
            fi
          done
        done
        [ -n "$repo" ] || { echo "no unclaimed issues"; exit 1; }
        fork=$(forkof "$repo") branch=agent-issue-$issue

        if ! api -o /dev/null "$FORGE/api/v1/repos/$BOT/$fork" 2>/dev/null; then
          api -X POST "$FORGE/api/v1/repos/$repo/forks" -d "{\"name\":\"$fork\"}" >/dev/null
        fi
        api -X PATCH "$FORGE/api/v1/repos/$BOT/$fork" -d '{"has_actions":false}' >/dev/null

        authed="${FORGE%%://*}://$BOT:$BOT_TOKEN@${FORGE#*://}"
        git clone -q "$authed/$repo.git" work
        cd work
        git config user.name "$BOT"
        git config user.email "$BOT@noreply.invalid"
        git checkout -q -b "$branch"

        # The stand-in for the agent.
        echo "issue $issue" > AGENT.md
        git add AGENT.md
        git commit -q -m "Resolve #$issue"
        git push -q "$authed/$BOT/$fork.git" "HEAD:refs/heads/$branch"

        jq -n --arg head "$BOT:$branch" --arg title "Resolve #$issue" \
              --arg body "Closes #$issue. egress: as expected" \
              '{head: $head, base: "main", title: $title, body: $body}' |
          api -X POST "$FORGE/api/v1/repos/$repo/pulls" -d @- | jq -r .html_url
`

// overrunWorkflowYAML runs on the short agent Runner for longer than its
// maxDurationMinutes, which must stop it.
const overrunWorkflowYAML = `name: overrun
on: [workflow_dispatch]
jobs:
  overrun:
    runs-on: ` + shortRunner + `
    steps:
    - run: sleep 600
`

// actionRun is the part of a workflow run both forges report. Gitea names
// the event in event, Forgejo in trigger_event; their status values differ
// too, so ran lists every value that means started or finished.
type actionRun struct {
	ID           int64  `json:"id"`
	Event        string `json:"event"`
	TriggerEvent string `json:"trigger_event"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	// Path (Gitea) and WorkflowID (Forgejo) name the workflow file.
	Path       string `json:"path"`
	WorkflowID string `json:"workflow_id"`
}

// overrun reports whether a run is of overrunFlow.
func overrun(r actionRun) bool {
	return strings.Contains(r.Path+" "+r.WorkflowID, overrunFlow)
}

// finished reports whether a run has ended, whatever its result.
func finished(r actionRun) bool {
	switch strings.ToLower(r.Status) {
	case "success", "failure", "completed", "cancelled", "skipped":
		return true
	}
	return r.Conclusion != ""
}

// succeeded reports whether a run ended in success.
func succeeded(r actionRun) bool {
	return strings.EqualFold(r.Status, "success") || strings.EqualFold(r.Conclusion, "success")
}

// event is what started the run, on either forge.
func (r actionRun) event() string {
	if r.Event != "" {
		return r.Event
	}
	return r.TriggerEvent
}

// label and pull are the parts of the forge's labels and PRs the specs read.
type label struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type pull struct {
	Body string `json:"body"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
}

// ran reports whether a run started or finished, rather than waiting.
func (r actionRun) ran() bool {
	switch strings.ToLower(r.Status) {
	case "running", "in_progress", "success", "failure", "completed", "cancelled", "skipped":
		return true
	}
	return r.Conclusion != ""
}

// agentSpecs runs the guide's setup on a forge that forgeSpecs brought up:
// an issue labelled agent becomes a PR from the bot, opened by a job that
// reaches only the forge and the gateway, and the PR's CI waits for a
// person instead of running on the ordinary runner.
func agentSpecs(ns string, forgejo bool, base *string) {
	gatewayNS := ns + "-ai"
	var admin, password string

	as := func(method, path string, body any) (int, string, error) {
		return requestAs(method, *base+path, admin, password, body)
	}

	runs := func(owner, repo string) ([]actionRun, error) {
		code, body, err := as(http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/%s/actions/runs", owner, repo), nil)
		if err != nil {
			return nil, err
		}
		if code != http.StatusOK {
			return nil, fmt.Errorf("listing runs of %s/%s: %d %s", owner, repo, code, body)
		}
		var page struct {
			Runs []actionRun `json:"workflow_runs"`
		}
		if err := json.Unmarshal([]byte(body), &page); err != nil {
			return nil, fmt.Errorf("listing runs of %s/%s: %w: %s", owner, repo, err, body)
		}
		_, _ = fmt.Fprintf(GinkgoWriter, "runs of %s/%s: %+v\n", owner, repo, page.Runs)
		return page.Runs, nil
	}

	putFile := func(owner, repo, path, content string) {
		GinkgoHelper()
		path = fmt.Sprintf("/api/v1/repos/%s/%s/contents/%s", owner, repo, path)
		code, body, err := as(http.MethodPost, path, map[string]string{
			"content": base64.StdEncoding.EncodeToString([]byte(content)),
			"message": "Add a workflow",
			"branch":  "main",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusCreated), body)
	}

	// jobPods lists a Runner's job pods; live leaves out finished ones.
	jobPods := func(runner string, live bool) (string, error) {
		args := []string{"pods", "-n", ns, "-o", "name",
			"-l", "hyperspike.io/runner-job=true,hyperspike.io/runner=" + runner}
		if live {
			args = append(args, "--field-selector=status.phase!=Succeeded,status.phase!=Failed")
		}
		return kubectlGet(args...)
	}

	AfterAll(func() {
		if keep() {
			return
		}
		// The bot's fork isn't a Repo, and the forge won't delete an
		// account that still owns repositories, so the User's finalizer
		// would hold cleanup until its timeout.
		if admin != "" {
			code, body, err := as(http.MethodDelete, fmt.Sprintf("/api/v1/repos/%s/%s-%s", agentBot, mainOrg, mainRepo), nil)
			if err != nil || (code != http.StatusNoContent && code != http.StatusNotFound) {
				_, _ = fmt.Fprintf(GinkgoWriter, "deleting the bot's fork: %d %s %v\n", code, body, err)
			}
		}
		_, _ = kubectl("delete", "namespace", gatewayNS, "--ignore-not-found", "--wait=false")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			for _, args := range [][]string{
				{"get", runners + ",networkpolicies,ciliumnetworkpolicies", "-n", ns, "-o", "yaml"},
				{"logs", "-n", ns, "-l", "hyperspike.io/runner-job=true", "--tail=100", "--prefix"},
			} {
				out, err := kubectl(args...)
				_, _ = fmt.Fprintf(GinkgoWriter, "%s\n%v\n", out, err)
			}
		}
	})

	It("sets up a bot, an agent Runner and an ordinary one", func() {
		var err error
		admin, err = secretValue(ns, forgeName+"-admin", "username")
		Expect(err).NotTo(HaveOccurred())
		password, err = secretValue(ns, forgeName+"-admin", "password")
		Expect(err).NotTo(HaveOccurred())

		By("starting a stand-in gateway in its own namespace, and a decoy beside the forge")
		// A gateway namespace left by an earlier run may still be
		// terminating, which would refuse the Deployment.
		_, err = kubectl("delete", "namespace", gatewayNS, "--ignore-not-found", "--wait=true", "--timeout=5m")
		Expect(err).NotTo(HaveOccurred())
		_, err = kubectl("create", "namespace", gatewayNS)
		Expect(err).NotTo(HaveOccurred())
		Expect(apply(gatewayNS, netexec("gateway", gatewayPort))).To(Succeed())
		Expect(apply(ns, netexec("decoy", decoyPort))).To(Succeed())
		for _, d := range []struct{ ns, name string }{{gatewayNS, "gateway"}, {ns, "decoy"}} {
			_, err := kubectl("rollout", "status", "deployment/"+d.name, "-n", d.ns, "--timeout=3m")
			Expect(err).NotTo(HaveOccurred())
		}

		By("creating the bot, orgs, repositories and Runners")
		Expect(apply(ns, agentResources(ns, gatewayNS, forgejo))).To(Succeed())
		for _, obj := range []string{
			users + "/" + agentBot, orgs + "/" + agentOrg, orgs + "/" + mainOrg,
			repos + "/" + agentOrg + "-home", repos + "/" + mainOrg + "-" + mainRepo,
		} {
			Expect(waitReady(ns, obj, 5*time.Minute)).To(Succeed(), obj)
		}
		for _, r := range []string{agentRunner, ciRunner, shortRunner} {
			Expect(waitReady(ns, runners+"/"+r, 10*time.Minute)).To(Succeed(), r)
		}

		By("adding the workflows, then protecting the home repository's main")
		putFile(agentOrg, agentHome, ".gitea/workflows/"+agentWorkflow, agentWorkflowYAML)
		putFile(agentOrg, agentHome, ".gitea/workflows/"+overrunFlow, overrunWorkflowYAML)
		putFile(mainOrg, mainRepo, ".gitea/workflows/ci.yml", ciWorkflow)
		_, err = kubectl("patch", repos+"/"+agentOrg+"-home", "-n", ns, "--type=merge", "-p", homeProtection)
		Expect(err).NotTo(HaveOccurred())
		Expect(waitReady(ns, repos+"/"+agentOrg+"-home", 5*time.Minute)).To(Succeed())
	})

	It("runs the main repository's own CI on the ordinary runner", func() {
		// Without this, the bot's PR waiting below could mean the runner
		// never works at all.
		Eventually(func(g Gomega) {
			rs, err := runs(mainOrg, mainRepo)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(slices.ContainsFunc(rs, func(r actionRun) bool {
				return r.event() == "push" && (r.Status == "success" || r.Conclusion == "success")
			})).To(BeTrue())
		}, 10*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("opens a PR as the bot from an agent job that reaches only the forge and the gateway", func() {
		By("labelling an issue agent")
		code, body, err := as(http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/%s/labels", mainOrg, mainRepo), nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusOK), body)
		var labels []label
		Expect(json.Unmarshal([]byte(body), &labels)).To(Succeed())
		i := slices.IndexFunc(labels, func(l label) bool { return l.Name == "agent" })
		Expect(i).NotTo(Equal(-1), body)
		code, body, err = as(http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/%s/issues", mainOrg, mainRepo), map[string]any{
			"title":  "Add AGENT.md",
			"body":   "Please add AGENT.md.",
			"labels": []int64{labels[i].ID},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusCreated), body)

		By("starting the agent workflow")
		Eventually(func(g Gomega) {
			code, body, err := as(http.MethodPost,
				fmt.Sprintf("/api/v1/repos/%s/%s/actions/workflows/%s/dispatches", agentOrg, agentHome, agentWorkflow),
				map[string]any{"ref": "main"})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(BeNumerically("<", 300), body)
		}, 2*time.Minute, 10*time.Second).Should(Succeed())

		By("running the job in a pod with the agent's sandbox")
		var pod string
		Eventually(func(g Gomega) {
			out, err := jobPods(agentRunner, false)
			g.Expect(err).NotTo(HaveOccurred())
			pod = strings.TrimSpace(strings.Split(strings.TrimSpace(out), "\n")[0])
			g.Expect(pod).NotTo(BeEmpty())
		}, 10*time.Minute, 5*time.Second).Should(Succeed())
		// gitea-runner can lower the template's deadline to what is left of
		// its own job timeout, a minute shorter; either caps the job.
		deadline, err := jsonpath(ns, pod, ".spec.activeDeadlineSeconds")
		Expect(err).NotTo(HaveOccurred())
		secs, err := strconv.Atoi(deadline)
		Expect(err).NotTo(HaveOccurred(), "activeDeadlineSeconds %q", deadline)
		Expect(secs).To(And(BeNumerically(">", 0), BeNumerically("<=", agentMaxMins*60)))
		role, err := jsonpath(ns, pod, `.metadata.labels.hyperspike\.io/role`)
		Expect(err).NotTo(HaveOccurred())
		Expect(role).To(Equal("runner"))
		if rc := os.Getenv("E2E_RUNTIME_CLASS"); rc != "" {
			got, err := jsonpath(ns, pod, ".spec.runtimeClassName")
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(rc))
		}

		By("opening the PR as the bot, after the job's egress checks passed")
		Eventually(func(g Gomega) {
			code, body, err := as(http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/%s/pulls?state=open", mainOrg, mainRepo), nil)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(Equal(http.StatusOK), body)
			var pulls []pull
			g.Expect(json.Unmarshal([]byte(body), &pulls)).To(Succeed())
			g.Expect(slices.ContainsFunc(pulls, func(p pull) bool {
				return p.User.Login == agentBot && strings.Contains(p.Body, "egress: as expected")
			})).To(BeTrue(), func() string {
				rs, _ := runs(agentOrg, agentHome)
				return fmt.Sprintf("agent runs: %+v", rs)
			})
		}, 15*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("holds the bot's PR CI for a person instead of running it on the ordinary runner", func() {
		By("queueing a pull_request run")
		Eventually(func(g Gomega) {
			rs, err := runs(mainOrg, mainRepo)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(slices.ContainsFunc(rs, func(r actionRun) bool { return r.event() == "pull_request" })).To(BeTrue())
		}, 3*time.Minute, 10*time.Second).Should(Succeed())

		By("never running it, nor starting the ordinary runner's job pod for it")
		Consistently(func(g Gomega) {
			rs, err := runs(mainOrg, mainRepo)
			g.Expect(err).NotTo(HaveOccurred())
			for _, r := range rs {
				if r.event() == "pull_request" {
					g.Expect(r.ran()).To(BeFalse(), "run %d: status %q, conclusion %q", r.ID, r.Status, r.Conclusion)
				}
			}
			out, err := jobPods(ciRunner, true)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty())
		}, 2*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("stops an agent job that runs past maxDurationMinutes", func() {
		Eventually(func(g Gomega) {
			code, body, err := as(http.MethodPost,
				fmt.Sprintf("/api/v1/repos/%s/%s/actions/workflows/%s/dispatches", agentOrg, agentHome, overrunFlow),
				map[string]any{"ref": "main"})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(BeNumerically("<", 300), body)
		}, 2*time.Minute, 10*time.Second).Should(Succeed())

		By("starting the job in a pod with the short deadline")
		Eventually(func(g Gomega) {
			out, err := jobPods(shortRunner, false)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).NotTo(BeEmpty())
		}, 10*time.Minute, 5*time.Second).Should(Succeed())
		started := time.Now()

		By("ending the run unsuccessfully, well before its sleep would have")
		Eventually(func(g Gomega) {
			rs, err := runs(agentOrg, agentHome)
			g.Expect(err).NotTo(HaveOccurred())
			i := slices.IndexFunc(rs, func(r actionRun) bool { return r.event() == "workflow_dispatch" && overrun(r) })
			g.Expect(i).NotTo(Equal(-1))
			r := rs[i]
			g.Expect(finished(r)).To(BeTrue(), "run %d: status %q, conclusion %q", r.ID, r.Status, r.Conclusion)
			g.Expect(succeeded(r)).To(BeFalse(), "run %d ran to the end", r.ID)
		}, time.Duration(shortMaxMins+3)*time.Minute, 10*time.Second).Should(Succeed())
		Expect(time.Since(started)).To(BeNumerically("<", 8*time.Minute))
	})

}
