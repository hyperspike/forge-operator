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
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
)

const (
	// standbyInterval is how often the feed tells Postgres its position.
	standbyInterval = 10 * time.Second
	// reportInterval is how often the status is written while it holds
	// still, to keep its last confirmed position current.
	reportInterval = time.Minute
	// lagInterval is how often the slot's retained WAL is measured.
	lagInterval = 30 * time.Second
	// lagThreshold is the share of max_slot_wal_keep_size past which the
	// status is SlotLagging.
	lagThreshold = 0.8
	maxBackoff   = time.Minute
	// duplicateObject is Postgres's SQLSTATE for a slot that exists.
	duplicateObject = "42710"
)

// Feed streams the forge's allowlisted row changes from a logical
// replication slot and writes them as audit events. It runs as a
// controller-runtime Runnable beside anvil's controllers.
type Feed struct {
	Schema   *Schema
	Config   Config
	Sink     Sink
	Reporter Reporter
	// Correlator attributes events to the access log's requests and makes
	// sign-in events; nil leaves events as the feed alone attributes them.
	Correlator *Correlator
	Log        logr.Logger

	status     Status
	lastReport time.Time
	streaming  time.Time
	lagging    bool
}

// degradedAfter is how long the access log may stay quiet before the
// status is Degraded. The kubelet's probes alone make a line every few
// seconds, so silence means the forge can't reach anvil's socket.
const degradedAfter = 5 * time.Minute

// held transactions wait for the correlation window; an entry without
// events only keeps its place in the order positions are confirmed in.
type heldTx struct {
	end      pglogrepl.LSN
	commit   time.Time
	received time.Time
	events   []held
}

// NeedLeaderElection is false: anvil runs one per forge pod.
func (f *Feed) NeedLeaderElection() bool { return false }

// Start runs the feed until ctx ends, reconnecting after errors. The
// forge never waits on it: a failure costs audit events, which wait in
// the slot, not availability.
func (f *Feed) Start(ctx context.Context) error {
	if f.Reporter == nil {
		f.Reporter = &nopReporter{}
	}
	if s, err := f.Reporter.Load(ctx); err != nil {
		f.Log.Error(err, "reading the audit status")
	} else {
		f.status = s
	}
	f.setState(ctx, StatePending, "connecting to the database")
	backoff := time.Second
	for {
		started := time.Now()
		err := f.run(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, errNoCredentials) {
			f.setState(ctx, StatePending, err.Error())
		} else {
			f.Log.Error(err, "audit change feed stopped; retrying")
			f.setState(ctx, StateError, err.Error())
		}
		if time.Since(started) > maxBackoff {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// setState records a state and reports it if it changed, or if the last
// report is old.
func (f *Feed) setState(ctx context.Context, state, msg string) {
	changed := f.status.State != state || f.status.Message != msg
	f.status.State, f.status.Message = state, msg
	f.report(ctx, changed)
}

func (f *Feed) report(ctx context.Context, force bool) {
	if !force && time.Since(f.lastReport) < reportInterval {
		return
	}
	f.status.Updated = time.Now().UTC()
	if err := f.Reporter.Report(ctx, f.status); err != nil {
		f.Log.Error(err, "reporting the audit status")
		return
	}
	f.lastReport = time.Now()
	if src, ok := f.Reporter.(botSource); ok && f.Correlator != nil {
		if bots, err := src.Bots(ctx); err != nil {
			f.Log.Error(err, "reading the forge's bot users")
		} else {
			f.Correlator.SetBots(bots)
		}
	}
}

// run connects, prepares the database and the slot, and streams until an
// error.
func (f *Feed) run(ctx context.Context) error {
	user, pass, err := f.Config.credentials()
	if err != nil {
		return err
	}

	owner, err := pgx.Connect(ctx, f.Config.dsn(f.Config.OwnerUser, f.Config.OwnerPassword, false))
	if err != nil {
		return fmt.Errorf("connecting as the forge's role: %w", err)
	}
	missing, err := f.Schema.prepare(ctx, owner, f.Config.Publication, user)
	_ = owner.Close(ctx)
	f.status.Missing = missing
	if err != nil {
		return err
	}

	conn, err := pgx.Connect(ctx, f.Config.dsn(user, pass, false))
	if err != nil {
		return fmt.Errorf("connecting as the audit role: %w", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	repl, err := pgconn.Connect(ctx, f.Config.dsn(user, pass, true))
	if err != nil {
		return fmt.Errorf("opening the replication connection: %w", err)
	}
	defer func() { _ = repl.Close(context.Background()) }()

	if err := f.ensureSlot(ctx, conn, repl); err != nil {
		return err
	}
	if err := pglogrepl.StartReplication(ctx, repl, f.Config.Slot, 0, pglogrepl.StartReplicationOptions{
		PluginArgs: []string{
			"proto_version '2'",
			"publication_names '" + f.Config.Publication + "'",
			"messages 'true'",
		},
	}); err != nil {
		return fmt.Errorf("starting replication from slot %s: %w", f.Config.Slot, err)
	}
	f.Log.Info("audit change feed streaming", "slot", f.Config.Slot, "missing", missing)
	f.streaming = time.Now()
	f.lagging = false
	f.setHealth(ctx)
	return f.stream(ctx, conn, repl)
}

// ensureSlot creates the slot if it is missing, or invalidated past
// max_slot_wal_keep_size. When the feed had confirmed a position before,
// the changes since it are lost, and a gap event says so.
func (f *Feed) ensureSlot(ctx context.Context, conn *pgx.Conn, repl *pgconn.PgConn) error {
	var walStatus *string
	err := conn.QueryRow(ctx, `SELECT wal_status FROM pg_replication_slots WHERE slot_name = $1`, f.Config.Slot).Scan(&walStatus)
	reason := ""
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		reason = "its replication slot was missing"
	case err != nil:
		return fmt.Errorf("reading slot %s: %w", f.Config.Slot, err)
	case walStatus != nil && *walStatus == "lost":
		reason = "its replication slot was invalidated, having retained more WAL than max_slot_wal_keep_size"
		if err := pglogrepl.DropReplicationSlot(ctx, repl, f.Config.Slot, pglogrepl.DropReplicationSlotOptions{}); err != nil {
			return fmt.Errorf("dropping invalidated slot %s: %w", f.Config.Slot, err)
		}
	default:
		return nil
	}
	_, err = pglogrepl.CreateReplicationSlot(ctx, repl, f.Config.Slot, "pgoutput", pglogrepl.CreateReplicationSlotOptions{
		Mode:           pglogrepl.LogicalReplication,
		SnapshotAction: "NOEXPORT_SNAPSHOT",
		Failover:       f.Config.Failover,
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == duplicateObject {
		// Patroni creates a permanent slot itself, and may have won.
		return nil
	}
	if err != nil {
		return fmt.Errorf("creating slot %s: %w", f.Config.Slot, err)
	}
	f.Log.Info("created the audit replication slot", "slot", f.Config.Slot, "failover", f.Config.Failover)
	if f.status.LastConfirmed == nil {
		return nil
	}
	return f.Sink.Write([]Event{gapEvent(f.Schema.Forge, reason, *f.status.LastConfirmed, time.Now())})
}

// stream decodes the replication stream until an error, writing each
// committed transaction's events before confirming its position, so
// delivery is at least once.
func (f *Feed) stream(ctx context.Context, conn *pgx.Conn, repl *pgconn.PgConn) error {
	dec := newDecoder(f.Schema)
	names := newNameCache(ctx, conn)
	var confirmed pglogrepl.LSN
	var nextStandby, nextLag time.Time
	var pending []heldTx
	for {
		now := time.Now()
		if f.Correlator != nil {
			var err error
			if pending, confirmed, err = f.flush(pending, confirmed, now, names); err != nil {
				return err
			}
		}
		if !now.Before(nextLag) {
			f.checkLag(ctx, conn)
			nextLag = now.Add(lagInterval)
		}
		if !now.Before(nextStandby) {
			if confirmed > 0 {
				if err := pglogrepl.SendStandbyStatusUpdate(ctx, repl, pglogrepl.StandbyStatusUpdate{
					WALWritePosition: confirmed,
					WALFlushPosition: confirmed,
					WALApplyPosition: confirmed,
				}); err != nil {
					return fmt.Errorf("confirming position %s: %w", confirmed, err)
				}
				t := now.UTC()
				f.status.LastConfirmed, f.status.LastConfirmedLSN = &t, confirmed.String()
			}
			f.report(ctx, false)
			nextStandby = now.Add(standbyInterval)
		}

		deadline := nextStandby
		if f.Correlator != nil {
			// Held events and sign-ins come due without a message.
			if soon := now.Add(time.Second); soon.Before(deadline) {
				deadline = soon
			}
		}
		rctx, cancel := context.WithDeadline(ctx, deadline)
		raw, err := repl.ReceiveMessage(rctx)
		cancel()
		if err != nil {
			if pgconn.Timeout(err) && ctx.Err() == nil {
				continue
			}
			return err
		}
		switch m := raw.(type) {
		case *pgproto3.ErrorResponse:
			return fmt.Errorf("replication: %s", m.Message)
		case *pgproto3.CopyData:
			if len(m.Data) == 0 {
				continue
			}
			switch m.Data[0] {
			case pglogrepl.PrimaryKeepaliveMessageByteID:
				pkm, err := pglogrepl.ParsePrimaryKeepaliveMessage(m.Data[1:])
				if err != nil {
					return err
				}
				// Outside a transaction everything up to the server's end
				// has been delivered or isn't audited, so confirming it
				// lets the slot release WAL other tables wrote.
				if dec.tx == nil && len(pending) == 0 && pkm.ServerWALEnd > confirmed {
					confirmed = pkm.ServerWALEnd
				}
				if pkm.ReplyRequested {
					nextStandby = time.Time{}
				}
			case pglogrepl.XLogDataByteID:
				xld, err := pglogrepl.ParseXLogData(m.Data[1:])
				if err != nil {
					return err
				}
				msg, err := pglogrepl.ParseV2(xld.WALData, false)
				if err != nil {
					return fmt.Errorf("decoding at %s: %w", xld.WALStart, err)
				}
				tx, err := dec.handle(msg)
				if err != nil {
					return err
				}
				if tx == nil {
					continue
				}
				if pending, confirmed, err = f.committed(tx, names, pending, confirmed); err != nil {
					return err
				}
			}
		}
	}
}

// checkLag measures the WAL the slot retains, and reports SlotLagging past
// the threshold.
func (f *Feed) checkLag(ctx context.Context, conn *pgx.Conn) {
	var lag int64
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := conn.QueryRow(qctx, `SELECT COALESCE(pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn), 0)::bigint
		FROM pg_replication_slots WHERE slot_name = $1`, f.Config.Slot).Scan(&lag); err != nil {
		f.Log.Error(err, "measuring the audit slot's lag")
		return
	}
	slotLagBytes.Set(float64(lag))
	f.status.LagBytes = lag
	f.lagging = f.Config.WALKeepBytes > 0 && float64(lag) > lagThreshold*float64(f.Config.WALKeepBytes)
	f.setHealth(ctx)
}

// setHealth reports the state of a streaming feed, worst first: the slot
// lagging, the schema drifting, the access log quiet, or all well.
func (f *Feed) setHealth(ctx context.Context) {
	if f.Correlator != nil {
		if last := f.Correlator.LastLine(); !last.IsZero() {
			t := last.UTC()
			f.status.AccessLogLast = &t
		}
	}
	switch {
	case f.lagging:
		f.setState(ctx, StateSlotLagging, fmt.Sprintf(
			"the slot retains %d bytes of WAL, over %.0f%% of max_slot_wal_keep_size (%d)",
			f.status.LagBytes, lagThreshold*100, f.Config.WALKeepBytes))
	case len(f.status.Missing) > 0:
		f.setState(ctx, StateSchemaDrift, "allowlisted tables or columns are missing: "+strings.Join(f.status.Missing, ", "))
	case f.Correlator != nil && f.accessLogQuiet():
		f.setState(ctx, StateDegraded, fmt.Sprintf(
			"no access-log lines from the forge in %s: events have no actor", degradedAfter))
	default:
		f.setState(ctx, StateDerived, "streaming the change feed")
	}
}

func (f *Feed) accessLogQuiet() bool {
	since := f.Correlator.LastLine()
	if since.IsZero() || since.Before(f.streaming) {
		since = f.streaming
	}
	return time.Since(since) > degradedAfter
}

func (f *Feed) write(hs []held) error {
	if len(hs) == 0 {
		return nil
	}
	evs := make([]Event, len(hs))
	for i := range hs {
		evs[i] = hs[i].Event
	}
	if err := f.Sink.Write(evs); err != nil {
		return fmt.Errorf("writing audit events: %w", err)
	}
	return nil
}

// flush attributes and writes the held transactions whose window has
// passed, in commit order, then the sign-ins that came due, and returns
// what is still held and the position now safe to confirm.
func (f *Feed) flush(pending []heldTx, confirmed pglogrepl.LSN, now time.Time,
	users UserResolver) ([]heldTx, pglogrepl.LSN, error) {
	for len(pending) > 0 && now.Sub(pending[0].received) >= f.Correlator.Window {
		tx := pending[0]
		for i := range tx.events {
			f.Correlator.attribute(&tx.events[i].Event, tx.events[i].change, tx.commit, users)
		}
		if err := f.write(tx.events); err != nil {
			return pending, confirmed, err
		}
		if tx.end > confirmed {
			confirmed = tx.end
		}
		pending = pending[1:]
	}
	if evs := f.Correlator.signInEvents(now, users); len(evs) > 0 {
		if err := f.Sink.Write(evs); err != nil {
			return pending, confirmed, fmt.Errorf("writing sign-in events: %w", err)
		}
	}
	return pending, confirmed, nil
}

// committed turns a committed transaction into events: written now, or
// held for the correlation window.
func (f *Feed) committed(tx *commit, names *nameCache, pending []heldTx,
	confirmed pglogrepl.LSN) ([]heldTx, pglogrepl.LSN, error) {
	for _, c := range tx.Changes {
		names.learn(c)
	}
	evs := f.Schema.events(tx, names)
	if f.Correlator != nil {
		return append(pending, heldTx{
			end: pglogrepl.LSN(tx.End), commit: tx.Time, received: time.Now(), events: evs,
		}), confirmed, nil
	}
	if err := f.write(evs); err != nil {
		return pending, confirmed, err
	}
	return pending, max(confirmed, pglogrepl.LSN(tx.End)), nil
}
