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

package rules

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	crs "github.com/corazawaf/coraza-coreruleset/crs/v4"
)

func TestSetupVersionMatchesCRS(t *testing.T) {
	example, err := fs.ReadFile(crs.FS, "@crs-setup.conf.example")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`setvar:tx\.crs_setup_version=(\d+)`).FindSubmatch(example)
	if m == nil {
		t.Fatal("no crs_setup_version in CRS's example setup")
	}
	if got := setupVersion(); got != string(m[1]) {
		t.Fatalf("setupVersion() = %s, CRS %s's example sets %s", got, CRSVersion, m[1])
	}
}

func TestSetupValidate(t *testing.T) {
	for _, s := range []Setup{
		{Mode: "Off", ParanoiaLevel: 1, InboundAnomalyThreshold: 5},
		{Mode: Block, ParanoiaLevel: 0, InboundAnomalyThreshold: 5},
		{Mode: Block, ParanoiaLevel: 5, InboundAnomalyThreshold: 5},
		{Mode: Detect, ParanoiaLevel: 1, InboundAnomalyThreshold: 0},
	} {
		if err := s.Validate(); err == nil {
			t.Errorf("%+v validated", s)
		}
		if _, err := s.Render(); err == nil {
			t.Errorf("%+v rendered", s)
		}
	}
}

func TestSetupRender(t *testing.T) {
	out, err := Setup{Mode: Block, ParanoiaLevel: 2, InboundAnomalyThreshold: 7}.Render()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"SecRuleEngine On\n",
		"tx.blocking_paranoia_level=2",
		"tx.inbound_anomaly_score_threshold=7",
		"|PUT| |PATCH| |DELETE|",
		"|application/x-git-receive-pack-request|",
		"tx.crs_skip_response_analysis=1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("crs-setup.conf lacks %q:\n%s", want, out)
		}
	}
	detect, _ := DefaultSetup().Render()
	if !strings.Contains(detect, "SecRuleEngine DetectionOnly\n") {
		t.Errorf("Detect doesn't render DetectionOnly:\n%s", detect)
	}
}

func TestSetValidate(t *testing.T) {
	good := Set{SetupFile: "", "before-00-forge.conf": "", "after-10-cve.conf": ""}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"rules.conf", "before-.conf", "before-x.txt", "after-X.conf", "../after-1.conf"} {
		if err := (Set{name: ""}).Validate(); err == nil {
			t.Errorf("%q validated", name)
		}
	}
}

func TestHashIgnoresOrderAndSeesContent(t *testing.T) {
	a := Set{"before-1.conf": "x", "after-1.conf": "y"}
	b := Set{"after-1.conf": "y", "before-1.conf": "x"}
	if a.Hash() != b.Hash() {
		t.Fatal("the hash depends on map order")
	}
	if a.Hash() == (Set{"before-1.conf": "x", "after-1.conf": "z"}).Hash() {
		t.Fatal("the hash missed a change of content")
	}
	if a.Hash() == (Set{"before-1.confx": "", "after-1.conf": "y"}).Hash() {
		t.Fatal("the hash runs names into contents")
	}
}

// TestReadDirReadsAConfigMapVolume reads a directory laid out as the
// kubelet lays out a ConfigMap: the files are symlinks into a ..data
// directory it swaps.
func TestReadDirReadsAConfigMapVolume(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "..2026_12_19_00_00_00.000000000")
	if err := os.Mkdir(data, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{SetupFile: "# setup", "before-01-a.conf": "# a"} {
		if err := os.WriteFile(filepath.Join(data, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("..data", name), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Base(data), filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
	s, err := ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(s) != 2 || s[SetupFile] != "# setup" || s["before-01-a.conf"] != "# a" {
		t.Fatalf("ReadDir = %v", s)
	}
}

func TestDirectivesOrder(t *testing.T) {
	s := Set{SetupFile: "SecRuleEngine On", "after-01-b.conf": "", "before-02-b.conf": "", "before-01-a.conf": ""}
	d, err := s.Directives(Options{})
	if err != nil {
		t.Fatal(err)
	}
	order := []string{
		"@forge/base.conf",
		"rules/crs-setup.conf",
		"@forge/plugins/forge-rule-exclusions-config.conf",
		"rules/before-01-a.conf",
		"rules/before-02-b.conf",
		"@forge/plugins/forge-rule-exclusions-before.conf",
		"@owasp_crs/REQUEST-901-INITIALIZATION.conf",
		"@owasp_crs/REQUEST-949-BLOCKING-EVALUATION.conf",
		"@forge/plugins/forge-rule-exclusions-after.conf",
		"rules/after-01-b.conf",
	}
	last := -1
	for _, want := range order {
		i := strings.Index(d, "Include "+want+"\n")
		if i < 0 {
			t.Fatalf("no Include %s in:\n%s", want, d)
		}
		if i < last {
			t.Fatalf("%s is out of order in:\n%s", want, d)
		}
		last = i
	}
	if strings.Contains(d, "RESPONSE-") {
		t.Fatalf("the response rules are included:\n%s", d)
	}
}

func TestCompile(t *testing.T) {
	waf, err := Set{}.Compile(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if waf == nil {
		t.Fatal("no WAF")
	}
	setup, _ := Setup{Mode: Block, ParanoiaLevel: 4, InboundAnomalyThreshold: 5}.Render()
	if _, err := (Set{SetupFile: setup, "after-01-cve.conf": `SecRule ARGS:x "@streq bad" "id:1000,phase:1,deny,log"`}).Compile(Options{}); err != nil {
		t.Fatal(err)
	}
}

func TestCompileNamesTheFileThatFails(t *testing.T) {
	s := Set{
		"before-01-good.conf": `SecRule ARGS:x "@streq a" "id:1001,phase:1,pass,nolog"`,
		"after-02-bad.conf":   `SecRule ARGS:x "@nosuchoperator a" "id:1002,phase:1,deny"`,
	}
	_, err := s.Compile(Options{})
	if err == nil {
		t.Fatal("bad rules compiled")
	}
	if !strings.HasPrefix(err.Error(), "after-02-bad.conf: ") {
		t.Fatalf("error doesn't name the file: %v", err)
	}
	if _, err := (Set{"rules.conf": ""}).Compile(Options{}); err == nil {
		t.Fatal("a set with a misnamed file compiled")
	}
}

func TestIncludeCantReadTheFilesystem(t *testing.T) {
	_, err := Set{"after-01-x.conf": "Include /etc/passwd"}.Compile(Options{})
	if err == nil {
		t.Fatal("a rule file included a file outside the rule set")
	}
}
