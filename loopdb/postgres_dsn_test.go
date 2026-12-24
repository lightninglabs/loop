package loopdb

import (
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

const (
	// dsnTestHost is the host used in the DSN tests.
	dsnTestHost = "localhost"

	// dsnTestUser is the user used in the DSN tests.
	dsnTestUser = "loop user"

	// dsnTestDBName is the database name used in the DSN tests.
	dsnTestDBName = "loop"

	// dsnTestPassword is a password without special characters.
	dsnTestPassword = "secret"

	// dsnTestSlashPassword is a password with a '/', which pgx read as
	// the end of the host before it was escaped.
	dsnTestSlashPassword = "ab/cd"

	// dsnTestIPv6Host is an IPv6 loopback address.
	dsnTestIPv6Host = "::1"

	// dsnTestSocketDir is the directory of a Unix socket that postgres
	// listens on.
	dsnTestSocketDir = "/var/run/postgresql"
)

// dsnTestHostPort is a host and port that pgx parsed from a DSN.
type dsnTestHostPort struct {
	host string
	port uint16
}

// parsedHosts returns the hosts that pgx parsed from a DSN, the primary one
// first.
func parsedHosts(cfg *pgconn.Config) []dsnTestHostPort {
	hosts := []dsnTestHostPort{{host: cfg.Host, port: cfg.Port}}
	for _, fallback := range cfg.Fallbacks {
		hosts = append(hosts, dsnTestHostPort{
			host: fallback.Host,
			port: fallback.Port,
		})
	}

	return hosts
}

// TestPostgresConfigDSN tests that the DSN escapes the parts it is built
// from, so that pgx parses back the configured values.
func TestPostgresConfigDSN(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		host     string
		user     string
		password string
		dbName   string

		// wantHosts are the hosts pgx should parse. If empty, the
		// configured host with the default port is expected.
		wantHosts []dsnTestHostPort
	}{
		{name: "plain", password: dsnTestPassword},
		{name: "slash", password: dsnTestSlashPassword},
		{name: "at", password: "ab@cd"},
		{name: "colon", password: "ab:cd"},
		{name: "hash", password: "ab#cd"},
		{name: "question mark", password: "ab?cd"},
		{name: "percent", password: "ab%2Fcd"},
		{name: "space", password: "ab cd"},
		{name: "base64", password: "q3+/Zx9R4a/w=="},
		{name: "at in user", user: "loop@user", password: "ab@cd"},
		{
			name:     "reserved in database name",
			password: dsnTestPassword,
			dbName:   "loop?db#1",
		},
		{
			name:     "ipv6 host",
			host:     dsnTestIPv6Host,
			password: dsnTestSlashPassword,
			wantHosts: []dsnTestHostPort{
				{host: dsnTestIPv6Host, port: 5432},
			},
		},
		{
			name:     "bracketed ipv6 host",
			host:     "[" + dsnTestIPv6Host + "]",
			password: dsnTestSlashPassword,
			wantHosts: []dsnTestHostPort{
				{host: dsnTestIPv6Host, port: 5432},
			},
		},
		{
			name:     "unix socket",
			host:     dsnTestSocketDir,
			password: dsnTestPassword,
			wantHosts: []dsnTestHostPort{
				{host: dsnTestSocketDir, port: 5432},
			},
		},
		{
			name:     "multiple hosts",
			host:     "db1:5433,db2",
			password: dsnTestPassword,
			wantHosts: []dsnTestHostPort{
				{host: "db1", port: 5433},
				{host: "db2", port: 5432},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			host := test.host
			if host == "" {
				host = dsnTestHost
			}

			user := test.user
			if user == "" {
				user = dsnTestUser
			}

			dbName := test.dbName
			if dbName == "" {
				dbName = dsnTestDBName
			}

			wantHosts := test.wantHosts
			if len(wantHosts) == 0 {
				wantHosts = []dsnTestHostPort{
					{host: host, port: 5432},
				}
			}

			cfg := &PostgresConfig{
				Host:     host,
				Port:     5432,
				User:     user,
				Password: test.password,
				DBName:   dbName,
			}

			parsed, err := pgconn.ParseConfig(cfg.DSN(false))
			require.NoError(t, err)

			require.Equal(t, user, parsed.User)
			require.Equal(t, test.password, parsed.Password)
			require.Equal(t, dbName, parsed.Database)
			require.Equal(t, wantHosts, parsedHosts(parsed))

			// sslmode=disable means pgx connects without TLS.
			require.Nil(t, parsed.TLSConfig)

			// The password must not show up when it is hidden, and
			// the rest of the DSN must still parse the same way.
			hiddenDSN := cfg.DSN(true)
			require.NotContains(t, hiddenDSN, test.password)

			hidden, err := pgconn.ParseConfig(hiddenDSN)
			require.NoError(t, err)

			require.Equal(t, user, hidden.User)
			require.Equal(t, "****", hidden.Password)
			require.Equal(t, dbName, hidden.Database)
			require.Equal(t, wantHosts, parsedHosts(hidden))
		})
	}
}

// TestPostgresConfigDSNHiddenUserAt tests that the password placeholder is
// put after the username even if the username contains an '@'.
func TestPostgresConfigDSNHiddenUserAt(t *testing.T) {
	t.Parallel()

	cfg := &PostgresConfig{
		Host:     dsnTestHost,
		Port:     5432,
		User:     "loop@user",
		Password: dsnTestPassword,
		DBName:   dsnTestDBName,
	}

	require.Contains(t, cfg.DSN(true), "loop%40user:****@localhost")
}

// TestPostgresConfigDSNUnixSocket tests that pgx connects through the Unix
// socket in the configured directory if the host is a raw path.
func TestPostgresConfigDSNUnixSocket(t *testing.T) {
	t.Parallel()

	cfg := &PostgresConfig{
		Host:     dsnTestSocketDir,
		Port:     5432,
		User:     dsnTestUser,
		Password: dsnTestPassword,
		DBName:   dsnTestDBName,
	}

	parsed, err := pgconn.ParseConfig(cfg.DSN(false))
	require.NoError(t, err)

	network, address := pgconn.NetworkAddress(parsed.Host, parsed.Port)
	require.Equal(t, "unix", network)
	require.Equal(t, dsnTestSocketDir+"/.s.PGSQL.5432", address)
}

// TestPostgresConfigDSNUnchanged tests that the DSN of a config without
// special characters is the same as before the parts were escaped.
func TestPostgresConfigDSNUnchanged(t *testing.T) {
	t.Parallel()

	cfg := &PostgresConfig{
		Host:       dsnTestHost,
		Port:       5432,
		User:       "loop",
		Password:   dsnTestPassword,
		DBName:     dsnTestDBName,
		RequireSSL: true,
	}

	require.Equal(
		t, "postgres://loop:secret@localhost:5432/loop?sslmode=require",
		cfg.DSN(false),
	)
	require.Equal(
		t, "postgres://loop:****@localhost:5432/loop?sslmode=require",
		cfg.DSN(true),
	)
}
