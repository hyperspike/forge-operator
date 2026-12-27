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
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Environment the operator sets on anvil when spec.audit is on for a
// Forgejo.
const (
	// EnvAudit turns the change feed on; its value names what to run,
	// "changefeed".
	EnvAudit = "ANVIL_AUDIT"
	// EnvCredentials is the directory the audit role's credentials Secret
	// is mounted at, holding username and password. The Secret may appear
	// after anvil starts (the Zalando operator creates it), so the files
	// are read on every connection attempt.
	EnvCredentials = "ANVIL_AUDIT_CREDENTIALS" // #nosec G101 -- an environment variable name
	// EnvFailover creates the slot with failover = true, which CNPG's
	// synchronizeLogicalDecoding needs to keep it on standbys.
	EnvFailover = "ANVIL_AUDIT_SLOT_FAILOVER"
	// EnvWALKeep is max_slot_wal_keep_size in bytes, for the SlotLagging
	// status.
	EnvWALKeep = "ANVIL_AUDIT_WAL_KEEP_BYTES"
	// EnvStatusConfigMap names the ConfigMap anvil writes its status to,
	// which the operator reads for the AuditReady condition.
	EnvStatusConfigMap = "ANVIL_AUDIT_STATUS"
	// EnvAccessLog is the Unix socket anvil listens on for the forge's
	// access log; unset, events have no actor.
	EnvAccessLog = "ANVIL_AUDIT_ACCESS_LOG"
	// EnvWindow is spec.audit.correlationWindowSeconds, as a Go duration.
	EnvWindow = "ANVIL_AUDIT_CORRELATION_WINDOW"
)

// Names of the replication slot and the publication.
const (
	SlotName        = "anvil_audit"
	PublicationName = "anvil_audit"
)

// Config is how the feed reaches Postgres.
type Config struct {
	// Host is host:port.
	Host     string
	Database string
	SSLMode  string
	// OwnerUser and OwnerPassword are the forge's own role, which owns
	// the tables: it creates the publication and sets replica identity.
	OwnerUser, OwnerPassword string
	// CredentialsDir holds the audit role's username and password files.
	CredentialsDir string
	Slot           string
	Publication    string
	// Failover creates the slot with failover = true.
	Failover bool
	// WALKeepBytes is the slot's max_slot_wal_keep_size; 0 when unknown.
	WALKeepBytes int64
	// StatusConfigMap is where anvil reports its status; empty reports
	// nowhere.
	StatusConfigMap string
	// AccessLog is the access log's socket; empty runs no correlation.
	AccessLog string
	// Window is how long events wait for the request that made them.
	Window time.Duration
}

// defaultWindow is spec.audit.correlationWindow's default.
const defaultWindow = 5 * time.Second

// Enabled reports whether the operator turned the change feed on.
func Enabled() bool { return os.Getenv(EnvAudit) != "" }

// ConfigFromEnv reads the feed's settings from the environment the
// operator gives anvil: the forge's GITEA__DATABASE__ settings, which the
// forge pod already has, and the ANVIL_AUDIT_ ones.
func ConfigFromEnv() (Config, error) {
	c := Config{
		Host:            os.Getenv("GITEA__DATABASE__HOST"),
		Database:        os.Getenv("GITEA__DATABASE__NAME"),
		SSLMode:         os.Getenv("GITEA__DATABASE__SSL_MODE"),
		OwnerUser:       os.Getenv("GITEA__DATABASE__USER"),
		OwnerPassword:   os.Getenv("GITEA__DATABASE__PASSWD"),
		CredentialsDir:  os.Getenv(EnvCredentials),
		Slot:            SlotName,
		Publication:     PublicationName,
		StatusConfigMap: os.Getenv(EnvStatusConfigMap),
		AccessLog:       os.Getenv(EnvAccessLog),
		Window:          defaultWindow,
	}
	if v := os.Getenv(EnvWindow); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return c, fmt.Errorf("%s: %q isn't a positive duration", EnvWindow, v)
		}
		c.Window = d
	}
	c.Failover, _ = strconv.ParseBool(os.Getenv(EnvFailover))
	if v := os.Getenv(EnvWALKeep); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return c, fmt.Errorf("%s: %w", EnvWALKeep, err)
		}
		c.WALKeepBytes = n
	}
	if c.Host == "" || c.Database == "" || c.OwnerUser == "" {
		return c, errors.New("the forge's database settings (GITEA__DATABASE__HOST, NAME and USER) are missing")
	}
	if c.CredentialsDir == "" {
		return c, errors.New(EnvCredentials + " is not set")
	}
	if c.SSLMode == "" {
		c.SSLMode = "require"
	}
	return c, nil
}

// errNoCredentials is returned until the audit role's Secret is mounted.
var errNoCredentials = errors.New("the audit role's credentials are not mounted yet")

// credentials reads the audit role's username and password.
func (c Config) credentials() (string, string, error) {
	read := func(name string) (string, error) {
		b, err := os.ReadFile(filepath.Join(c.CredentialsDir, name)) // #nosec G304 -- a path the operator sets
		if errors.Is(err, os.ErrNotExist) {
			return "", errNoCredentials
		}
		return strings.TrimSpace(string(b)), err
	}
	user, err := read("username")
	if err != nil {
		return "", "", err
	}
	pass, err := read("password")
	if err != nil {
		return "", "", err
	}
	if user == "" {
		return "", "", errNoCredentials
	}
	return user, pass, nil
}

// dsn is a connection string for user. replication adds
// replication=database, for the logical replication protocol.
func (c Config) dsn(user, password string, replication bool) string {
	host := c.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(host, "5432")
	}
	q := url.Values{}
	q.Set("sslmode", c.SSLMode)
	q.Set("application_name", "anvil-audit")
	if replication {
		q.Set("replication", "database")
	}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, password),
		Host:     host,
		Path:     "/" + c.Database,
		RawQuery: q.Encode(),
	}
	return u.String()
}
