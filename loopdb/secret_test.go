package loopdb

import (
	"os"
	"os/user"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jessevdk/go-flags"
	"github.com/stretchr/testify/require"
)

// testSecret is the secret that the tests read from a file.
const testSecret = "password"

// writeTestFile writes the content to a new file and returns its path.
func writeTestFile(t *testing.T, name, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))

	return path
}

// TestSecretUnmarshalFlag tests unmarshaling of values that don't read an
// existing file.
func TestSecretUnmarshalFlag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		value   string
		want    Secret
		wantErr string
	}{
		{name: "direct value", value: "mypassword", want: "mypassword"},
		{name: "empty value", value: "", want: ""},
		{name: "at sign inside", value: "my@password", want: "my@password"},
		{name: "escaped at prefix", value: "@@password", want: "@password"},
		{name: "escaped at sign only", value: "@@", want: "@"},
		{name: "escaped is not trimmed", value: "@@pass ", want: "@pass "},
		{
			// Reading this path would fail, so success shows that
			// the escape wins.
			name:  "escaped path is not read",
			value: "@@/nonexistent/file",
			want:  "@/nonexistent/file",
		},
		{
			name:    "file not found",
			value:   "@/nonexistent/file",
			wantErr: "secret file not found: /nonexistent/file",
		},
		{
			name:    "unescaped password is a path",
			value:   "@nonexistent-password",
			wantErr: "secret file not found: nonexistent-password",
		},
		{
			name:    "empty path",
			value:   "@",
			wantErr: "secret file not found",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var s Secret
			err := s.UnmarshalFlag(test.value)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)

				return
			}

			require.NoError(t, err)
			require.Equal(t, test.want, s)
		})
	}
}

// TestSecretUnmarshalFlagFile tests how the content of a secret file is turned
// into the secret.
func TestSecretUnmarshalFlagFile(t *testing.T) {
	t.Parallel()

	const errEmpty = "secret file is empty"

	tests := []struct {
		name    string
		content string
		want    Secret
		wantErr string
	}{
		{name: "no newline", content: testSecret, want: testSecret},
		{name: "trailing LF", content: "password\n", want: testSecret},
		{name: "trailing CRLF", content: "password\r\n", want: testSecret},
		{name: "trailing blanks", content: "password \t\n", want: testSecret},
		{name: "leading blank", content: " password\n", want: " password"},
		{name: "inner newline", content: "pass\nword\n", want: "pass\nword"},
		{name: "at prefix in file", content: "@@pass\n", want: "@@pass"},
		{name: "empty file", content: "", wantErr: errEmpty},
		{name: "only whitespace", content: " \t\r\n\n", wantErr: errEmpty},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			path := writeTestFile(t, "password.txt", test.content)

			var s Secret
			err := s.UnmarshalFlag("@" + path)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				require.ErrorContains(t, err, path)

				return
			}

			require.NoError(t, err)
			require.Equal(t, test.want, s)
		})
	}
}

// TestSecretExpandsPath tests that the home directory and environment variables
// are expanded in the path of a secret file.
func TestSecretExpandsPath(t *testing.T) {
	path := writeTestFile(t, "password.txt", "password\n")
	t.Setenv("LOOP_TEST_SECRET_DIR", filepath.Dir(path))

	var s Secret
	require.NoError(
		t, s.UnmarshalFlag("@$LOOP_TEST_SECRET_DIR/password.txt"),
	)
	require.Equal(t, Secret(testSecret), s)

	// Don't write to the real home directory. The error for a missing file
	// shows the expanded path.
	current, err := user.Current()
	require.NoError(t, err)

	const missing = "loop-test-nonexistent-secret"
	err = s.UnmarshalFlag("@~/" + missing)
	require.ErrorContains(t, err, filepath.Join(current.HomeDir, missing))
}

// TestPostgresConfigPassword tests that a password set on the command line or in
// the config file reaches the postgres driver. It parses the flags in the same
// order as loopd: command line, config file and the command line again.
func TestPostgresConfigPassword(t *testing.T) {
	t.Parallel()

	cliFile := writeTestFile(t, "cli.txt", "clifilepass\n")
	iniFile := writeTestFile(t, "ini.txt", "inifilepass\n")
	emptyFile := writeTestFile(t, "empty.txt", "\n")

	tests := []struct {
		name    string
		cli     string
		ini     string
		want    string
		wantErr string
	}{
		{name: "direct cli", cli: "clipass", want: "clipass"},
		{name: "direct ini", ini: "inipass", want: "inipass"},
		{name: "file cli", cli: "@" + cliFile, want: "clifilepass"},
		{name: "file ini", ini: "@" + iniFile, want: "inifilepass"},
		{
			name: "cli overrides ini",
			cli:  "@" + cliFile,
			ini:  "@" + iniFile,
			want: "clifilepass",
		},
		{
			name:    "empty file cli",
			cli:     "@" + emptyFile,
			wantErr: "secret file is empty",
		},
		{
			name:    "empty file ini",
			ini:     "@" + emptyFile,
			wantErr: "secret file is empty",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var args []string
			if test.cli != "" {
				args = append(
					args, "--postgres.password="+test.cli,
				)
			}

			config := "[postgres]\n"
			if test.ini != "" {
				config += "postgres.password=" + test.ini + "\n"
			}
			configFile := writeTestFile(t, "loopd.conf", config)

			cfg, err := parsePostgresConfig(args, configFile)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)

				return
			}
			require.NoError(t, err)

			connConfig, err := pgx.ParseConfig(cfg.DSN(false))
			require.NoError(t, err)
			require.Equal(t, test.want, connConfig.Password)

			require.NotContains(t, cfg.DSN(true), test.want)
		})
	}
}

// parsePostgresConfig parses the postgres options in the same order as loopd.
func parsePostgresConfig(args []string, configFile string) (*PostgresConfig,
	error) {

	cfg := struct {
		Postgres *PostgresConfig `group:"postgres" namespace:"postgres"`
	}{
		Postgres: &PostgresConfig{
			Host:   "localhost",
			Port:   5432,
			User:   "loop",
			DBName: "loop",
		},
	}

	parser := flags.NewParser(&cfg, flags.None)
	if _, err := parser.ParseArgs(args); err != nil {
		return nil, err
	}

	if err := flags.IniParse(configFile, &cfg); err != nil {
		return nil, err
	}

	if _, err := parser.ParseArgs(args); err != nil {
		return nil, err
	}

	return cfg.Postgres, nil
}
