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

// Phase 2 of the software factory, done when an agent defined by one
// ForgeAgent goes from a labelled issue to a PR through the forge's MCP
// server, and its actions appear in the forge's audit log under its bot.
// Everything here is its own: bot, orgs, Runner and repository, so the
// forgeagent label runs without the agent specs.
const (
	faBot     = "e2e-coder-bot"
	faOrg     = "e2e-coder"
	faMainOrg = "e2e-product"
	faRepo    = "svc"
	faAgent   = "coder"
	faRunner  = "coder"
	faLabel   = "coder"
	faTrigger = "agent"
	// faMarker is the line the stand-in agent writes, which the PR's
	// commit carries.
	faMarker = "written by the e2e stand-in agent"
	// forgeAgents is the ForgeAgent kind's full name, for kubectl.
	forgeAgents = "forgeagents.hyperspike.io"
)

// forgeAgentResources are the ForgeAgent and what it names, and a Repo that
// opts in. The agent's command is a stand-in that copies the issue it was
// given into the repository; the model gateway isn't needed for it.
func forgeAgentResources(forgejo bool) string {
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
kind: Runner
metadata:
  name: %[5]s
spec:
  org: {name: %[3]s}
  backend: Kubernetes
  mode: %[6]s
  labels: ["%[7]s:kubernetes://%[8]s"]
  agent:%[9]s
    maxDurationMinutes: 10
---
apiVersion: hyperspike.io/v1
kind: Repo
metadata:
  name: %[4]s-%[10]s
spec:
  name: %[10]s
  org: {name: %[4]s}
  private: true
  auto_init: true
  default_branch: main
  agents:
  - name: %[11]s
  labels:
  - name: %[12]s
    color: "#5319e7"
---
apiVersion: hyperspike.io/v1
kind: ForgeAgent
metadata:
  name: %[11]s
spec:
  orgRef: {name: %[3]s}
  userRef: {name: %[1]s}
  token: agent
  runnerRef: {name: %[5]s}
  command: ["bash", "-c", "{ cat \"$AGENT_ISSUE_FILE\"; echo '%[13]s'; } > AGENT.md", "agent"]
  triggers:
  - issueLabel: %[12]s
`, faBot, forgeName, faOrg, faMainOrg, faRunner, mode, faLabel, agentJobImage(), runtimeClass,
		faRepo, faAgent, faTrigger, faMarker)
}

// mcpAndAudit turns on the forge's MCP server and its audit log. Forgejo's
// audit log is the one anvil derives from the database's change feed.
const mcpAndAudit = `{"spec":{"mcp":{"enabled":true},"audit":{"enabled":true}}}`

// forgeAgentSpecs runs a ForgeAgent on a forge that forgeSpecs brought up.
// reforward replaces the port-forward to the forge when its pod restarts.
func forgeAgentSpecs(ns string, forgejo bool, base *string, reforward func()) {
	var admin, password string
	as := func(method, path string, body any) (int, string, error) {
		return requestAs(method, *base+path, admin, password, body)
	}
	var issue int64

	AfterAll(func() {
		if keep() {
			return
		}
		// The ForgeAgent's finalizer deletes its forks; delete it while the
		// forge still answers.
		_, _ = kubectl("delete", forgeAgents+"/"+faAgent, "-n", ns, "--ignore-not-found", "--timeout=3m")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			jobs := "hyperspike.io/runner-job=true,hyperspike.io/runner=" + faRunner
			for _, out := range []func() (string, error){
				func() (string, error) { return kubectlGet(forgeAgents+","+repos+","+runners, "-n", ns, "-o", "yaml") },
				func() (string, error) { return kubectl("logs", "-n", ns, "-l", jobs, "--tail=200", "--prefix") },
			} {
				out, err := out()
				_, _ = fmt.Fprintf(GinkgoWriter, "%s\n%v\n", out, err)
			}
		}
	})

	It("turns on the forge's MCP server and audit log", func() {
		var err error
		admin, err = secretValue(ns, forgeName+"-admin", "username")
		Expect(err).NotTo(HaveOccurred())
		password, err = secretValue(ns, forgeName+"-admin", "password")
		Expect(err).NotTo(HaveOccurred())

		uid, err := jsonpath(ns, "pod/"+forgeName+"-0", ".metadata.uid")
		Expect(err).NotTo(HaveOccurred())
		_, err = kubectl("patch", forgeObj, "-n", ns, "--type=merge", "-p", mcpAndAudit)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			s, err := jsonpath(ns, forgeObj, `.status.conditions[?(@.type=="MCPReady")].status`)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(s).To(Equal("True"))
		}, 10*time.Minute, 10*time.Second).Should(Succeed())
		if !forgejo {
			// The audit log restarts the forge.
			Eventually(func() string {
				now, _ := jsonpath(ns, "pod/"+forgeName+"-0", ".metadata.uid")
				return now
			}, 5*time.Minute, 5*time.Second).ShouldNot(Or(Equal(uid), BeEmpty()))
			Expect(waitReady(ns, "pod/"+forgeName+"-0", 10*time.Minute)).To(Succeed())
			s, err := jsonpath(ns, forgeObj, `.status.conditions[?(@.type=="AuditReady")].status`)
			Expect(err).NotTo(HaveOccurred())
			Expect(s).To(Equal("True"))
		}
		Expect(waitReady(ns, forgeObj, 10*time.Minute)).To(Succeed())
		if forgejo {
			// anvil streams the change feed once the Postgres operator has
			// made its replication role; changes before that aren't in it.
			Eventually(func(g Gomega) {
				s, err := jsonpath(ns, forgeObj, `.status.conditions[?(@.type=="AuditReady")].reason`)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(s).To(Equal("Derived"))
			}, 10*time.Minute, 10*time.Second).Should(Succeed())
		}
		reforward()
	})

	It("sets up a ForgeAgent and a repository that opts in", func() {
		Expect(apply(ns, forgeAgentResources(forgejo))).To(Succeed())
		for _, obj := range []string{users + "/" + faBot, orgs + "/" + faOrg, orgs + "/" + faMainOrg,
			repos + "/" + faMainOrg + "-" + faRepo} {
			Expect(waitReady(ns, obj, 5*time.Minute)).To(Succeed(), obj)
		}
		Expect(waitReady(ns, runners+"/"+faRunner, 10*time.Minute)).To(Succeed())
		Expect(waitReady(ns, forgeAgents+"/"+faAgent, 10*time.Minute)).To(Succeed())

		By("making the home repository, the fork, and giving the bot read access")
		home, err := jsonpath(ns, forgeAgents+"/"+faAgent, ".status.homeRepo")
		Expect(err).NotTo(HaveOccurred())
		Expect(home).To(Equal(faOrg + "/agent"))
		fork, err := jsonpath(ns, forgeAgents+"/"+faAgent, ".status.repos[0].fork")
		Expect(err).NotTo(HaveOccurred())
		Expect(fork).To(Equal(faOrg + "/" + faMainOrg + "-" + faRepo))
		code, body, err := as(http.MethodGet, "/api/v1/repos/"+fork, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusOK), body)
		Expect(body).To(ContainSubstring(`"has_actions":false`))
		Eventually(func(g Gomega) {
			s, err := jsonpath(ns, repos+"/"+faMainOrg+"-"+faRepo, `.status.conditions[?(@.type=="AgentsAdmitted")].status`)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(s).To(Equal("True"))
			code, body, err := as(http.MethodGet,
				fmt.Sprintf("/api/v1/repos/%s/%s/collaborators/%s/permission", faMainOrg, faRepo, faBot), nil)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(Equal(http.StatusOK), body)
			g.Expect(body).To(ContainSubstring(`"permission":"read"`))
		}, 3*time.Minute, 10*time.Second).Should(Succeed())
	})

	It("turns a labelled issue into a PR through the MCP server, as the bot", func() {
		By("labelling an issue " + faTrigger)
		code, body, err := as(http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/%s/labels", faMainOrg, faRepo), nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusOK), body)
		var labels []label
		Expect(json.Unmarshal([]byte(body), &labels)).To(Succeed())
		i := slices.IndexFunc(labels, func(l label) bool { return l.Name == faTrigger })
		Expect(i).NotTo(Equal(-1), body)
		code, body, err = as(http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/%s/issues", faMainOrg, faRepo), map[string]any{
			"title": "Add AGENT.md",
			// The issue's text is data: none of it may run.
			"body":   "Please add AGENT.md. $(touch /tmp/pwned) `id`",
			"labels": []int64{labels[i].ID},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusCreated), body)
		var created struct {
			Number int64 `json:"number"`
		}
		Expect(json.Unmarshal([]byte(body), &created)).To(Succeed())
		issue = created.Number

		By("starting a task for it")
		Eventually(func(g Gomega) {
			n, err := jsonpath(ns, forgeAgents+"/"+faAgent, ".status.dispatched")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(n).NotTo(BeEmpty())
			g.Expect(strconv.Atoi(n)).To(BeNumerically(">=", 1))
		}, 3*time.Minute, 5*time.Second).Should(Succeed())

		By("opening the PR as the bot, through MCP, from the agent's fork")
		branch := "agent-issue-" + strconv.FormatInt(issue, 10)
		Eventually(func(g Gomega) {
			code, body, err := as(http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/%s/pulls?state=open", faMainOrg, faRepo), nil)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(Equal(http.StatusOK), body)
			var pulls []struct {
				Body string `json:"body"`
				User struct {
					Login string `json:"login"`
				} `json:"user"`
				Head struct {
					Ref  string `json:"ref"`
					Repo struct {
						FullName string `json:"full_name"`
					} `json:"repo"`
				} `json:"head"`
			}
			g.Expect(json.Unmarshal([]byte(body), &pulls)).To(Succeed())
			g.Expect(pulls).To(ContainElement(SatisfyAll(
				HaveField("User.Login", faBot),
				HaveField("Head.Ref", branch),
				HaveField("Head.Repo.FullName", faOrg+"/"+faMainOrg+"-"+faRepo),
				HaveField("Body", ContainSubstring("MCP server")),
				HaveField("Body", ContainSubstring(fmt.Sprintf("Closes #%d", issue))),
			)), body)
		}, 15*time.Minute, 10*time.Second).Should(Succeed())

		By("carrying the issue's text as data")
		code, body, err = as(http.MethodGet,
			fmt.Sprintf("/api/v1/repos/%s/%s-%s/raw/AGENT.md?ref=%s", faOrg, faMainOrg, faRepo, branch), nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusOK), body)
		Expect(body).To(ContainSubstring("$(touch /tmp/pwned) `id`"))
		Expect(body).To(ContainSubstring(faMarker))
	})

	It("records the bot's actions in the forge's audit log", func() {
		s, err := jsonpath(ns, forgeObj, `.status.conditions[?(@.type=="AuditReady")].status`)
		Expect(err).NotTo(HaveOccurred())
		Expect(s).To(Equal("True"))
		if forgejo {
			// Forgejo's derived log is anvil's stdout. It treats pull
			// requests as content, so it can't show the PR; the agent's
			// fork, made after the feed started, is in it.
			fork := faOrg + "/" + faMainOrg + "-" + faRepo
			Eventually(func(g Gomega) {
				out, err := kubectl("logs", "-n", ns, "pod/"+forgeName+"-0", "-c", "anvil")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(auditActions(out, fork)).To(ContainElement("repository:fork:create"))
			}, 2*time.Minute, 10*time.Second).Should(Succeed())
			return
		}
		// Gitea's audit log is in its database: the agent's PR is a
		// pr:create event under the bot, through its token.
		query := fmt.Sprintf("select action from audit_event where actor_name = '%s' and action like 'pr:%%'", faBot)
		Eventually(func(g Gomega) {
			primary, err := postgresPrimary(ns)
			g.Expect(err).NotTo(HaveOccurred())
			out, err := kubectl("exec", "-n", ns, primary, "-c", "postgres", "--",
				"psql", "-U", "postgres", "-d", forgeName, "-tAc", query)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.Fields(out)).To(ContainElement("pr:create"))
		}, 2*time.Minute, 10*time.Second).Should(Succeed())
	})
}

// auditActions are the actions of the audit events in anvil's log whose
// scope is name. The events are anvil's JSON lines on stdout; its own log
// lines, also JSON, have no action.
func auditActions(logs, name string) []string {
	var actions []string
	for line := range strings.Lines(logs) {
		var ev struct {
			Action string `json:"action"`
			Scope  struct {
				Name string `json:"name"`
			} `json:"scope"`
		}
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Action != "" && ev.Scope.Name == name {
			actions = append(actions, ev.Action)
		}
	}
	return actions
}

// postgresPrimary names the forge's Postgres primary pod, by the Forge's
// spec.postgres.provider: CloudNativePG's <forge>-db instance with the
// primary role, or Zalando's (the default) <forge>-<forge> pod Patroni
// labels master.
func postgresPrimary(ns string) (string, error) {
	provider, err := jsonpath(ns, "forges.hyperspike.io/"+forgeName, ".spec.postgres.provider")
	if err != nil {
		return "", err
	}
	selector := "cluster-name=" + forgeName + "-" + forgeName + ",spilo-role=master"
	if provider == "cnpg" {
		selector = "cnpg.io/cluster=" + forgeName + "-db,cnpg.io/instanceRole=primary"
	}
	out, err := kubectl("get", "pods", "-n", ns, "-l", selector, "-o", "jsonpath={.items[0].metadata.name}")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("no Postgres primary pod matches %s", selector)
	}
	return "pod/" + strings.TrimSpace(out), nil
}
