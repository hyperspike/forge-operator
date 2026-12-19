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

package proxy

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/corazawaf/coraza/v3"
	"github.com/corazawaf/coraza/v3/experimental"
	"github.com/corazawaf/coraza/v3/types"

	"hyperspike.io/forge-operator/waf/rules"
)

// loaded is one compiled rule set.
type loaded struct {
	waf  coraza.WAF
	hash string
	at   time.Time
}

// Engine holds the rule set requests are inspected with. Load swaps in a
// new one atomically: requests already in flight finish with the set they
// started with.
type Engine struct {
	// Observe, if set before the first Load, is called with every logged
	// rule match, as Coraza's error log would have it.
	Observe func(types.MatchedRule)

	setup   rules.Setup
	metrics *Metrics

	current atomic.Pointer[loaded]
	// records are the in-flight requests' records, by transaction ID, for
	// the error callback to add matches to.
	records sync.Map
}

// NewEngine returns an Engine with no rules loaded. setup is used for
// rule sets without a crs-setup.conf.
func NewEngine(setup rules.Setup, m *Metrics) *Engine {
	return &Engine{setup: setup, metrics: m}
}

// Load compiles s and, if it compiles, makes it the rule set new requests
// use. On an error the previous set stays.
func (e *Engine) Load(s rules.Set) error {
	setup := e.setup
	waf, err := s.Compile(rules.Options{Setup: &setup, ErrorCallback: e.matched})
	if err != nil {
		e.metrics.reloadErrors.Inc()
		return err
	}
	l := &loaded{waf: waf, hash: s.Hash(), at: time.Now()}
	old := e.current.Swap(l)
	e.metrics.rulesLoaded(l.hash, l.at)
	// Closing releases the old set's memoized patterns. Requests in flight
	// hold their own references, which Coraza keeps valid.
	if old != nil {
		if c, ok := old.waf.(experimental.WAFCloser); ok {
			_ = c.Close()
		}
	}
	return nil
}

// Hash is the loaded rule set's hash, empty before the first load.
func (e *Engine) Hash() string {
	if l := e.current.Load(); l != nil {
		return l.hash
	}
	return ""
}

// Ready reports whether a rule set is loaded.
func (e *Engine) Ready() bool { return e.current.Load() != nil }

// matched is Coraza's error callback: it runs for every rule match that
// logs, and files it with its request.
func (e *Engine) matched(rule types.MatchedRule) {
	if e.Observe != nil {
		e.Observe(rule)
	}
	if r, ok := e.records.Load(rule.TransactionID()); ok {
		r.(*record).add(rule)
	}
}

// begin starts a record for a request and returns the WAF to inspect it
// with: the loaded set, wrapped so its transaction carries the record's ID
// and reports back to it.
func (e *Engine) begin() (*record, coraza.WAF) {
	l := e.current.Load()
	r := &record{id: newID(), start: time.Now()}
	e.records.Store(r.id, r)
	return r, &recordingWAF{waf: l.waf, rec: r}
}

// end forgets a request's record.
func (e *Engine) end(r *record) { e.records.Delete(r.id) }

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// record is what one request's inspection found.
type record struct {
	id    string
	start time.Time

	mu          sync.Mutex
	rules       []types.MatchedRule
	interrupted *types.Interruption
	inspected   time.Duration
	bodyRead    bool
}

func (r *record) add(rule types.MatchedRule) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rules = append(r.rules, rule)
}

func (r *record) snapshot() ([]types.MatchedRule, *types.Interruption, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]types.MatchedRule(nil), r.rules...), r.interrupted, r.inspected
}

// recordingWAF gives each transaction the record's ID, and wraps it so the
// record learns when inspection ended and how.
type recordingWAF struct {
	waf coraza.WAF
	rec *record
}

func (w *recordingWAF) NewTransaction() types.Transaction {
	return &recordingTx{Transaction: w.waf.NewTransactionWithID(w.rec.id), rec: w.rec}
}

func (w *recordingWAF) NewTransactionWithID(string) types.Transaction { return w.NewTransaction() }

func (w *recordingWAF) NewTransactionWithOptions(o experimental.Options) types.Transaction {
	o.ID = w.rec.id
	if ow, ok := w.waf.(experimental.WAFWithOptions); ok {
		return &recordingTx{Transaction: ow.NewTransactionWithOptions(o), rec: w.rec}
	}
	return w.NewTransaction()
}

// recordingTx is a transaction that tells its record when the request
// phases are done and how they ended.
type recordingTx struct {
	types.Transaction
	rec  *record
	done bool
}

func (t *recordingTx) finishInspection() {
	if t.done {
		return
	}
	t.done = true
	t.rec.mu.Lock()
	t.rec.inspected = time.Since(t.rec.start)
	t.rec.interrupted = t.Interruption()
	t.rec.bodyRead = t.IsRequestBodyAccessible()
	t.rec.mu.Unlock()
}

func (t *recordingTx) ProcessRequestHeaders() *types.Interruption {
	it := t.Transaction.ProcessRequestHeaders()
	if it != nil {
		t.finishInspection()
	}
	return it
}

func (t *recordingTx) ProcessRequestBody() (*types.Interruption, error) {
	it, err := t.Transaction.ProcessRequestBody()
	t.finishInspection()
	return it, err
}

func (t *recordingTx) Close() error {
	// A body over the limit interrupts in ReadRequestBodyFrom, before
	// ProcessRequestBody.
	t.finishInspection()
	if err := t.Transaction.Close(); err != nil {
		slog.Debug("closing a transaction", slog.String("error", err.Error()))
		return err
	}
	return nil
}
