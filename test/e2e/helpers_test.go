package e2e

import (
	"bufio"
	"context"
	"encoding/base64"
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

// kubectl runs kubectl and returns its stdout; stderr goes to the error.
func kubectl(args ...string) (string, error) {
	return kubectlIn("", args...)
}

// kubectlIn runs kubectl with stdin.
func kubectlIn(stdin string, args ...string) (string, error) {
	cmd := exec.Command("kubectl", args...)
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
	kinds := strings.Join([]string{forges, users, orgs, repos, auths, "pods", "statefulsets"}, ",")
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

// portForward forwards a free local port to a Service's port and returns the
// base URL and a function that stops the forward.
func portForward(ns, svc string, port int) (string, func(), error) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "kubectl", "port-forward", "-n", ns,
		"svc/"+svc, fmt.Sprintf("127.0.0.1:0:%d", port)) // #nosec G204 -- test input
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return "", nil, err
	}
	cmd.Stderr = GinkgoWriter
	if err := cmd.Start(); err != nil {
		cancel()
		return "", nil, err
	}
	stop := func() {
		cancel()
		_ = cmd.Wait()
	}
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if m := forwardedPort.FindStringSubmatch(sc.Text()); m != nil {
				found <- m[1]
				break
			}
		}
		_, _ = io.Copy(io.Discard, stdout)
	}()
	select {
	case p := <-found:
		return "http://127.0.0.1:" + p, stop, nil
	case <-time.After(30 * time.Second):
		stop()
		return "", nil, fmt.Errorf("kubectl port-forward to %s/%s didn't start", ns, svc)
	}
}

// getAs requests a forge API path with basic auth and returns the status and
// body.
func getAs(base, path, user, password string) (int, string, error) {
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		return 0, "", err
	}
	req.SetBasicAuth(user, password)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), err
}
