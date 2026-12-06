/*
Copyright 2026.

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
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const monitoringDir = "../../config/monitoring"

// seriesName matches the operator's and anvil's own series in PromQL, and
// their names where the code defines them.
var seriesName = regexp.MustCompile(`\b(?:forge_operator|anvil)_[a-z_]+`)

// exportedSeries are the names the operator and anvil define, read from
// their source so a renamed series fails here rather than in a dashboard.
func exportedSeries(t *testing.T) map[string]bool {
	t.Helper()
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	sources = append(sources, "../../anvil/internal/metrics/metrics.go")
	names := map[string]bool{}
	quoted := regexp.MustCompile(`"((?:forge_operator|anvil)_[a-z_]+)"`)
	for _, f := range sources {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range quoted.FindAllSubmatch(src, -1) {
			names[string(m[1])] = true
		}
	}
	return names
}

// dashboardExprs returns every query in the dashboards, by file.
func dashboardExprs(t *testing.T) map[string][]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(monitoringDir, "dashboards", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no dashboards in %s: %v", monitoringDir, err)
	}
	exprs := map[string][]string{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var board struct {
			UID    string `json:"uid"`
			Panels []struct {
				Targets []struct {
					Expr string `json:"expr"`
				} `json:"targets"`
			} `json:"panels"`
			Templating struct {
				List []struct {
					Definition string `json:"definition"`
				} `json:"list"`
			} `json:"templating"`
		}
		if err := json.Unmarshal(raw, &board); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if board.UID == "" {
			t.Errorf("%s has no uid, so each import would make another copy", f)
		}
		for _, p := range board.Panels {
			for _, tg := range p.Targets {
				exprs[f] = append(exprs[f], tg.Expr)
			}
		}
		for _, v := range board.Templating.List {
			exprs[f] = append(exprs[f], v.Definition)
		}
	}
	return exprs
}

// TestMonitoringAssets checks the dashboards and alerts use only series the
// operator and anvil export, and that the chart ships the same files as
// config/monitoring.
func TestMonitoringAssets(t *testing.T) {
	exported := exportedSeries(t)
	if len(exported) < 10 {
		t.Fatalf("found only %v in the source", exported)
	}
	used := map[string][]string{}
	for f, exprs := range dashboardExprs(t) {
		for _, e := range exprs {
			for _, name := range seriesName.FindAllString(e, -1) {
				used[name] = append(used[name], filepath.Base(f))
			}
		}
	}
	alerts, err := os.ReadFile(filepath.Join(monitoringDir, "alerts.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range seriesName.FindAllString(string(alerts), -1) {
		used[name] = append(used[name], "alerts.yaml")
	}
	for name, where := range used {
		base := name
		for _, suffix := range []string{"_bucket", "_sum", "_count"} {
			base = strings.TrimSuffix(base, suffix)
		}
		if !exported[base] {
			slices.Sort(where)
			t.Errorf("%s, used in %v, isn't a series the operator or anvil exports", name, slices.Compact(where))
		}
	}

	// make helm-chart copies the files; a change here needs it run again.
	chart := "../../dist/chart/files/monitoring"
	for _, rel := range []string{"alerts.yaml", "dashboards/forge.json", "dashboards/forge-operator.json"} {
		want, err := os.ReadFile(filepath.Join(monitoringDir, rel))
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(chart, rel))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("dist/chart/files/monitoring/%s differs from config/monitoring; run make helm-chart", rel)
		}
	}
	extra, err := filepath.Glob(filepath.Join(chart, "dashboards", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(extra) != 2 {
		t.Errorf("the chart ships dashboards %v; remove ones gone from config/monitoring", extra)
	}
}
