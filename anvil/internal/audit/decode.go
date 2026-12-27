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
	"fmt"
	"time"

	"github.com/jackc/pglogrepl"
)

// MessagePrefix is the prefix of the logical decoding messages anvil
// emits beside its own writes to the forge database, naming the operation.
const MessagePrefix = "anvil"

// commit is a decoded, committed transaction: its allowlisted row changes
// and anvil's messages.
type commit struct {
	// LSN is the commit record's position, which identifies the
	// transaction; End is the position after it, which the slot confirms.
	LSN, End uint64
	Time     time.Time
	Changes  []*Change
	Messages []string
}

// decoder turns pgoutput messages into committed transactions. pgoutput
// sends a transaction only once it has committed, between Begin and
// Commit, and a Relation before the first change to each table.
type decoder struct {
	schema    *Schema
	relations map[uint32]*pglogrepl.RelationMessageV2
	tx        *commit
}

func newDecoder(s *Schema) *decoder {
	return &decoder{schema: s, relations: map[uint32]*pglogrepl.RelationMessageV2{}}
}

// handle decodes one message. It returns the transaction when msg is its
// commit.
func (d *decoder) handle(msg pglogrepl.Message) (*commit, error) {
	switch m := msg.(type) {
	case *pglogrepl.RelationMessageV2:
		d.relations[m.RelationID] = m
	case *pglogrepl.BeginMessage:
		d.tx = &commit{Time: m.CommitTime}
	case *pglogrepl.InsertMessageV2:
		return nil, d.change(m.RelationID, OpInsert, nil, m.Tuple)
	case *pglogrepl.UpdateMessageV2:
		return nil, d.change(m.RelationID, OpUpdate, m.OldTuple, m.NewTuple)
	case *pglogrepl.DeleteMessageV2:
		return nil, d.change(m.RelationID, OpDelete, m.OldTuple, nil)
	case *pglogrepl.LogicalDecodingMessageV2:
		// Only transactional messages belong to the changes beside them.
		if m.Transactional && m.Prefix == MessagePrefix && d.tx != nil {
			d.tx.Messages = append(d.tx.Messages, string(m.Content))
		}
	case *pglogrepl.CommitMessage:
		tx := d.tx
		d.tx = nil
		if tx == nil {
			return nil, fmt.Errorf("commit at %s without a begin", m.CommitLSN)
		}
		tx.LSN, tx.End, tx.Time = uint64(m.CommitLSN), uint64(m.TransactionEndLSN), m.CommitTime
		for _, c := range tx.Changes {
			c.LSN = tx.LSN
			c.Messages = tx.Messages
		}
		return tx, nil
	}
	return nil, nil
}

func (d *decoder) change(rel uint32, op Op, old, cur *pglogrepl.TupleData) error {
	if d.tx == nil {
		return fmt.Errorf("%s outside a transaction", op)
	}
	r, ok := d.relations[rel]
	if !ok {
		return fmt.Errorf("%s on relation %d before its Relation message", op, rel)
	}
	t := d.schema.Table(r.RelationName)
	if t == nil || r.Namespace != "public" {
		return nil
	}
	c, ok := t.decode(op, columns(r, old), columns(r, cur))
	if ok {
		d.tx.Changes = append(d.tx.Changes, c)
	}
	return nil
}

// columns maps a tuple's values to the relation's column names.
func columns(r *pglogrepl.RelationMessageV2, tuple *pglogrepl.TupleData) map[string]rawColumn {
	if tuple == nil {
		return nil
	}
	out := make(map[string]rawColumn, len(tuple.Columns))
	for i, col := range tuple.Columns {
		if i >= len(r.Columns) {
			break
		}
		var v rawColumn
		switch col.DataType {
		case pglogrepl.TupleDataTypeNull:
		case pglogrepl.TupleDataTypeToast:
			v.unchanged = true
		default:
			s := string(col.Data)
			v.value = &s
		}
		out[r.Columns[i].Name] = v
	}
	return out
}
