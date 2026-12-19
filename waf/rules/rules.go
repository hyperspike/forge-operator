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

// Package rules assembles forge-waf's rule set: Coraza's base
// configuration, crs-setup.conf, the forge exclusion plugin, the user's
// rules and the OWASP Core Rule Set, in the order CRS's plugin layout
// asks for: setup, plugin configuration, exclusions, CRS, then the rules
// that run after it. The proxy and the operator both compile it with this package,
// so a rule set the operator accepts is the rule set the proxy loads.
package rules

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	crs "github.com/corazawaf/coraza-coreruleset/crs/v4"
	"github.com/corazawaf/coraza/v3"
	"github.com/corazawaf/coraza/v3/types"
)

// Mode is whether the WAF blocks the requests its rules flag.
type Mode string

const (
	// Detect logs and counts what the rules flag, and blocks nothing.
	Detect Mode = "Detect"
	// Block refuses requests whose anomaly score reaches the threshold.
	Block Mode = "Block"
)

// File names in a rule set directory.
const (
	// SetupFile is the generated crs-setup.conf. Without one, the set uses
	// the Setup it is compiled with.
	SetupFile = "crs-setup.conf"
	// BeforePrefix starts the files loaded before CRS, for exclusions.
	BeforePrefix = "before-"
	// AfterPrefix starts the files loaded after CRS, for extra rules.
	AfterPrefix = "after-"
	// Ext ends every rule file.
	Ext = ".conf"
)

// CRSVersion is the version of the Core Rule Set compiled in, such as
// v4.31.0.
const CRSVersion = crs.Version

// Plugin is the forge exclusion plugin's name, as CRS's plugin registry
// would list it.
const Plugin = "forge-rule-exclusions"

//go:embed plugin/*.conf
var pluginFS embed.FS

// Setup is what crs-setup.conf sets.
type Setup struct {
	// Mode is Detect or Block.
	Mode Mode
	// ParanoiaLevel is CRS's paranoia level, 1 to 4.
	ParanoiaLevel int
	// InboundAnomalyThreshold is the anomaly score at which a request is
	// blocked.
	InboundAnomalyThreshold int
}

// DefaultSetup is Detect at paranoia level 1 with CRS's default
// threshold of 5.
func DefaultSetup() Setup {
	return Setup{Mode: Detect, ParanoiaLevel: 1, InboundAnomalyThreshold: 5}
}

// Validate reports a Setup that can't be rendered.
func (s Setup) Validate() error {
	switch s.Mode {
	case Detect, Block:
	default:
		return fmt.Errorf("mode %q is neither %s nor %s", s.Mode, Detect, Block)
	}
	if s.ParanoiaLevel < 1 || s.ParanoiaLevel > 4 {
		return fmt.Errorf("paranoia level %d is not between 1 and 4", s.ParanoiaLevel)
	}
	if s.InboundAnomalyThreshold < 1 {
		return fmt.Errorf("inbound anomaly threshold %d is below 1", s.InboundAnomalyThreshold)
	}
	return nil
}

// allowedMethods are CRS's defaults plus the methods the forge's API, LFS
// and the container registry use.
const allowedMethods = "|GET| |HEAD| |POST| |OPTIONS| |PUT| |PATCH| |DELETE|"

// allowedContentTypes are CRS's defaults plus git smart HTTP, LFS and the
// Actions runner protocol. The streaming routes in the plugin don't check
// content types at all; these are the ones a forge's other routes take.
const allowedContentTypes = "|application/x-www-form-urlencoded| |multipart/form-data| |text/xml| " +
	"|application/xml| |application/soap+xml| |application/json| " +
	"|application/x-git-upload-pack-request| |application/x-git-receive-pack-request| " +
	"|application/vnd.git-lfs+json| |application/proto| |application/connect+proto|"

// Render writes crs-setup.conf for s.
func (s Setup) Render() (string, error) {
	if err := s.Validate(); err != nil {
		return "", err
	}
	engine := "DetectionOnly"
	if s.Mode == Block {
		engine = "On"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# crs-setup.conf for forge-waf: %s at paranoia level %d, threshold %d.\n",
		s.Mode, s.ParanoiaLevel, s.InboundAnomalyThreshold)
	fmt.Fprintf(&b, "SecRuleEngine %s\n", engine)
	b.WriteString("SecDefaultAction \"phase:1,log,auditlog,pass\"\n")
	b.WriteString("SecDefaultAction \"phase:2,log,auditlog,pass\"\n")
	setVars := func(id int, vars ...string) {
		fmt.Fprintf(&b, "SecAction \"id:%d,phase:1,pass,t:none,nolog,tag:'OWASP_CRS',ver:'OWASP_CRS/%s'", id,
			strings.TrimPrefix(CRSVersion, "v"))
		for _, v := range vars {
			fmt.Fprintf(&b, ",setvar:'%s'", v)
		}
		b.WriteString("\"\n")
	}
	setVars(900000, fmt.Sprintf("tx.blocking_paranoia_level=%d", s.ParanoiaLevel))
	setVars(900110, fmt.Sprintf("tx.inbound_anomaly_score_threshold=%d", s.InboundAnomalyThreshold),
		"tx.outbound_anomaly_score_threshold=4")
	setVars(900200, "tx.allowed_methods="+allowedMethods)
	setVars(900220, "tx.allowed_request_content_type="+allowedContentTypes)
	// Responses aren't inspected: their rules cost a body buffer on every
	// page and add little for a forge.
	setVars(900500, "tx.crs_skip_response_analysis=1")
	setVars(900990, "tx.crs_setup_version="+setupVersion())
	return b.String(), nil
}

// setupVersion is CRS's tx.crs_setup_version for CRSVersion: v4.31.0 is
// 4310.
func setupVersion() string {
	parts := strings.SplitN(strings.TrimPrefix(CRSVersion, "v"), ".", 3)
	n := make([]int, 3)
	for i := range parts {
		n[i], _ = strconv.Atoi(parts[i])
	}
	return strconv.Itoa(n[0]*1000 + n[1]*10 + n[2])
}

// base is Coraza's recommended configuration with what forge-waf doesn't
// use turned off: response inspection and Coraza's own audit log, which
// the proxy replaces with a redacted JSON line.
const base = `SecRequestBodyAccess On
SecRule REQUEST_HEADERS:Content-Type "^(?:application(?:/soap\+|/)|text/)xml" \
     "id:'200000',phase:1,t:none,t:lowercase,pass,nolog,ctl:requestBodyProcessor=XML"
SecRule REQUEST_HEADERS:Content-Type "^application/json" \
     "id:'200001',phase:1,t:none,t:lowercase,pass,nolog,ctl:requestBodyProcessor=JSON"
SecRule REQUEST_HEADERS:Content-Type "^application/[a-z0-9.-]+[+]json" \
     "id:'200006',phase:1,t:none,t:lowercase,pass,nolog,ctl:requestBodyProcessor=JSON"
SecRequestBodyJsonDepthLimit 1024
SecRequestBodyLimit 13107200
SecRequestBodyInMemoryLimit 131072
SecRequestBodyLimitAction Reject
SecRule REQBODY_ERROR "!@eq 0" \
    "id:'200002',phase:2,t:none,log,deny,status:400,msg:'Failed to parse request body.',severity:2"
SecRule MULTIPART_STRICT_ERROR "!@eq 0" \
    "id:'200003',phase:2,t:none,log,deny,status:400,msg:'Multipart request body failed strict validation.'"
SecResponseBodyAccess Off
SecAuditEngine Off
`

// Set is a rule set directory: file name to contents.
type Set map[string]string

// fileName is a rule file name a ConfigMap key can hold.
var fileName = regexp.MustCompile(`^(?:before|after)-[a-z0-9][a-z0-9._-]*\.conf$`)

// Validate reports a file the set can't hold.
func (s Set) Validate() error {
	for name := range s {
		if name != SetupFile && !fileName.MatchString(name) {
			return fmt.Errorf("rule file %q is not %s, %s<name>%s or %s<name>%s",
				name, SetupFile, BeforePrefix, Ext, AfterPrefix, Ext)
		}
	}
	return nil
}

// ReadDir reads the rule set in dir, as a ConfigMap volume holds it: the
// regular files at the top, following symlinks, skipping the ..data
// directories the kubelet swaps.
func ReadDir(dir string) (Set, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	s := Set{}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		st, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !st.Mode().IsRegular() {
			continue
		}
		b, err := os.ReadFile(p) // #nosec G304 -- the rules directory is the proxy's own mount
		if err != nil {
			return nil, err
		}
		s[e.Name()] = string(b)
	}
	return s, nil
}

// Hash identifies the set's contents. The operator computes it from the
// ConfigMap it writes and the proxy reports it for the set it loaded, so
// the two show whether a change has reached the proxy.
func (s Set) Hash() string {
	names := s.names()
	h := sha256.New()
	for _, n := range names {
		h.Write([]byte(n))
		h.Write([]byte{0})
		h.Write([]byte(s[n]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func (s Set) names() []string {
	names := make([]string, 0, len(s))
	for n := range s {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (s Set) withPrefix(prefix string) []string {
	var out []string
	for _, n := range s.names() {
		if strings.HasPrefix(n, prefix) && strings.HasSuffix(n, Ext) {
			out = append(out, n)
		}
	}
	return out
}

// Options are what a compile needs besides the set.
type Options struct {
	// Setup is used when the set has no crs-setup.conf. Zero means
	// DefaultSetup.
	Setup *Setup
	// ErrorCallback is called for every logged rule match.
	ErrorCallback func(types.MatchedRule)
}

// Directives is the whole configuration, as Include lines resolved
// against the set's filesystem.
func (s Set) Directives(opts Options) (string, error) {
	if err := s.Validate(); err != nil {
		return "", err
	}
	var b strings.Builder
	include := func(name string) { fmt.Fprintf(&b, "Include %s\n", name) }
	include("@forge/base.conf")
	if _, ok := s[SetupFile]; ok {
		include("rules/" + SetupFile)
	} else {
		setup := DefaultSetup()
		if opts.Setup != nil {
			setup = *opts.Setup
		}
		if err := setup.Validate(); err != nil {
			return "", err
		}
		include("@forge/" + SetupFile)
	}
	include("@forge/plugins/" + Plugin + "-config.conf")
	// The user's exclusions come before the plugin's, so they can turn it
	// off; both only change what CRS inspects later.
	for _, n := range s.withPrefix(BeforePrefix) {
		include("rules/" + n)
	}
	include("@forge/plugins/" + Plugin + "-before.conf")
	crsFiles, err := fs.Glob(crs.FS, "@owasp_crs/REQUEST-*.conf")
	if err != nil {
		return "", err
	}
	for _, f := range crsFiles {
		include(f)
	}
	include("@forge/plugins/" + Plugin + "-after.conf")
	for _, n := range s.withPrefix(AfterPrefix) {
		include("rules/" + n)
	}
	return b.String(), nil
}

// Compile builds a WAF from the set. An error names the file it is in
// where Coraza reports one.
func (s Set) Compile(opts Options) (coraza.WAF, error) {
	directives, err := s.Directives(opts)
	if err != nil {
		return nil, err
	}
	setup := DefaultSetup()
	if opts.Setup != nil {
		setup = *opts.Setup
	}
	root, err := newRootFS(s, setup)
	if err != nil {
		return nil, err
	}
	cfg := coraza.NewWAFConfig().WithRootFS(root).WithDirectives(directives)
	if opts.ErrorCallback != nil {
		cfg = cfg.WithErrorCallback(opts.ErrorCallback)
	}
	waf, err := coraza.NewWAF(cfg)
	if err != nil {
		return nil, fmt.Errorf("%scompiling the rules: %w", s.culprit(opts), err)
	}
	return waf, nil
}

// culprit names the file a failed compile comes from, as "file: ".
// Coraza reports errors in included files without their names, so each
// file is compiled on its own, with crs-setup.conf and nothing else of the
// set, until one fails. It is empty when no single file fails alone.
func (s Set) culprit(opts Options) string {
	opts.ErrorCallback = nil
	names := s.names()
	if _, ok := s[SetupFile]; ok {
		names = append([]string{SetupFile}, s.withPrefix(BeforePrefix)...)
		names = append(names, s.withPrefix(AfterPrefix)...)
	}
	for _, n := range names {
		one := Set{n: s[n]}
		if setup, ok := s[SetupFile]; ok && n != SetupFile {
			one[SetupFile] = setup
		}
		if _, err := one.compileOnly(opts); err != nil {
			return n + ": "
		}
	}
	return ""
}

// compileOnly compiles without naming a culprit.
func (s Set) compileOnly(opts Options) (coraza.WAF, error) {
	directives, err := s.Directives(opts)
	if err != nil {
		return nil, err
	}
	setup := DefaultSetup()
	if opts.Setup != nil {
		setup = *opts.Setup
	}
	root, err := newRootFS(s, setup)
	if err != nil {
		return nil, err
	}
	return coraza.NewWAF(coraza.NewWAFConfig().WithRootFS(root).WithDirectives(directives))
}

// rootFS is what Include resolves against: CRS's files under @owasp_crs,
// forge-waf's own under @forge, and the set's under rules/.
type rootFS struct {
	set   Set
	forge map[string]string
}

func newRootFS(s Set, setup Setup) (rootFS, error) {
	rendered, err := setup.Render()
	if err != nil {
		return rootFS{}, err
	}
	forge := map[string]string{"base.conf": base, SetupFile: rendered}
	for _, part := range []string{"config", "before", "after"} {
		name := Plugin + "-" + part + ".conf"
		b, err := pluginFS.ReadFile("plugin/" + name)
		if err != nil {
			return rootFS{}, err
		}
		forge["plugins/"+name] = string(b)
	}
	return rootFS{set: s, forge: forge}, nil
}

func (r rootFS) ReadFile(name string) ([]byte, error) {
	switch {
	case strings.Contains(name, "@owasp_crs/") || strings.Contains(name, "@crs-setup"):
		return fs.ReadFile(crs.FS, name)
	case strings.Contains(name, "@forge/"):
		rest := name[strings.LastIndex(name, "@forge/")+len("@forge/"):]
		if c, ok := r.forge[rest]; ok {
			return []byte(c), nil
		}
	case strings.HasPrefix(path.Clean(name), "rules/"):
		if c, ok := r.set[strings.TrimPrefix(path.Clean(name), "rules/")]; ok {
			return []byte(c), nil
		}
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

func (r rootFS) Open(name string) (fs.File, error) {
	if strings.Contains(name, "@owasp_crs") {
		return crs.FS.Open(name)
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: errors.ErrUnsupported}
}

// Glob serves CRS's own globs; the rest of the set is included by name.
func (r rootFS) Glob(pattern string) ([]string, error) {
	return fs.Glob(crs.FS, pattern)
}
