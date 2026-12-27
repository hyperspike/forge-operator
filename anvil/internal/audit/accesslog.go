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

package audit

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
)

// AccessLogTemplate is the forge's [log] ACCESS_LOG_TEMPLATE, which the
// operator writes (internal/controller's accessLogTemplate repeats it).
// Fields are separated by single spaces, and every free-text field is
// query-escaped, so no field holds a space or a line break. urlquery
// rather than printf "%q": the template's Identity and RequestID are
// *string, which printf would print as pointers, while urlquery prints
// what they point to.
const AccessLogTemplate = `{{.Start.UnixNano}} {{urlquery .Ctx.RemoteHost}} {{urlquery .Identity}} ` +
	`{{.Ctx.Req.Method}} {{urlquery .Ctx.Req.URL.RequestURI}} {{.ResponseWriter.Status}} ` +
	`{{urlquery (.ResponseWriter.Header.Get "Location")}} {{urlquery .Ctx.Req.UserAgent}} {{urlquery .RequestID}}`

// accessLogFields is how many fields AccessLogTemplate writes.
const accessLogFields = 9

// Request is one access-log line: a request the forge finished.
type Request struct {
	// Start is when the forge started the request, by the forge's clock.
	Start time.Time
	// Arrived is when anvil read the line, by anvil's.
	Arrived time.Time
	IP      string
	// User is the signed-in user's name, empty for an anonymous request.
	User      string
	Method    string
	URI       string
	Path      string
	Status    int
	Location  string
	UserAgent string
	RequestID string
}

// Origin is the request's audit origin: api under /api/, ui otherwise.
func (r *Request) Origin() string {
	if strings.HasPrefix(r.Path, "/api/") {
		return OriginAPI
	}
	return OriginUI
}

// redactedParams are query parameters whose values anvil never keeps:
// tokens, OAuth codes and state, and passwords.
var redactedParams = []string{"token", "access_token", "code", "state", "password"}

// Line results, for anvil_audit_accesslog_lines_total.
const (
	lineParsed    = "parsed"
	lineMalformed = "malformed"
	lineRedacted  = "redacted"
)

var errMalformed = errors.New("malformed access-log line")

// ParseAccessLine parses a line AccessLogTemplate wrote. redacted reports
// whether a query value was dropped.
func ParseAccessLine(line string, arrived time.Time) (r Request, redacted bool, err error) {
	f := strings.Split(strings.TrimRight(line, "\r\n"), " ")
	if len(f) != accessLogFields {
		return r, false, fmt.Errorf("%w: %d fields", errMalformed, len(f))
	}
	ns, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return r, false, fmt.Errorf("%w: start: %w", errMalformed, err)
	}
	status, err := strconv.Atoi(f[5])
	if err != nil {
		return r, false, fmt.Errorf("%w: status: %w", errMalformed, err)
	}
	var un [accessLogFields]string
	for _, i := range []int{1, 2, 4, 6, 7, 8} {
		if un[i], err = url.QueryUnescape(f[i]); err != nil {
			return r, false, fmt.Errorf("%w: field %d: %w", errMalformed, i, err)
		}
	}
	r = Request{
		Start: time.Unix(0, ns), Arrived: arrived, IP: un[1], User: un[2], Method: f[3],
		Status: status, UserAgent: un[7], RequestID: un[8],
	}
	if r.User == "-" {
		r.User = ""
	}
	if r.RequestID == "-" {
		r.RequestID = ""
	}
	var red bool
	if r.URI, r.Path, red = redactURI(un[4]); red {
		redacted = true
	}
	if r.Location, _, red = redactURI(un[6]); red {
		redacted = true
	}
	return r, redacted, nil
}

// redactURI drops the values of redactedParams from uri's query, and
// returns its path.
func redactURI(uri string) (out, path string, redacted bool) {
	u, err := url.Parse(uri)
	if err != nil {
		// Keep nothing of a URI that doesn't parse: it might hold anything.
		return "", "", uri != ""
	}
	if u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			for _, p := range redactedParams {
				if strings.EqualFold(k, p) {
					q[k] = []string{""}
					redacted = true
				}
			}
		}
		if redacted {
			u.RawQuery = q.Encode()
		}
	}
	return u.String(), u.Path, redacted
}

// AccessLog listens on the Unix socket the forge's access logger dials,
// one line per connection (RECONNECT_ON_MSG), and hands each request to the
// correlator. It is a controller-runtime Runnable.
type AccessLog struct {
	Path       string
	Correlator *Correlator
	Log        logr.Logger
}

// NeedLeaderElection is false: every forge pod has its own access log.
func (*AccessLog) NeedLeaderElection() bool { return false }

// maxLine bounds what anvil reads from one connection.
const maxLine = 64 << 10

func (a *AccessLog) Start(ctx context.Context) error {
	// A socket left by a previous anvil in the same pod blocks the listen.
	if err := os.Remove(a.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "unix", a.Path)
	if err != nil {
		return fmt.Errorf("access log: %w", err)
	}
	// The forge's container runs as another user; the directory is shared
	// by these two containers alone.
	if err := os.Chmod(a.Path, 0o666); err != nil { // #nosec G302 -- an emptyDir only the forge and anvil mount
		_ = l.Close()
		return err
	}
	go func() {
		<-ctx.Done()
		_ = l.Close()
	}()
	a.Log.Info("listening for the forge's access log", "socket", a.Path)
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			a.Log.Error(err, "accepting an access-log connection")
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go a.serve(conn)
	}
}

func (a *AccessLog) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	sc := bufio.NewScanner(io.LimitReader(conn, maxLine))
	sc.Buffer(make([]byte, 0, 4096), maxLine)
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		r, redacted, err := ParseAccessLine(line, time.Now())
		switch {
		case err != nil:
			AccessLogLines.WithLabelValues(lineMalformed).Inc()
			// Not the line: it may hold what redaction would have dropped.
			a.Log.V(1).Info("dropping a malformed access-log line", "error", err.Error())
			continue
		case redacted:
			AccessLogLines.WithLabelValues(lineRedacted).Inc()
		default:
			AccessLogLines.WithLabelValues(lineParsed).Inc()
		}
		a.Correlator.Add(r)
	}
}
