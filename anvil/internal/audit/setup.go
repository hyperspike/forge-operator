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
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// drift compares the schema with the database's columns, given as table
// to column names. It returns the tables that exist, and the allowlisted
// tables and table.column names that don't.
func (s *Schema) drift(have map[string][]string) (present, missing []string) {
	for _, t := range s.Tables {
		cols, ok := have[t.Name]
		if !ok {
			missing = append(missing, t.Name)
			continue
		}
		present = append(present, t.Name)
		for _, col := range t.Kept() {
			if !slices.Contains(cols, col) {
				missing = append(missing, t.Name+"."+col)
			}
		}
	}
	slices.Sort(present)
	slices.Sort(missing)
	return present, missing
}

// columnsOf reads the columns of the schema's tables in the public schema.
func columnsOf(ctx context.Context, conn *pgx.Conn, tables []string) (map[string][]string, error) {
	rows, err := conn.Query(ctx, `SELECT table_name, column_name FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = ANY($1)`, tables)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var t, c string
		if err := rows.Scan(&t, &c); err != nil {
			return nil, err
		}
		out[t] = append(out[t], c)
	}
	return out, rows.Err()
}

// prepare makes the database ready for the feed, as the forge's role,
// which owns the tables: the publication over the tables that exist, FULL
// replica identity on each (a delete carries only the key without it, and
// a Forgejo migration that recreates a table resets it), and SELECT on
// them for the audit role. It runs on every start and repairs drift. It
// returns the missing tables and columns.
func (s *Schema) prepare(ctx context.Context, conn *pgx.Conn, publication, auditRole string) ([]string, error) {
	have, err := columnsOf(ctx, conn, s.TableNames())
	if err != nil {
		return nil, fmt.Errorf("reading the forge's columns: %w", err)
	}
	present, missing := s.drift(have)
	if len(present) == 0 {
		return missing, fmt.Errorf("none of the audited tables exist; has the forge migrated its database?")
	}
	list := quoteList(present)

	var published []string
	rows, err := conn.Query(ctx, `SELECT tablename FROM pg_publication_tables WHERE pubname = $1 AND schemaname = 'public'`, publication)
	if err != nil {
		return missing, err
	}
	exists := false
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return missing, err
		}
		published = append(published, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return missing, err
	}
	if len(published) == 0 {
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_publication WHERE pubname = $1)`, publication).Scan(&exists); err != nil {
			return missing, err
		}
	} else {
		exists = true
	}
	slices.Sort(published)
	switch {
	case !exists:
		if _, err := conn.Exec(ctx, "CREATE PUBLICATION "+pgx.Identifier{publication}.Sanitize()+" FOR TABLE "+list); err != nil {
			return missing, fmt.Errorf("creating publication %s: %w", publication, err)
		}
	case !slices.Equal(published, present):
		if _, err := conn.Exec(ctx, "ALTER PUBLICATION "+pgx.Identifier{publication}.Sanitize()+" SET TABLE "+list); err != nil {
			return missing, fmt.Errorf("updating publication %s: %w", publication, err)
		}
	}

	rows, err = conn.Query(ctx, `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = ANY($1) AND c.relreplident <> 'f'`, present)
	if err != nil {
		return missing, err
	}
	var notFull []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return missing, err
		}
		notFull = append(notFull, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return missing, err
	}
	for _, t := range notFull {
		if _, err := conn.Exec(ctx, "ALTER TABLE "+pgx.Identifier{t}.Sanitize()+" REPLICA IDENTITY FULL"); err != nil {
			return missing, fmt.Errorf("setting replica identity on %s: %w", t, err)
		}
	}
	if _, err := conn.Exec(ctx, "GRANT SELECT ON TABLE "+list+" TO "+pgx.Identifier{auditRole}.Sanitize()); err != nil {
		return missing, fmt.Errorf("granting the audit role SELECT: %w", err)
	}
	// CloudNativePG revokes CONNECT on the forge's database from PUBLIC,
	// so the audit role can't connect without its own grant. The forge's
	// role owns the database and may give it.
	var db string
	if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&db); err != nil {
		return missing, err
	}
	if _, err := conn.Exec(ctx, "GRANT CONNECT ON DATABASE "+pgx.Identifier{db}.Sanitize()+" TO "+pgx.Identifier{auditRole}.Sanitize()); err != nil {
		return missing, fmt.Errorf("granting the audit role CONNECT: %w", err)
	}
	return missing, nil
}

func quoteList(tables []string) string {
	q := make([]string, len(tables))
	for i, t := range tables {
		q[i] = pgx.Identifier{t}.Sanitize()
	}
	return strings.Join(q, ", ")
}
