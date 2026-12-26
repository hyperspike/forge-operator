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
	"encoding/json"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	yaml "go.yaml.in/yaml/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// TestForgeAgentWorkflow checks the workflow the operator writes: valid
// YAML, its label in runs-on, and no value from the spec, the inputs or the
// issue in an expression a command line could hold.
func TestForgeAgentWorkflow(t *testing.T) {
	wf := renderAgentWorkflow("agent-sandbox")
	var parsed struct {
		On   map[string]any `yaml:"on"`
		Jobs map[string]struct {
			RunsOn string            `yaml:"runs-on"`
			Env    map[string]string `yaml:"env"`
			Steps  []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(wf), &parsed); err != nil {
		t.Fatalf("the workflow isn't YAML: %v", err)
	}
	job, ok := parsed.Jobs[faAgent]
	if !ok {
		t.Fatal("no agent job")
	}
	if job.RunsOn != "agent-sandbox" {
		t.Errorf("runs-on = %q", job.RunsOn)
	}
	if _, ok := parsed.On["workflow_dispatch"]; !ok || len(parsed.On) != 1 {
		t.Errorf("the workflow must start only on workflow_dispatch: %v", parsed.On)
	}
	expr := regexp.MustCompile(`\$\{\{`)
	for _, s := range job.Steps {
		if expr.MatchString(s.Run) {
			t.Errorf("a step's script holds an expression; values go through env:\n%s", s.Run)
		}
	}
	for k, v := range job.Env {
		if strings.Contains(v, "github.event.issue") || strings.Contains(v, "github.event.comment") {
			t.Errorf("env %s reads the issue's text: %s", k, v)
		}
	}
	if strings.Contains(wf, forgeAgentLabelPlaceholder) {
		t.Error("the label placeholder is left")
	}
}

func TestGitBlobSHA(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	content := renderAgentWorkflow(faAgent)
	cmd := exec.Command(git, "hash-object", "--stdin")
	cmd.Stdin = strings.NewReader(content)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := gitBlobSHA(content), strings.TrimSpace(string(out)); got != want {
		t.Errorf("gitBlobSHA = %s, git says %s", got, want)
	}
}

func TestRegisteredBy(t *testing.T) {
	runner := &hyperv1.Runner{ObjectMeta: metav1.ObjectMeta{Name: faAgent, Namespace: faTeam}}
	for name, want := range map[string]bool{
		"agent-0.team":        true,
		"agent-12.team":       true,
		"agent-e-b2c4d.team":  true,
		"agent-0.other":       false,
		"agent-x.team":        false,
		"agentx-0.team":       false,
		"agent-0-1.team":      false,
		faLaptop:              false,
		"agent-e-aaaaa.team":  false,
		"agent-e-b2c4dd.team": false,
	} {
		if got := registeredBy(runner, name); got != want {
			t.Errorf("registeredBy(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestScopedRunnerLabels(t *testing.T) {
	gitea := scopedRunner{Labels: []json.RawMessage{json.RawMessage(`{"id":0,"name":"agent","type":"custom"}`)}}
	forgejo := scopedRunner{Labels: []json.RawMessage{json.RawMessage(`"agent:docker://x"`)}}
	for _, r := range []scopedRunner{gitea, forgejo} {
		if !r.hasLabel(faAgent) || !r.hasLabel("AGENT") || r.hasLabel(faOther) {
			t.Errorf("hasLabel on %s", r.Labels)
		}
	}
}

func TestAgentLabel(t *testing.T) {
	runner := &hyperv1.Runner{Spec: hyperv1.RunnerSpec{Labels: []string{"sandbox:kubernetes://img", "other:host"}}}
	agent := &hyperv1.ForgeAgent{}
	if got := agentLabel(agent, runner); got != "sandbox" {
		t.Errorf("agentLabel = %q", got)
	}
	agent.Spec.Label = faOther
	if got := agentLabel(agent, runner); got != faOther {
		t.Errorf("agentLabel = %q", got)
	}
	for _, l := range []string{"${{ secrets.X }}", "a b", "x\ny", ""} {
		if safeRunnerLabel.MatchString(l) {
			t.Errorf("%q passes as a label", l)
		}
	}
}
