// SPDX-License-Identifier: Apache-2.0

// Package config reads the bootstrap settings: only what the service needs to
// open its database and listener. Everything else is kept in the database.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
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
)

// Config is the validated bootstrap configuration.
type Config struct {
	Addr     string
	DB       string
	LogLevel slog.Level
	// SecretsDir has the credentials of Starport and the secrets of apps.
	SecretsDir string
	OIDC       OIDC
}

// OIDC is the issuer of the callers' tokens. Without one the API refuses all.
type OIDC struct {
	Issuer     string
	JWKSURL    string
	Audiences  []string
	CACertFile string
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
	flags.String("oidc-issuer", "", "issuer of the tokens that callers sign in with")
	flags.StringSlice("oidc-audience", nil, "accepted audience of the tokens; repeat for more")
	flags.String("oidc-jwks-url", "", "URL of the issuer's keys (default: found by OIDC discovery)")
	flags.String("oidc-ca-cert", "", "file with more certificate authorities for the issuer")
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
	for _, item := range v.GetStringSlice("oidc-audience") { // the environment separates them with commas
		for a := range strings.SplitSeq(item, ",") {
			if a = strings.TrimSpace(a); a != "" {
				cfg.OIDC.Audiences = append(cfg.OIDC.Audiences, a)
			}
		}
	}
	if err := cfg.OIDC.check(); err != nil {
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

func (o OIDC) check() error {
	if o.Issuer == "" {
		if o.JWKSURL != "" || len(o.Audiences) > 0 || o.CACertFile != "" {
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
