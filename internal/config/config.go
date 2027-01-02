// SPDX-License-Identifier: Apache-2.0

// Package config reads the bootstrap settings: only what the service needs to
// open its database and listener. Everything else is kept in the database.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	envPrefix   = "STARPORT"
	defaultBind = "127.0.0.1"
	defaultPort = 17500

	extraIssuersKey = "oidc-extra-issuers"
)

// Config is the validated bootstrap configuration.
type Config struct {
	Addr     string
	DB       string
	LogLevel slog.Level
	// SecretsDir has the credentials of Starport and the secrets of apps.
	SecretsDir string
	OIDC       OIDC
	MTLS       MTLS
	UpstreamCA UpstreamCA
	Runtime    Runtime
}

// The kinds of runtimes.
const (
	RuntimeNexus     = "nexus"
	RuntimeContainer = "container"
)

// Runtime is what runs the components of apps.
type Runtime struct {
	// Kind is RuntimeNexus or RuntimeContainer. The other fields are only for the latter.
	Kind string
	// Engine is unix:// and the path of the socket of Docker or Podman, or empty to look
	// for one.
	Engine string
	// RegistryCredential is the name of the credential that the engine pulls with.
	RegistryCredential string
}

// UpstreamCA is the CA that issues the certificates of apps for the hop from Pylon.
// Without URL there is none, and nothing of it is served.
type UpstreamCA struct {
	URL         string
	Provisioner string
	RootFile    string
	CertFile    string
	KeyFile     string
	// DNSSuffix is the domain below which the names of apps are, one label each.
	DNSSuffix string
	// Nodes says which node each name in a client certificate stands for.
	Nodes map[domain.Principal]string
}

// MTLS is the listener for callers with a client certificate. Without Addr there is none.
type MTLS struct {
	Addr         string
	CertFile     string
	KeyFile      string
	ClientCAFile string
	// SANSuffix is the domain below which the DNS SANs of callers are, in lower
	// case and without a leading dot.
	SANSuffix string
}

// OIDC is the issuer of the callers' tokens. Without one the API refuses all.
type OIDC struct {
	Issuer     string
	JWKSURL    string
	Audiences  []string
	CACertFile string
	// Extra are more issuers, whose callers are kept apart from those of Issuer.
	Extra []ExtraIssuer
}

// ExtraIssuer is one entry of oidc-extra-issuers. Its callers are oidc:<Namespace>:<sub>.
type ExtraIssuer struct {
	Issuer     string   `json:"issuer"`
	Audiences  []string `json:"audiences"`
	Namespace  string   `json:"namespace"`
	JWKSURL    string   `json:"jwks_url"`
	CACertFile string   `json:"ca_cert"`
}

// AddFlags declares every setting on flags. Each is also read from the
// environment (--log-level is STARPORT_LOG_LEVEL) and the config file.
func AddFlags(flags *pflag.FlagSet) {
	flags.String("config", "", "config file (default <XDG_CONFIG_HOME>/starport/config.yaml, if it exists)")
	flags.String("bind", defaultBind, "address to listen on")
	flags.Int("port", defaultPort, "port to listen on")
	flags.String("db", "", "SQLite database file, or postgres:// URL (default <XDG_STATE_HOME>/starport/starport.db)")
	flags.String("log-level", "info", "debug, info, warn or error")
	flags.String("secrets-dir", "", "directory with credentials/<name> and secrets/<ref_id>/<version>")
	flags.String("runtime", RuntimeNexus, "what runs apps: nexus, or container for a local Docker or Podman")
	flags.String("container-engine", "", "unix:///path of the engine's socket for --runtime=container (default: DOCKER_HOST, or the first one found)")
	flags.String("container-registry-credential", "", "name of the credential, <user>:<password>, that the engine pulls images with")
	flags.String("oidc-issuer", "", "issuer of the tokens that callers sign in with")
	flags.StringSlice("oidc-audience", nil, "accepted audience of the tokens; repeat for more")
	flags.String("oidc-jwks-url", "", "URL of the issuer's keys (default: found by OIDC discovery)")
	flags.String("oidc-ca-cert", "", "file with more certificate authorities for the issuer")
	flags.String(extraIssuersKey, "", "JSON list of more issuers, each with issuer, audiences, namespace and optionally jwks_url and ca_cert (config file: a YAML list); "+
		"their callers are oidc:<namespace>:<sub>, so never give a namespace to another issuer while grants name it")
	flags.String("mtls-addr", "", "host:port to listen on for callers with a client certificate; needs the other mtls settings")
	flags.String("mtls-cert", "", "file with the server certificate of that listener (PEM)")
	flags.String("mtls-key", "", "file with the key of --mtls-cert (PEM)")
	flags.String("mtls-client-ca", "", "file with the certificate authorities of the callers (PEM)")
	flags.String("mtls-san-suffix", "", "domain of the callers' DNS SANs: agents.example takes <name>.agents.example")
	flags.String("upstream-ca-url", "", "https URL of the step-ca that issues the certificates of apps; needs the other upstream settings and the mtls ones")
	flags.String("upstream-ca-provisioner", "", "name of its X5C provisioner")
	flags.String("upstream-ca-root", "", "file with the only root certificates trusted for that CA and what it issues (PEM)")
	flags.String("upstream-ca-x5c-cert", "", "file with the certificate that the provisioner knows Starport by, the leaf first (PEM)")
	flags.String("upstream-ca-x5c-key", "", "file with the key of --upstream-ca-x5c-cert, only readable by its owner (PEM)")
	flags.String("upstream-ca-dns-suffix", "", "domain of the names of apps: app-upstream.example takes <label>.app-upstream.example")
	flags.StringSlice("upstream-tls-node-identities", nil, "Nexus nodes that may ask for those certificates, each <node ID>=<name in its client certificate>; repeat for more")
}

// Load reads the settings from flags, the environment and the config file, in
// that order of precedence, and validates them.
func Load(flags *pflag.FlagSet) (*Config, error) {
	v := viper.New()
	v.SetEnvPrefix(envPrefix)
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	v.AutomaticEnv()
	if err := v.BindPFlags(flags); err != nil {
		return nil, err
	}

	file, explicit := v.GetString("config"), true
	if file == "" {
		explicit = false
		// Without a home directory there is no default file, which is fine.
		if dir, err := xdgDir("XDG_CONFIG_HOME", ".config"); err == nil {
			file = filepath.Join(dir, "config.yaml")
		}
	}
	if file != "" {
		v.SetConfigFile(file)
		if err := v.ReadInConfig(); err != nil && (explicit || !errors.Is(err, os.ErrNotExist)) {
			return nil, fmt.Errorf("read config: %w", err)
		}
	}

	port := v.GetInt("port")
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("port %q is not between 1 and 65535", v.GetString("port"))
	}
	cfg := &Config{Addr: net.JoinHostPort(v.GetString("bind"), strconv.Itoa(port)), DB: v.GetString("db")}
	if err := cfg.LogLevel.UnmarshalText([]byte(v.GetString("log-level"))); err != nil {
		return nil, fmt.Errorf("log-level: %w", err)
	}
	cfg.SecretsDir = v.GetString("secrets-dir")
	cfg.OIDC = OIDC{Issuer: v.GetString("oidc-issuer"), JWKSURL: v.GetString("oidc-jwks-url"), CACertFile: v.GetString("oidc-ca-cert")}
	cfg.OIDC.Audiences = list(v, "oidc-audience")
	var err error
	if cfg.OIDC.Extra, err = extraIssuers(v.Get(extraIssuersKey)); err != nil {
		return nil, fmt.Errorf("%s: %w", extraIssuersKey, err)
	}
	if err := cfg.OIDC.check(); err != nil {
		return nil, err
	}
	cfg.MTLS = MTLS{Addr: v.GetString("mtls-addr"), CertFile: v.GetString("mtls-cert"), KeyFile: v.GetString("mtls-key"),
		ClientCAFile: v.GetString("mtls-client-ca"), SANSuffix: v.GetString("mtls-san-suffix")}
	if cfg.MTLS != (MTLS{}) {
		if err := cfg.MTLS.check(); err != nil {
			return nil, err
		}
		cfg.MTLS.SANSuffix = strings.ToLower(strings.TrimPrefix(cfg.MTLS.SANSuffix, "."))
	}
	cfg.UpstreamCA = UpstreamCA{URL: v.GetString("upstream-ca-url"), Provisioner: v.GetString("upstream-ca-provisioner"),
		RootFile: v.GetString("upstream-ca-root"), CertFile: v.GetString("upstream-ca-x5c-cert"), KeyFile: v.GetString("upstream-ca-x5c-key"),
		DNSSuffix: v.GetString("upstream-ca-dns-suffix")}
	if cfg.UpstreamCA.Nodes, err = nodeIdentities(list(v, "upstream-tls-node-identities")); err != nil {
		return nil, err
	}
	if err := cfg.UpstreamCA.check(cfg.MTLS); err != nil {
		return nil, err
	}
	cfg.Runtime = Runtime{Kind: v.GetString("runtime"), Engine: v.GetString("container-engine"), RegistryCredential: v.GetString("container-registry-credential")}
	if err := cfg.Runtime.check(cfg.UpstreamCA); err != nil {
		return nil, err
	}
	if cfg.DB == "" {
		dir, err := xdgDir("XDG_STATE_HOME", ".local/state")
		if err != nil {
			return nil, fmt.Errorf("no place for the database, set db: %w", err)
		}
		cfg.DB = filepath.Join(dir, "starport.db")
	}
	return cfg, nil
}

// list returns a setting with several values. The environment separates them with commas.
func list(v *viper.Viper, name string) (out []string) {
	for _, item := range v.GetStringSlice(name) {
		for a := range strings.SplitSeq(item, ",") {
			if a = strings.TrimSpace(a); a != "" {
				out = append(out, a)
			}
		}
	}
	return out
}

// extraIssuers decodes the list of the config file, or the same as JSON from a flag or the
// environment. A field that it doesn't know is an error, and so is a value of another type.
func extraIssuers(raw any) (out []ExtraIssuer, err error) {
	text, ok := raw.(string)
	if !ok {
		document, err := json.Marshal(raw)
		if err != nil {
			return nil, err
		}
		text = string(document)
	}
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	in := json.NewDecoder(strings.NewReader(text))
	in.DisallowUnknownFields()
	if err := in.Decode(&out); err != nil {
		return nil, fmt.Errorf("want a list of issuers: %w", err)
	}
	if _, err := in.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("want one list and nothing after it")
	}
	return out, nil
}

// nodeIdentities reads <node ID>=<name>. Neither may be there twice: a certificate that
// nodes share says nothing about which of them calls.
func nodeIdentities(items []string) (map[domain.Principal]string, error) {
	var out map[domain.Principal]string
	nodes := map[string]bool{}
	for _, item := range items {
		node, name, _ := strings.Cut(item, "=")
		who, err := domain.MTLSPrincipal(name)
		if err != nil || node == "" {
			return nil, fmt.Errorf("upstream-tls-node-identities: %q isn't <node ID>=<name>, with one DNS label in lower case", item)
		}
		if out[who] != "" || nodes[node] {
			return nil, fmt.Errorf("upstream-tls-node-identities: %q has a node or a name for the second time", item)
		}
		if out == nil {
			out = map[domain.Principal]string{}
		}
		out[who], nodes[node] = node, true
	}
	return out, nil
}

func (u UpstreamCA) check(m MTLS) error {
	given := 0
	values := []string{u.URL, u.Provisioner, u.RootFile, u.CertFile, u.KeyFile, u.DNSSuffix}
	for _, v := range values {
		if v != "" {
			given++
		}
	}
	if given == 0 && len(u.Nodes) == 0 {
		return nil
	}
	if given < len(values) || len(u.Nodes) == 0 {
		return errors.New("upstream-ca-url, -provisioner, -root, -x5c-cert, -x5c-key and -dns-suffix, and upstream-tls-node-identities, are needed together")
	}
	if m.Addr == "" {
		return errors.New("upstream-ca-url needs the mtls settings: nodes only call that listener")
	}
	if err := domain.CheckURL(u.URL); err != nil || !strings.HasPrefix(u.URL, "https://") {
		return errors.New("upstream-ca-url: want an https:// URL without a user or query")
	}
	if domain.CheckServerNameBelow("app."+u.DNSSuffix, u.DNSSuffix) != nil {
		return fmt.Errorf("upstream-ca-dns-suffix %q is not a domain in lower case such as app-upstream.example", u.DNSSuffix)
	}
	return nil
}

func (r Runtime) check(u UpstreamCA) error {
	switch r.Kind {
	case RuntimeNexus:
		if r.Engine != "" || r.RegistryCredential != "" {
			return errors.New("the container settings need runtime container")
		}
	case RuntimeContainer:
		if path, ok := strings.CutPrefix(r.Engine, "unix://"); r.Engine != "" && (!ok || !filepath.IsAbs(path)) {
			return errors.New("container-engine: want unix:// and the absolute path of a local socket")
		}
		if u.URL != "" {
			return errors.New("upstream-ca-url needs runtime nexus: only its nodes keep the keys of apps")
		}
	default:
		return fmt.Errorf("runtime %q is neither nexus nor container", r.Kind)
	}
	return nil
}

func (o OIDC) check() error {
	if o.Issuer == "" {
		if o.JWKSURL != "" || len(o.Audiences) > 0 || o.CACertFile != "" || len(o.Extra) > 0 {
			return errors.New("the oidc settings need oidc-issuer")
		}
		return nil
	}
	// Without an audience, tokens for any other service would do.
	if len(o.Audiences) == 0 {
		return errors.New("oidc-issuer needs oidc-audience")
	}
	if err := domain.CheckURL(o.Issuer); err != nil {
		return fmt.Errorf("oidc-issuer: %w", err)
	}
	if o.JWKSURL != "" {
		if err := domain.CheckURL(o.JWKSURL); err != nil {
			return fmt.Errorf("oidc-jwks-url: %w", err)
		}
	}
	issuers, namespaces := map[string]bool{sameIssuer(o.Issuer): true}, map[string]bool{}
	for i, e := range o.Extra {
		if err := e.check(); err != nil {
			return fmt.Errorf("%s[%d]: %w", extraIssuersKey, i, err)
		}
		issuer := sameIssuer(e.Issuer)
		if issuers[issuer] {
			return fmt.Errorf("%s[%d]: issuer %q is there twice", extraIssuersKey, i, e.Issuer)
		}
		if namespaces[e.Namespace] { // all are in lower case
			return fmt.Errorf("%s[%d]: namespace %q is there twice", extraIssuersKey, i, e.Namespace)
		}
		issuers[issuer], namespaces[e.Namespace] = true, true
	}
	return nil
}

func (e ExtraIssuer) check() error {
	if err := domain.CheckURL(e.Issuer); err != nil {
		return fmt.Errorf("issuer: %w", err)
	}
	if len(e.Audiences) == 0 || slices.ContainsFunc(e.Audiences, func(a string) bool { return strings.TrimSpace(a) == "" }) {
		return errors.New("audiences: want at least one, and none empty")
	}
	if err := domain.CheckNamespace(e.Namespace); err != nil {
		return fmt.Errorf("namespace %q: %w", e.Namespace, err)
	}
	if e.JWKSURL != "" {
		if err := domain.CheckURL(e.JWKSURL); err != nil {
			return fmt.Errorf("jwks_url: %w", err)
		}
	}
	return nil
}

// sameIssuer returns what the spellings of one issuer's URL have in common. Tokens are
// still only taken with the exact one.
func sameIssuer(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.Host = strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/")
}

var sanSuffixRE = regexp.MustCompile(`^(?i)\.?[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

func (m MTLS) check() error {
	if m.Addr == "" || m.CertFile == "" || m.KeyFile == "" || m.ClientCAFile == "" || m.SANSuffix == "" {
		return errors.New("mtls-addr, mtls-cert, mtls-key, mtls-client-ca and mtls-san-suffix are needed together")
	}
	_, port, err := net.SplitHostPort(m.Addr)
	if err != nil {
		return fmt.Errorf("mtls-addr: %w", err)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("mtls-addr: port %q is not between 1 and 65535", port)
	}
	if !sanSuffixRE.MatchString(m.SANSuffix) {
		return fmt.Errorf("mtls-san-suffix %q is not a domain such as agents.example", m.SANSuffix)
	}
	return nil
}

func xdgDir(env, fallback string) (string, error) {
	base := os.Getenv(env)
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, fallback)
	}
	return filepath.Join(base, "starport"), nil
}
