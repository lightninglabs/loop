package loopdb

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	// dsnTestHost is the host used in the DSN tests.
	dsnTestHost = "localhost"

	// dsnTestDBName is the database name used in the DSN tests.
	dsnTestDBName = "loop"
)

// TestPostgresConfigDSN tests that the DSN escapes the parts it is built
// from, so that a parser gets back the configured values.
func TestPostgresConfigDSN(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		host     string
		password string
	}{
		{name: "plain", host: dsnTestHost, password: "secret"},
		{name: "slash", host: dsnTestHost, password: "ab/cd"},
		{name: "at", host: dsnTestHost, password: "ab@cd"},
		{name: "colon", host: dsnTestHost, password: "ab:cd"},
		{name: "hash", host: dsnTestHost, password: "ab#cd"},
		{name: "question mark", host: dsnTestHost, password: "ab?cd"},
		{name: "percent", host: dsnTestHost, password: "ab%2Fcd"},
		{name: "space", host: dsnTestHost, password: "ab cd"},
		{
			name: "base64", host: dsnTestHost,
			password: "q3+/Zx9R4a/w==",
		},
		{name: "ipv6 host", host: "::1", password: "ab/cd"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cfg := &PostgresConfig{
				Host:     test.host,
				Port:     5432,
				User:     "loop user",
				Password: test.password,
				DBName:   dsnTestDBName,
			}

			dsn, err := url.Parse(cfg.DSN(false))
			require.NoError(t, err)

			require.Equal(t, postgresScheme, dsn.Scheme)
			require.Equal(t, "loop user", dsn.User.Username())

			password, ok := dsn.User.Password()
			require.True(t, ok)
			require.Equal(t, test.password, password)

			require.Equal(t, test.host, dsn.Hostname())
			require.Equal(t, "5432", dsn.Port())
			require.Equal(t, "/"+dsnTestDBName, dsn.Path)
			require.Equal(t, "disable", dsn.Query().Get("sslmode"))

			// The password must not show up when it is hidden.
			hidden, err := url.Parse(cfg.DSN(true))
			require.NoError(t, err)

			password, ok = hidden.User.Password()
			require.True(t, ok)
			require.Equal(t, "****", password)
		})
	}
}

// TestPostgresConfigDSNUnchanged tests that the DSN of a config without
// special characters is the same as before the parts were escaped.
func TestPostgresConfigDSNUnchanged(t *testing.T) {
	t.Parallel()

	cfg := &PostgresConfig{
		Host:       dsnTestHost,
		Port:       5432,
		User:       "loop",
		Password:   "secret",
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
