// SPDX-License-Identifier: Apache-2.0

package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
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
	if want := (Config{Addr: "127.0.0.1:17500", DB: "/state/starport/starport.db", LogLevel: slog.LevelInfo}); !reflect.DeepEqual(*c, want) {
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
	if want := (Config{Addr: "10.0.0.1:2", DB: "/flag.db", LogLevel: slog.LevelDebug}); !reflect.DeepEqual(*c, want) {
		t.Errorf("got %+v, want %+v", *c, want)
	}
}

func TestOIDC(t *testing.T) {
	t.Setenv("STARPORT_OIDC_AUDIENCE", "a, b")
	c, err := load(t, "--oidc-issuer=https://id.example")
	if want := (OIDC{Issuer: "https://id.example", Audiences: []string{"a", "b"}}); err != nil || !reflect.DeepEqual(c.OIDC, want) {
		t.Errorf("got %+v, %v", c, err)
	}
	for _, args := range [][]string{{"--oidc-issuer=http://id.example"}, {"--oidc-jwks-url=https://id.example/keys"},
		{"--oidc-issuer=https://id.example", "--oidc-jwks-url=http://id.example/keys"}} {
		if _, err := load(t, args...); err == nil {
			t.Errorf("took %v", args)
		}
	}
}

func TestRefusesBadSettings(t *testing.T) {
	for _, arg := range []string{"--oidc-issuer=https://no-audience.example", "--port=0", "--port=65536", "--log-level=loud", "--config=/does/not/exist.yaml"} {
		if _, err := load(t, arg); err == nil {
			t.Errorf("took %s", arg)
		}
	}
}

func TestMTLS(t *testing.T) {
	want := MTLS{Addr: ":17501", CertFile: "/c", KeyFile: "/k", ClientCAFile: "/ca", SANSuffix: "agents.example"}
	all := func(addr, suffix string) []string {
		return []string{"--mtls-addr=" + addr, "--mtls-cert=/c", "--mtls-key=/k", "--mtls-client-ca=/ca", "--mtls-san-suffix=" + suffix}
	}
	for _, suffix := range []string{"agents.example", ".agents.example", ".Agents.EXAMPLE"} {
		if c, err := load(t, all(":17501", suffix)...); err != nil || c.MTLS != want {
			t.Errorf("%s: got %+v, %v", suffix, c, err)
		}
	}
	for _, suffix := range []string{"", ".", "..agents.example", "*.agents.example", "*", "agents..example", "agents.example.", "agents example", " ", "-a.example", "a_b.example", "agents.example\n"} {
		if _, err := load(t, all(":17501", suffix)...); err == nil {
			t.Errorf("took the suffix %q", suffix)
		}
	}
	for _, addr := range []string{"17501", ":", ":0", ":65536", ":https", "host"} {
		if _, err := load(t, all(addr, "agents.example")...); err == nil {
			t.Errorf("took the address %q", addr)
		}
	}
	for i := range 5 {
		args := all(":17501", "agents.example")
		if _, err := load(t, args[i]); err == nil {
			t.Errorf("took only %s", args[i])
		}
		if _, err := load(t, append(args[:i:i], args[i+1:]...)...); err == nil {
			t.Errorf("took all but %s", args[i])
		}
	}
	for name, value := range map[string]string{"ADDR": ":17501", "CERT": "/c", "KEY": "/k", "CLIENT_CA": "/ca", "SAN_SUFFIX": ".agents.example"} {
		t.Setenv("STARPORT_MTLS_"+name, value)
	}
	if c, err := load(t); err != nil || c.MTLS != want {
		t.Errorf("from the environment: got %+v, %v", c, err)
	}
}
