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

// Package hagane is a client for the part of Hagane's API a runner scaler
// uses: the demand for an org's or a repository's runners, just-in-time
// runners, and the runners themselves (Hagane's
// docs/design/runner-autoscaling.md).
package hagane

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Client calls Hagane's API as the holder of a token.
type Client struct {
	base  string
	token string
	// auth, when set, gives the bearer for each request in place of
	// token, such as a JWT-SVID, which lives minutes.
	auth func(context.Context) (string, error)
	http *http.Client
}

// New is a client of the Hagane at baseURL, authenticating with token. ca,
// when not empty, is PEM certificates trusted on top of the system's.
func New(baseURL, token string, ca []byte) (*Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if len(ca) > 0 {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(ca) {
			return nil, errors.New("the CA holds no PEM certificate")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &Client{base: strings.TrimSuffix(baseURL, "/") + "/api/v1", token: token,
		http: &http.Client{Transport: tr, Timeout: 30 * time.Second}}, nil
}

// NewWithAuth is a client of the Hagane at baseURL that authenticates
// with the bearer auth gives for each request, such as a JWT-SVID.
func NewWithAuth(baseURL string, auth func(context.Context) (string, error), ca []byte) (*Client, error) {
	c, err := New(baseURL, "", ca)
	if err != nil {
		return nil, err
	}
	c.auth = auth
	return c, nil
}

// Scope is where runners belong: an org, or one of its repositories.
type Scope struct {
	Org, Repository string
}

func (s Scope) path() string {
	if s.Repository != "" {
		return "/repos/" + url.PathEscape(s.Org) + "/" + url.PathEscape(s.Repository) + "/actions/runners"
	}
	return "/orgs/" + url.PathEscape(s.Org) + "/actions/runners"
}

func (s Scope) String() string {
	if s.Repository != "" {
		return "repository " + s.Org + "/" + s.Repository
	}
	return "org " + s.Org
}

// Error is an answer Hagane gave other than the one asked for.
type Error struct {
	Status int
	Code   string
	Detail string
	// RetryAfter is the answer's Retry-After, as on a 429; 0 if none.
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("hagane: %d %s: %s", e.Status, e.Code, e.Detail)
	}
	return fmt.Sprintf("hagane: %d %s", e.Status, http.StatusText(e.Status))
}

// RateLimited reports whether err is Hagane's 429, and how long it said
// to wait: a minute when it didn't say.
func RateLimited(err error) (time.Duration, bool) {
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusTooManyRequests {
		return 0, false
	}
	if e.RetryAfter <= 0 {
		return time.Minute, true
	}
	return e.RetryAfter, true
}

// IsStatus reports whether err is Hagane answering status.
func IsStatus(err error, status int) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == status
}

// do calls Hagane and decodes its answer into out, unless it is none of
// want, when it is an *Error.
func (c *Client) do(ctx context.Context, method, path string, body, out any, want ...int) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, r)
	if err != nil {
		return err
	}
	bearer := c.token
	if c.auth != nil {
		if bearer, err = c.auth(ctx); err != nil {
			return err
		}
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if !slices.Contains(want, resp.StatusCode) {
		var p struct{ Code, Detail string }
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&p)
		e := &Error{Status: resp.StatusCode, Code: p.Code, Detail: p.Detail}
		if n, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && n > 0 {
			e.RetryAfter = time.Duration(n) * time.Second
		}
		return e
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
}

// Demand is how much work is waiting for runners with some labels.
type Demand struct {
	// Queued jobs a runner with the labels could take now; Held ones wait
	// on a concurrency group or a deployment's approval.
	Queued  int64 `json:"queued"`
	Held    int64 `json:"held"`
	Running int64 `json:"running"`
	// Ceded jobs the labels fit, but that another registered scale set
	// fits more specifically, so they are counted for it.
	Ceded   int64 `json:"ceded"`
	Runners struct {
		Active    int64 `json:"active"`
		Idle      int64 `json:"idle"`
		Offline   int64 `json:"offline"`
		Unstarted int64 `json:"unstarted"`
	} `json:"runners"`
}

// Demand reads the scope's demand for runners of class carrying labels.
// With scaleSet, a scale set registered in the scope (RegisterScaleSet),
// it is that scale set's share: the jobs another live registered scale set
// fits more specifically are counted for it instead (Ceded), and all of
// them while scaleSet's own lease has run out.
func (c *Client) Demand(ctx context.Context, s Scope, class string, labels []string, scaleSet string) (Demand, error) {
	q := url.Values{}
	if class != "" {
		q.Set("class", class)
	}
	for _, l := range labels {
		q.Add("label", l)
	}
	if scaleSet != "" {
		q.Set("scale_set", scaleSet)
	}
	var d Demand
	err := c.do(ctx, http.MethodGet, s.path()+"/demand?"+q.Encode(), nil, &d, http.StatusOK)
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusConflict {
		switch e.Code {
		case "not_registered":
			return d, ErrNotRegistered
		case "not_manager":
			return d, ErrNotManager
		}
	}
	return d, err
}

// ScaleSet is a scale set registered with Hagane, which splits demand
// across every live one of an org and its repositories, whoever runs it.
type ScaleSet struct {
	ID     int64    `json:"id"`
	Name   string   `json:"name"`
	Class  string   `json:"class"`
	Labels []string `json:"labels"`
	// Live while its lease holds; LeaseFrozen while Hagane is read-only,
	// when heartbeats aren't written but leases hold.
	Live           bool      `json:"live"`
	LeaseFrozen    bool      `json:"lease_frozen"`
	LeaseSeconds   int       `json:"lease_seconds"`
	LeaseExpiresAt time.Time `json:"lease_expires_at"`
}

// Registration errors.
var (
	// ErrTaken: another credential registered the name, and its lease is
	// live.
	ErrTaken = errors.New("hagane: another scaler holds the scale set's name")
	// ErrNotManager: another credential manages the scale set now.
	ErrNotManager = errors.New("hagane: another scaler manages the scale set")
	// ErrNotRegistered: Demand named a scale set that isn't registered.
	// (Demand gives ErrNotManager for one another credential manages.)
	ErrNotRegistered = errors.New("hagane: the scale set isn't registered")
)

func (s Scope) scaleSetsPath() string {
	if s.Repository != "" {
		return "/repos/" + url.PathEscape(s.Org) + "/" + url.PathEscape(s.Repository) + "/actions/runner-scale-sets"
	}
	return "/orgs/" + url.PathEscape(s.Org) + "/actions/runner-scale-sets"
}

// RegisterScaleSet registers the scale set name in the scope, or updates
// its class and labels, with a lease of lease it must renew
// (HeartbeatScaleSet). ErrTaken when another credential holds the name.
func (c *Client) RegisterScaleSet(ctx context.Context, s Scope, name, class string, labels []string, lease time.Duration) (ScaleSet, error) {
	body := map[string]any{"name": name, "labels": labels, "lease_seconds": int(lease.Seconds())}
	if class != "" {
		body["class"] = class
	}
	var out ScaleSet
	err := c.do(ctx, http.MethodPost, s.scaleSetsPath(), body, &out, http.StatusCreated, http.StatusOK)
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusConflict && e.Code == "taken" {
		return out, fmt.Errorf("%w: %s", ErrTaken, e.Detail)
	}
	return out, err
}

// HeartbeatScaleSet renews scale set id's lease, for lease from now.
// ErrNotManager when another credential manages it now; a 404 when it was
// removed.
func (c *Client) HeartbeatScaleSet(ctx context.Context, s Scope, id int64, lease time.Duration) (ScaleSet, error) {
	var out ScaleSet
	err := c.do(ctx, http.MethodPost, s.scaleSetsPath()+"/"+strconv.FormatInt(id, 10)+"/heartbeat",
		map[string]any{"lease_seconds": int(lease.Seconds())}, &out, http.StatusOK)
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusConflict && e.Code == "not_manager" {
		return out, ErrNotManager
	}
	return out, err
}

// DeleteScaleSet deregisters scale set id; one already gone is no error.
func (c *Client) DeleteScaleSet(ctx context.Context, s Scope, id int64) error {
	err := c.do(ctx, http.MethodDelete, s.scaleSetsPath()+"/"+strconv.FormatInt(id, 10), nil, nil, http.StatusNoContent)
	if IsStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// Runner is a runner as Hagane lists it.
type Runner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"` // active, idle or offline
	Jit    bool   `json:"jit"`
}

// Runner statuses.
const (
	RunnerActive  = "active"
	RunnerIdle    = "idle"
	RunnerOffline = "offline"
)

// Runners lists every runner of the scope.
func (c *Client) Runners(ctx context.Context, s Scope) ([]Runner, error) {
	var all []Runner
	cursor := ""
	for range 1000 { // 100 a page: far more runners than a scope may have
		q := url.Values{"limit": {"100"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var page struct {
			Items      []Runner `json:"items"`
			NextCursor string   `json:"next_cursor"`
		}
		if err := c.do(ctx, http.MethodGet, s.path()+"?"+q.Encode(), nil, &page, http.StatusOK); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.NextCursor == "" {
			return all, nil
		}
		cursor = page.NextCursor
	}
	return nil, errors.New("hagane: the runner list didn't end")
}

// JitRunner is a runner made just in time, with its credential.
type JitRunner struct {
	Runner Runner `json:"runner"`
	UUID   string `json:"uuid"`
	Token  string `json:"token"`
	URL    string `json:"url"`
	// EncodedJitConfig is a gitea-runner .runner file, base64.
	EncodedJitConfig string    `json:"encoded_jit_config"`
	StartBy          time.Time `json:"start_by"`
}

// CreateJitRunner makes a one-job runner in the scope, with labels pinned,
// that must first connect within startWithin.
func (c *Client) CreateJitRunner(ctx context.Context, s Scope, name, class string, labels []string,
	startWithin time.Duration) (JitRunner, error) {
	body := map[string]any{"name": name, "labels": labels, "start_within": int(startWithin.Seconds())}
	if class != "" {
		body["class"] = class
	}
	var j JitRunner
	err := c.do(ctx, http.MethodPost, s.path()+"/generate-jitconfig", body, &j, http.StatusCreated)
	return j, err
}

// ErrBusy is DeleteIdleRunner's answer for a runner running a job.
var ErrBusy = errors.New("hagane: the runner is running a job")

// DeleteIdleRunner removes a runner unless it is running a job (ErrBusy).
// A runner already gone is no error.
func (c *Client) DeleteIdleRunner(ctx context.Context, s Scope, id int64) error {
	err := c.do(ctx, http.MethodDelete, s.path()+"/"+strconv.FormatInt(id, 10)+"?if_idle=true", nil, nil, http.StatusNoContent)
	switch {
	case IsStatus(err, http.StatusNotFound):
		return nil
	case IsStatus(err, http.StatusConflict):
		return ErrBusy
	}
	return err
}

// DeleteRunner removes a runner, cancelling the job it runs. A runner
// already gone is no error.
func (c *Client) DeleteRunner(ctx context.Context, s Scope, id int64) error {
	err := c.do(ctx, http.MethodDelete, s.path()+"/"+strconv.FormatInt(id, 10), nil, nil, http.StatusNoContent)
	if IsStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// RotatedToken is the scaler's new token, and when the one it replaces
// stops working.
type RotatedToken struct {
	ID                string    `json:"id"`
	Token             string    `json:"token"`
	ExpiresAt         time.Time `json:"expires_at"`
	PreviousID        string    `json:"previous_id"`
	PreviousExpiresAt time.Time `json:"previous_expires_at"`
}

// Rotate answers for RotateToken.
var (
	// ErrSuperseded: the token was rotated before, and its successor has
	// been used; only the successor rotates.
	ErrSuperseded = errors.New("hagane: the token was rotated, and its successor is in use")
	// ErrNotRotatable: the token isn't a bot's, so it doesn't rotate itself.
	ErrNotRotatable = errors.New("hagane: only a bot's token rotates itself")
)

// RotateToken swaps the client's token for a new one living expiresIn (0:
// as long as the old one did), which it returns. The old one keeps working
// for a short overlap, or until RevokePreviousToken. The client goes on
// using the old token; use the new one with WithToken.
func (c *Client) RotateToken(ctx context.Context, s Scope, expiresIn time.Duration) (RotatedToken, error) {
	body := map[string]any{}
	if expiresIn > 0 {
		body["expires_in"] = int(expiresIn.Seconds())
	}
	var t RotatedToken
	err := c.do(ctx, http.MethodPost, s.path()+"/scaler-token/rotate", body, &t, http.StatusCreated)
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusConflict {
		switch e.Code {
		case "superseded":
			return t, ErrSuperseded
		case "not_rotatable":
			return t, ErrNotRotatable
		}
	}
	return t, err
}

// RevokePreviousToken revokes the token the client's own was rotated from.
// One already gone is no error.
func (c *Client) RevokePreviousToken(ctx context.Context, s Scope) error {
	err := c.do(ctx, http.MethodDelete, s.path()+"/scaler-token/previous", nil, nil, http.StatusNoContent)
	if IsStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// WithToken is a copy of the client that authenticates with token.
func (c *Client) WithToken(token string) *Client {
	cp := *c
	cp.token = token
	cp.auth = nil
	return &cp
}
