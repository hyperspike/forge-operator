//go:build integration

package controller

import (
	"io"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/wait"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// TestPGAuditPostgres runs spec.audit's pgaudit settings and the
// <name>-pgaudit Job's SQL in the CloudNativePG image the operator deploys:
// the image ships pgaudit, the cluster-wide level logs schema changes and
// can't be switched off by the forge's role, and the write level logs other
// roles' writes and not the forge's. Run by make test-integration (Docker).
func TestPGAuditPostgres(t *testing.T) {
	const role = "forge" // the Forge, its database and its role
	ctx := t.Context()
	audited := &hyperv1.Forge{
		ObjectMeta: metav1.ObjectMeta{Name: role},
		Spec:       hyperv1.ForgeSpec{Audit: &hyperv1.AuditSpec{Enabled: true, PGAudit: true}},
	}
	audited.Spec.Postgres.Provider = Cnpg
	// What CloudNativePG runs Postgres with once a pgaudit.* parameter is
	// set: pgaudit preloaded, then the parameters.
	params := map[string]string{"shared_preload_libraries": "pgaudit", "log_line_prefix": "user=%u "}
	maps.Copy(params, pgauditParameters(audited))
	args := make([]string, 0, 2*len(params))
	for k, v := range params {
		args = append(args, "-c", k+"="+v)
	}
	script := `set -e; B=$(ls -d /usr/lib/postgresql/*/bin); $B/initdb -D /tmp/d -U postgres -A trust >/dev/null
exec $B/postgres -D /tmp/d -k /tmp -c listen_addresses= "$@"`
	pg, err := testcontainers.Run(ctx, cnpgImage,
		testcontainers.WithEntrypoint("bash", "-c", script, "postgres"),
		testcontainers.WithCmd(args...),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithStartupTimeout(2*time.Minute)),
	)
	testcontainers.CleanupContainer(t, pg)
	if err != nil {
		t.Fatal(err)
	}

	psql := func(user, db, sql string) (string, int) {
		t.Helper()
		code, out, err := pg.Exec(ctx, []string{"psql", "-h", "/tmp", "-U", user, "-d", db, "-v", "ON_ERROR_STOP=1",
			"-qAt", "-c", sql}, tcexec.Multiplexed())
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(out)
		return string(b), code
	}
	mustPSQL := func(user, db, sql string) {
		t.Helper()
		if out, code := psql(user, db, sql); code != 0 {
			t.Fatalf("%s on %s: %s: exit %d: %s", user, db, sql, code, out)
		}
	}
	logs := func() string {
		t.Helper()
		r, err := pg.Logs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r)
		return string(b)
	}
	// audit lines are the server log's AUDIT lines after mark.
	mark := 0
	audit := func() []string {
		t.Helper()
		all := strings.Split(logs(), "\n")
		var out []string
		for _, l := range all[mark:] {
			if strings.Contains(l, "AUDIT:") {
				out = append(out, l)
			}
		}
		mark = len(all) - 1
		return out
	}
	has := func(lines []string, parts ...string) bool {
		for _, l := range lines {
			ok := true
			for _, p := range parts {
				ok = ok && strings.Contains(l, p)
			}
			if ok {
				return true
			}
		}
		return false
	}
	// Postgres logs asynchronously to the container's stderr.
	settle := func() { time.Sleep(500 * time.Millisecond) }

	// The forge's role, as on both providers: owner of its database, not a
	// superuser. CloudNativePG creates the extension in each database.
	mustPSQL("postgres", "postgres", "CREATE ROLE forge LOGIN NOSUPERUSER")
	mustPSQL("postgres", "postgres", "CREATE DATABASE forge OWNER forge")
	mustPSQL("postgres", role, "CREATE EXTENSION pgaudit")
	mustPSQL("postgres", "postgres", "CREATE ROLE dba LOGIN")
	audit()

	mustPSQL(role, role, "CREATE TABLE t (a int)")
	mustPSQL(role, role, "GRANT ALL ON t TO dba")
	mustPSQL(role, role, "INSERT INTO t VALUES (1)")
	settle()
	lines := audit()
	if !has(lines, "user=forge", "DDL,CREATE TABLE,TABLE,public.t") {
		t.Errorf("the cluster-wide level should log the forge's DDL, with the table: %q", lines)
	}
	if !has(lines, "user=forge", "ROLE,GRANT") {
		t.Errorf("the cluster-wide level should log the forge's GRANT: %q", lines)
	}
	if has(lines, "WRITE") {
		t.Errorf("the cluster-wide level logs no writes: %q", lines)
	}
	for _, sql := range []string{"SET pgaudit.log = none", "ALTER ROLE forge SET pgaudit.log = none"} {
		if out, code := psql(role, role, sql); code == 0 || !strings.Contains(out, "permission denied") {
			t.Errorf("the forge's role must not run %q: exit %d: %s", sql, code, out)
		}
	}

	mustPSQL("postgres", role, pgauditSQL(audited, pgauditWrites))
	audit()
	mustPSQL("dba", role, "INSERT INTO t VALUES (2)")
	mustPSQL(role, role, "INSERT INTO t VALUES (3)")
	settle()
	lines = audit()
	if !has(lines, "user=dba", "WRITE,INSERT,TABLE,public.t") {
		t.Errorf("the write level should log another role's write: %q", lines)
	}
	if has(lines, "user=forge", "WRITE") {
		t.Errorf("the write level should leave the forge's own writes out: %q", lines)
	}

	mustPSQL("postgres", role, pgauditSQL(audited, pgauditReset))
	audit()
	mustPSQL("dba", role, "INSERT INTO t VALUES (4)")
	settle()
	if lines := audit(); has(lines, "WRITE") {
		t.Errorf("after the reset, writes aren't logged: %q", lines)
	}

	// Zalando's SQL also creates the extension, in its own database.
	zalando := audited.DeepCopy()
	zalando.Name = "zforge"
	zalando.Spec.Postgres.Provider = ""
	mustPSQL("postgres", "postgres", "CREATE ROLE zforge LOGIN NOSUPERUSER")
	mustPSQL("postgres", "postgres", "CREATE DATABASE zforge OWNER zforge")
	mustPSQL("postgres", "zforge", pgauditSQL(zalando, pgauditWrites))
	if out, _ := psql("postgres", "zforge", "SELECT count(*) FROM pg_extension WHERE extname = 'pgaudit'"); strings.TrimSpace(out) != "1" {
		t.Errorf("Zalando's write level should create the extension: %q", out)
	}
}
