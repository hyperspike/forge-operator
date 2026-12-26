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
	// Attributor names actors; nil attributes only anvil's own writes.
	Attributor Attributor
	Log        logr.Logger

	status     Status
	lastReport time.Time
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
	if f.Attributor == nil {
		f.Attributor = feedAttributor{}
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
	if len(missing) > 0 {
		f.setState(ctx, StateSchemaDrift, "allowlisted tables or columns are missing: "+strings.Join(missing, ", "))
	} else {
		f.setState(ctx, StateDerived, "streaming the change feed")
	}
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
	for {
		now := time.Now()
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

		rctx, cancel := context.WithDeadline(ctx, nextStandby)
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
				if dec.tx == nil && pkm.ServerWALEnd > confirmed {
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
				for _, c := range tx.Changes {
					names.learn(c)
				}
				if evs := f.Schema.events(tx, names, f.Attributor); len(evs) > 0 {
					if err := f.Sink.Write(evs); err != nil {
						return fmt.Errorf("writing audit events: %w", err)
					}
				}
				if end := pglogrepl.LSN(tx.End); end > confirmed {
					confirmed = end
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
	switch {
	case f.Config.WALKeepBytes > 0 && float64(lag) > lagThreshold*float64(f.Config.WALKeepBytes):
		f.setState(ctx, StateSlotLagging, fmt.Sprintf(
			"the slot retains %d bytes of WAL, over %.0f%% of max_slot_wal_keep_size (%d)", lag, lagThreshold*100, f.Config.WALKeepBytes))
	case f.status.State == StateSlotLagging:
		if len(f.status.Missing) > 0 {
			f.setState(ctx, StateSchemaDrift, "allowlisted tables or columns are missing: "+strings.Join(f.status.Missing, ", "))
		} else {
			f.setState(ctx, StateDerived, "streaming the change feed")
		}
	}
}
