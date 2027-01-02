// SPDX-License-Identifier: Apache-2.0

package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/spf13/pflag"

	"github.com/Work-Fort/Starport/internal/domain"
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
	if want := (Config{Addr: "127.0.0.1:17500", DB: "/state/starport/starport.db", LogLevel: slog.LevelInfo, Runtime: Runtime{Kind: "nexus"}}); !reflect.DeepEqual(*c, want) {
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
	if want := (Config{Addr: "10.0.0.1:2", DB: "/flag.db", LogLevel: slog.LevelDebug, Runtime: Runtime{Kind: "nexus"}}); !reflect.DeepEqual(*c, want) {
		t.Errorf("got %+v, want %+v", *c, want)
	}
}

func TestRuntime(t *testing.T) {
	c, err := load(t, "--runtime=container", "--container-engine=unix:///run/engine.sock", "--container-registry-credential=factory")
	if want := (Runtime{Kind: RuntimeContainer, Engine: "unix:///run/engine.sock", RegistryCredential: "factory"}); err != nil || c.Runtime != want {
		t.Errorf("got %+v, %v", c, err)
	}
	upstream := []string{"--runtime=container", "--mtls-addr=:17501", "--mtls-cert=/c", "--mtls-key=/k", "--mtls-client-ca=/ca", "--mtls-san-suffix=agents.example",
		"--upstream-ca-url=https://ca.example", "--upstream-ca-provisioner=p", "--upstream-ca-root=/r", "--upstream-ca-x5c-cert=/x", "--upstream-ca-x5c-key=/y",
		"--upstream-ca-dns-suffix=apps.example", "--upstream-tls-node-identities=node_1=node-1"}
	if _, err := load(t, upstream[1:]...); err != nil {
		t.Errorf("the rest of the settings is wrong: %v", err)
	}
	for _, args := range [][]string{{"--runtime=docker"}, {"--container-engine=unix:///run/engine.sock"}, {"--container-registry-credential=x"},
		{"--runtime=container", "--container-engine=tcp://10.0.0.1:2375"}, {"--runtime=container", "--container-engine=unix://engine.sock"}, upstream} {
		if _, err := load(t, args...); err == nil {
			t.Errorf("took %v", args)
		}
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

func TestExtraIssuers(t *testing.T) {
	main := []string{"--oidc-issuer=https://id.example", "--oidc-audience=a"}
	with := func(list string) []string { return append(main[:2:2], "--oidc-extra-issuers="+list) }
	want := []ExtraIssuer{{Issuer: "https://t.example", Audiences: []string{"a", "b"}, Namespace: "tester", JWKSURL: "https://t.example/keys", CACertFile: "/ca"},
		{Issuer: "https://w.example", Audiences: []string{"a"}, Namespace: "ci-2"}}
	const text = `[{"issuer": "https://t.example", "audiences": ["a", "b"], "namespace": "tester", "jwks_url": "https://t.example/keys", "ca_cert": "/ca"},
		{"issuer": "https://w.example", "audiences": ["a"], "namespace": "ci-2"}]`
	file := func(content string) string {
		name := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return "--config=" + name
	}
	expect := func(from string, args ...string) {
		t.Helper()
		if c, err := load(t, args...); err != nil || !reflect.DeepEqual(c.OIDC.Extra, want) {
			t.Errorf("from %s: got %+v, %v", from, c, err)
		}
	}
	expect("the flag", with(text)...)
	expect("the file", append(main[:2:2], file(`
oidc-extra-issuers:
  - issuer: https://t.example
    audiences: [a, b]
    namespace: tester
    jwks_url: https://t.example/keys
    ca_cert: /ca
  - issuer: https://w.example
    audiences:
      - a
    namespace: ci-2
`))...)
	for _, none := range []string{"", " ", "[]", "null"} {
		if c, err := load(t, with(none)...); err != nil || len(c.OIDC.Extra) != 0 {
			t.Errorf("%q: got %+v, %v", none, c, err)
		}
	}

	entry := func(issuer, namespace, more string) string {
		return `{"issuer": "` + issuer + `", "namespace": "` + namespace + `", "audiences": ["a"]` + more + `}`
	}
	good := entry("https://t.example", "tester", "")
	bad := []string{"tester", "{}", good, "[" + good + "] []", "[null]", "[{}]", "[" + good + "," + good + "]",
		`[{"issuer": "https://t.example", "namespace": "tester"}]`, `[{"issuer": "https://t.example", "audiences": ["a"]}]`, `[{"audiences": ["a"], "namespace": "tester"}]`,
		`[{"issuer": "https://t.example", "namespace": "tester", "audiences": []}]`, `[{"issuer": "https://t.example", "namespace": "tester", "audiences": ["a", " "]}]`,
		`[{"issuer": "https://t.example", "namespace": "tester", "audiences": "a"}]`, `[{"issuer": "https://t.example", "namespace": 1, "audiences": ["a"]}]`,
		"[" + good + "," + entry("https://t.example", "other", "") + "]", "[" + good + "," + entry("https://T.example/", "other", "") + "]",
		"[" + good + "," + entry("https://o.example", "tester", "") + "]", "[" + good + "," + entry("https://o.example", "Tester", "") + "]"}
	for _, issuer := range []string{"", "t.example", "http://t.example", "https://u:p@t.example", "https://id.example", "https://ID.example/"} {
		bad = append(bad, "["+entry(issuer, "tester", "")+"]")
	}
	for _, namespace := range []string{"", "Tester", "-a", "a:b", "a b", " a", "*", "a*", "a_b", "a.b", `a\n`} {
		bad = append(bad, "["+entry("https://t.example", namespace, "")+"]")
	}
	for _, more := range []string{`, "audience": "a"`, `, "subject_prefix": "x"`, `, "jwks_url": "http://t.example/keys"`, `, "jwks_url": "x"`} {
		bad = append(bad, "["+entry("https://t.example", "tester", more)+"]")
	}
	for _, list := range bad {
		if c, err := load(t, with(list)...); err == nil {
			t.Errorf("took %s: %+v", list, c.OIDC)
		}
	}
	for _, content := range []string{"oidc-extra-issuers: {issuer: https://t.example, audiences: [a], namespace: tester}",
		"oidc-extra-issuers: [{issuer: https://t.example, audiences: [a], namespace: tester, colour: red}]"} {
		if _, err := load(t, append(main[:2:2], file(content))...); err == nil {
			t.Errorf("took the file %s", content)
		}
	}
	if _, err := load(t, "--oidc-extra-issuers="+text); err == nil {
		t.Error("took them without a main issuer")
	}

	t.Setenv("STARPORT_OIDC_EXTRA_ISSUERS", text)
	expect("the environment", main...)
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

func TestUpstreamCA(t *testing.T) {
	mtls := []string{"--mtls-addr=:17501", "--mtls-cert=/c", "--mtls-key=/k", "--mtls-client-ca=/ca", "--mtls-san-suffix=agents.example"}
	with := func(changes map[string]string) (args []string) {
		for name, value := range map[string]string{"ca-url": "https://ca.example", "ca-provisioner": "starport", "ca-root": "/root", "ca-x5c-cert": "/x",
			"ca-x5c-key": "/y", "ca-dns-suffix": "apps.example", "tls-node-identities": "node_1=node-1,node_2=node-2"} {
			if changed, ok := changes[name]; ok {
				value = changed
			}
			if value != "" {
				args = append(args, "--upstream-"+name+"="+value)
			}
		}
		return args
	}
	want := UpstreamCA{URL: "https://ca.example", Provisioner: "starport", RootFile: "/root", CertFile: "/x", KeyFile: "/y", DNSSuffix: "apps.example",
		Nodes: map[domain.Principal]string{"mtls:node-1": "node_1", "mtls:node-2": "node_2"}}
	if c, err := load(t, append(with(nil), mtls...)...); err != nil || !reflect.DeepEqual(c.UpstreamCA, want) {
		t.Errorf("got %+v, %v", c, err)
	}
	if _, err := load(t, with(nil)...); err == nil {
		t.Error("took it without the mtls settings")
	}
	for name, bad := range map[string][]string{
		"ca-url": {"", "http://ca.example", "https://user:x@ca.example", "ca.example"}, "ca-provisioner": {""}, "ca-root": {""}, "ca-x5c-cert": {""}, "ca-x5c-key": {""},
		"ca-dns-suffix":       {"", ".apps.example", "*.example", "Apps.example", "apps..example"},
		"tls-node-identities": {"", "node_1", "=node-1", "node_1=", "node_1=a.b", "node_1=A", "node_1=a,node_1=b", "node_1=a,node_2=a"},
	} {
		for _, value := range bad {
			if _, err := load(t, append(with(map[string]string{name: value}), mtls...)...); err == nil {
				t.Errorf("took %s=%q", name, value)
			}
		}
	}
	for name, value := range map[string]string{"CA_URL": want.URL, "CA_PROVISIONER": "starport", "CA_ROOT": "/root", "CA_X5C_CERT": "/x", "CA_X5C_KEY": "/y",
		"CA_DNS_SUFFIX": "apps.example", "TLS_NODE_IDENTITIES": "node_1=node-1, node_2=node-2"} {
		t.Setenv("STARPORT_UPSTREAM_"+name, value)
	}
	if c, err := load(t, mtls...); err != nil || !reflect.DeepEqual(c.UpstreamCA, want) {
		t.Errorf("from the environment: got %+v, %v", c, err)
	}
}
