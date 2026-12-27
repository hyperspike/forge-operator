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

// Package forgetest gives the backends' integration tests a forge database
// to run against: Postgres, migrated by a real forge image as the forge
// pod's migrate init container migrates it.
package forgetest

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	postgresImage = "postgres:18-alpine"
	postgresPort  = "5432/tcp"
	// dbName is the database, user and password.
	dbName = "forge"
	// Superuser is the image's bootstrap Superuser, whose password is its
	// name. The helpers use it only to create the forge's role and check
	// it; a suite uses it for what the Postgres operator does, such as
	// creating the audit replication role.
	Superuser = "postgres"
)

// initSQL gives the forge a role without SUPERUSER that owns its database,
// as the operator's Postgres clusters do, so every migration and anvil
// operation the suites run is shown to work without superuser.
const initSQL = `CREATE ROLE ` + dbName + ` LOGIN CREATEDB NOSUPERUSER PASSWORD '` + dbName + `';
CREATE DATABASE ` + dbName + ` OWNER ` + dbName + `;
`

// Image returns the forge image to test against: the image named by the
// environment variable env, or def. Setting it to another release checks
// anvil against a forge schema other than the one it was built with.
func Image(env, def string) string {
	if img := os.Getenv(env); img != "" {
		return img
	}
	return def
}

// MigratedDB starts Postgres, runs image's "gitea migrate" against it and
// returns the path of an app.ini that reaches the database from the host.
// extra, an ini fragment, is appended after the [security] section's
// settings, so it continues that section. image must be a rootless forge
// image, whose entrypoint writes app.ini from the GITEA__ variables before
// it runs the command.
func MigratedDB(t *testing.T, image, extra string) string {
	path, _ := MigratedDBContainer(t, image, extra)
	return path
}

// MigratedDBContainer also returns the database container for restart tests.
// postgresArgs, when given, are Postgres's command-line arguments, such as
// "-c", "wal_level=logical".
func MigratedDBContainer(t *testing.T, image, extra string, postgresArgs ...string) (string, testcontainers.Container) {
	t.Helper()
	ctx := t.Context()

	nw, err := network.New(ctx)
	testcontainers.CleanupNetwork(t, nw)
	if err != nil {
		t.Fatal(err)
	}
	opts := []testcontainers.ContainerCustomizer{}
	if len(postgresArgs) > 0 {
		opts = append(opts, testcontainers.WithCmd(append([]string{"postgres"}, postgresArgs...)...))
	}
	pg, err := testcontainers.Run(ctx, Image("POSTGRES_IMAGE", postgresImage), append(opts,
		network.WithNetwork([]string{"db"}, nw),
		testcontainers.WithExposedPorts(postgresPort),
		testcontainers.WithEnv(map[string]string{
			"POSTGRES_USER":     Superuser,
			"POSTGRES_PASSWORD": Superuser,
		}),
		testcontainers.WithFiles(testcontainers.ContainerFile{
			Reader:            strings.NewReader(initSQL),
			ContainerFilePath: "/docker-entrypoint-initdb.d/forge.sql",
			FileMode:          0o644,
		}),
		// The image's entrypoint starts Postgres once to initialise the
		// database, then again to serve it.
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
			wait.ForListeningPort(postgresPort),
		),
	)...)
	testcontainers.CleanupContainer(t, pg)
	if err != nil {
		t.Fatal(err)
	}

	// Fail loudly if the role somehow is a superuser: the point of the
	// role is that it isn't.
	code, out, err := pg.Exec(ctx, []string{"psql", "-U", Superuser, "-tAc",
		"SELECT rolsuper FROM pg_roles WHERE rolname = '" + dbName + "'"}, tcexec.Multiplexed())
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(out); code != 0 || strings.TrimSpace(string(b)) != "f" {
		t.Fatalf("the forge role must exist without SUPERUSER: psql exited %d: %s", code, b)
	}

	migrate, err := testcontainers.Run(ctx, image,
		network.WithNetwork(nil, nw),
		testcontainers.WithEnv(map[string]string{
			"GITEA__database__DB_TYPE":      "postgres",
			"GITEA__database__HOST":         "db:5432",
			"GITEA__database__NAME":         dbName,
			"GITEA__database__USER":         dbName,
			"GITEA__database__PASSWD":       dbName,
			"GITEA__security__INSTALL_LOCK": "true",
		}),
		testcontainers.WithCmd("gitea", "migrate"),
		testcontainers.WithWaitStrategy(wait.ForExit().WithExitTimeout(3*time.Minute)),
	)
	testcontainers.CleanupContainer(t, migrate)
	if err != nil {
		t.Fatal(err)
	}
	state, err := migrate.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.ExitCode != 0 {
		logs, _ := migrate.Logs(ctx)
		var out []byte
		if logs != nil {
			out, _ = io.ReadAll(logs)
		}
		t.Fatalf("%s: gitea migrate exited %d:\n%s", image, state.ExitCode, out)
	}

	host, err := pg.PortEndpoint(ctx, postgresPort, "")
	if err != nil {
		t.Fatal(err)
	}
	ini := fmt.Sprintf(`[database]
DB_TYPE = postgres
HOST = %s
NAME = %s
USER = %s
PASSWD = %s

[security]
INSTALL_LOCK = true
%s`, host, dbName, dbName, dbName, extra)
	path := filepath.Join(t.TempDir(), "app.ini")
	if err := os.WriteFile(path, []byte(ini), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, pg
}
