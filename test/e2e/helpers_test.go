package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
)

// kubeContext is the kubeconfig context the suite checked in BeforeSuite.
// Every kubectl call names it, so switching the current context while the
// suite runs doesn't send its namespaces and deletes to another cluster.
var kubeContext string

// withContext puts --context kubeContext before args, once it is set.
func withContext(args []string) []string {
	if kubeContext == "" {
		return args
	}
	return append([]string{"--context", kubeContext}, args...)
}

// kubectl runs kubectl and returns its stdout; stderr goes to the error.
func kubectl(args ...string) (string, error) {
	return kubectlIn("", args...)
}

// kubectlIn runs kubectl with stdin.
func kubectlIn(stdin string, args ...string) (string, error) {
	args = withContext(args)
	cmd := exec.Command("kubectl", args...) // #nosec G204 -- test input
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	_, _ = fmt.Fprintf(GinkgoWriter, "running: kubectl %s\n", strings.Join(args, " "))
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}
	return string(out), nil
}

// kubectlGet runs kubectl get.
func kubectlGet(args ...string) (string, error) {
	return kubectl(append([]string{"get"}, args...)...)
}

// apply applies a manifest in a namespace.
func apply(ns, manifest string) error {
	_, err := kubectlIn(manifest, "apply", "-n", ns, "-f", "-")
	return err
}

// waitReady waits for an object's Ready condition.
func waitReady(ns, obj string, timeout time.Duration) error {
	_, err := kubectl("wait", obj, "-n", ns, "--for=condition=Ready", "--timeout="+timeout.String())
	return err
}

// jsonpath reads a field of an object.
func jsonpath(ns, obj, path string) (string, error) {
	out, err := kubectl("get", obj, "-n", ns, "-o", "jsonpath={"+path+"}")
	return strings.TrimSpace(out), err
}

// secretValue reads and decodes one key of a Secret.
func secretValue(ns, name, key string) (string, error) {
	enc, err := jsonpath(ns, "secret/"+name, ".data."+key)
	if err != nil {
		return "", err
	}
	dec, err := base64.StdEncoding.DecodeString(enc)
	return string(dec), err
}

// dumpNamespace writes what's in a namespace, and the operator's recent log,
// to the Ginkgo output, for a failed spec.
func dumpNamespace(ns string) {
	kinds := strings.Join([]string{forges, users, orgs, repos, auths, runners, "pods", "statefulsets"}, ",")
	for _, args := range [][]string{
		{"get", kinds, "-n", ns, "-o", "wide"},
		{"get", "events", "-n", ns, "--sort-by=.lastTimestamp"},
		{"logs", "-n", operatorNamespace, "deployment/" + operatorDeployment, "--tail=200"},
	} {
		out, err := kubectl(args...)
		_, _ = fmt.Fprintf(GinkgoWriter, "%s\n%v\n", out, err)
	}
}

// keep reports whether E2E_KEEP asks to leave the test namespaces in place,
// to look at after a run.
func keep() bool {
	return os.Getenv("E2E_KEEP") != ""
}

// forwardedPort matches kubectl port-forward's first line,
// "Forwarding from 127.0.0.1:43211 -> 3000".
var forwardedPort = regexp.MustCompile(`Forwarding from 127\.0\.0\.1:(\d+)`)

// portForward forwards a free local port to a Service's HTTP port, 80
// without spec.tls, and returns the base URL and a function that stops the
// forward.
func portForward(ns, svc string) (string, func(), error) {
	ctx, cancel := context.WithCancel(context.Background())
	// kubectl takes the port as [LOCAL]:REMOTE; an empty LOCAL picks a free
	// port, and the address is a flag of its own.
	cmd := exec.CommandContext(ctx, "kubectl", withContext([]string{"port-forward", "-n", ns, "--address", "127.0.0.1",
		"svc/" + svc, ":80"})...) // #nosec G204 -- test input
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return "", nil, err
	}
	var stderr strings.Builder
	cmd.Stderr = io.MultiWriter(GinkgoWriter, &stderr)
	if err := cmd.Start(); err != nil {
		cancel()
		return "", nil, err
	}
	stop := func() {
		cancel()
		_ = cmd.Wait()
	}
	found := make(chan string, 1)
	// ended closes when kubectl closes its stdout: it has exited, or is
	// about to, without forwarding.
	ended := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if m := forwardedPort.FindStringSubmatch(sc.Text()); m != nil {
				found <- m[1]
				_, _ = io.Copy(io.Discard, stdout)
				return
			}
		}
		close(ended)
	}()
	select {
	case p := <-found:
		return "http://127.0.0.1:" + p, stop, nil
	case <-ended:
		err := cmd.Wait()
		cancel()
		return "", nil, fmt.Errorf("kubectl port-forward to %s/%s exited: %v: %s",
			ns, svc, err, strings.TrimSpace(stderr.String()))
	case <-time.After(30 * time.Second):
		stop()
		return "", nil, fmt.Errorf("kubectl port-forward to %s/%s didn't start: %s",
			ns, svc, strings.TrimSpace(stderr.String()))
	}
}

// cleanup deletes a test namespace. The managed resources go first, while
// the forge is still up to let their finalizers delete them from it; any
// whose finalizer can't finish, because the forge is already gone, lose
// their finalizers so the namespace doesn't hang terminating.
func cleanup(ns string) {
	managed := strings.Join([]string{runners, repos, orgs, users, auths}, ",")
	if _, err := kubectl("delete", managed, "--all", "-n", ns, "--wait=true", "--timeout=2m"); err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "deleting managed resources in %s: %v\n", ns, err)
		left, _ := kubectl("get", managed, "-n", ns, "-o", "name")
		for obj := range strings.FieldsSeq(left) {
			_, _ = kubectl("patch", obj, "-n", ns, "--type=merge", "-p", `{"metadata":{"finalizers":null}}`)
		}
	}
	_, _ = kubectl("delete", "namespace", ns, "--ignore-not-found", "--wait=true", "--timeout=5m")
}

// getAs requests a forge API path with basic auth and returns the status and
// body.
func getAs(base, path, user, password string) (int, string, error) {
	return requestAs(http.MethodGet, base+path, user, password, nil)
}

// requestAs sends a request with basic auth, and body, if not nil, as JSON,
// and returns the status and body.
func requestAs(method, url, user, password string, body any) (int, string, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, "", err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		return 0, "", err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.SetBasicAuth(user, password)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(got), err
}
