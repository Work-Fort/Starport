// SPDX-License-Identifier: Apache-2.0

package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
)

func load(t *testing.T, args ...string) (*Config, error) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", "/state")
	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	AddFlags(flags)
	if err := flags.Parse(args); err != nil {
		t.Fatal(err)
	}
	return Load(flags)
}

func TestDefaults(t *testing.T) {
	c, err := load(t)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Config{Addr: "127.0.0.1:17500", DB: "/state/starport/starport.db", LogLevel: slog.LevelInfo}); *c != want {
		t.Errorf("got %+v, want %+v", *c, want)
	}
}

func TestPrecedence(t *testing.T) {
	file := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(file, []byte("bind: 10.0.0.1\nport: 1\ndb: /file.db\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STARPORT_PORT", "2")
	t.Setenv("STARPORT_LOG_LEVEL", "debug")
	t.Setenv("STARPORT_DB", "/env.db")
	c, err := load(t, "--config="+file, "--db=/flag.db")
	if err != nil {
		t.Fatal(err)
	}
	if want := (Config{Addr: "10.0.0.1:2", DB: "/flag.db", LogLevel: slog.LevelDebug}); *c != want {
		t.Errorf("got %+v, want %+v", *c, want)
	}
}

func TestRefusesBadSettings(t *testing.T) {
	for _, arg := range []string{"--port=0", "--port=65536", "--log-level=loud", "--config=/does/not/exist.yaml"} {
		if _, err := load(t, arg); err == nil {
			t.Errorf("took %s", arg)
		}
	}
}
