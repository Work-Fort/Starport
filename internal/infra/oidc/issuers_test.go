// SPDX-License-Identifier: Apache-2.0

package oidc

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
)

func anyURL(string) error { return nil }

func issuersOf(t *testing.T, configs ...Config) *Issuers {
	t.Helper()
	all, err := NewIssuers(configs...)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); all.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return all
}

func TestMultiIssuerIsolation(t *testing.T) {
	// The same key ID everywhere, and a key that only the extra issuer has.
	mainKey, extraKey, only := newEC(t, "same"), newEC(t, "same"), newEC(t, "only")
	main, extra, hanging := newIssuer(t, mainKey.jwk()), newIssuer(t, extraKey.jwk(), only.jwk()), newIssuer(t, mainKey.jwk())
	hanging.hold = make(chan struct{})
	t.Cleanup(func() { close(hanging.hold) })
	all := issuersOf(t, Config{Issuer: main.URL, Audiences: []string{"depot"}, CheckURL: anyURL},
		Config{Issuer: extra.URL, Audiences: []string{"depot"}, Namespace: "tester", CheckURL: anyURL},
		Config{Issuer: hanging.URL, Audiences: []string{"depot"}, Namespace: "hanging", CheckURL: anyURL})
	sub := func(s string) func(map[string]any) { return func(c map[string]any) { c["sub"] = s } }
	for token, want := range map[string]domain.Principal{
		mainKey.sign(t, claims(main.URL, sub("tester:x"))): "user:tester:x",
		extraKey.sign(t, claims(extra.URL, sub("x"))):      "oidc:tester:x",
		only.sign(t, claims(extra.URL, sub("user:x"))):     "oidc:tester:user:x",
	} {
		eventually(t, func() bool { _, err := all.Verify(token); return !errors.Is(err, domain.ErrUnavailable) })
		if got, err := all.Verify(token); err != nil || got != want {
			t.Errorf("got %q, %v, want %q", got, err, want)
		}
	}
	for name, token := range map[string]string{
		"main by the extra key":            extraKey.sign(t, claims(main.URL, nil)),
		"main by a key only the other has": only.sign(t, claims(main.URL, nil)),
		"extra by the main key":            mainKey.sign(t, claims(extra.URL, nil)),
		"main without a kid":               signer{only.key, only.alg, ""}.sign(t, claims(main.URL, nil)),
		"unknown issuer":                   mainKey.sign(t, claims("https://other.example", nil)),
		"no issuer":                        mainKey.sign(t, claims("", nil)),
		"issuer that only looks like it":   mainKey.sign(t, claims(main.URL+"/", nil)),
		"extra without a subject":          extraKey.sign(t, claims(extra.URL, sub(""))),
		"garbage":                          "x",
	} {
		if got, err := all.Verify(token); !errors.Is(err, domain.ErrUnauthenticated) {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
	if _, err := all.Verify(mainKey.sign(t, claims(hanging.URL, nil))); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("an issuer that doesn't answer: %v", err)
	}
	extra.Close()
	if _, err := all.Verify(mainKey.sign(t, claims(main.URL, nil))); err != nil {
		t.Errorf("without the extra issuer: %v", err)
	}
}

// TestIssuersHaveTheirOwnAuthoritiesAndChecks: what one issuer trusts or refuses isn't
// what another does.
func TestIssuersHaveTheirOwnAuthoritiesAndChecks(t *testing.T) {
	key := newEC(t, "a")
	set := newIssuer(t, key.jwk())
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(set.jwks.Load().(string))) }))
	t.Cleanup(secure.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: secure.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	all, err := NewIssuers(
		Config{Issuer: "https://main.example", JWKSURL: secure.URL, CheckURL: anyURL},
		Config{Issuer: "https://trusts.example", JWKSURL: secure.URL, CACertFile: ca, Namespace: "trusts", CheckURL: anyURL},
		Config{Issuer: "https://refused.example", JWKSURL: secure.URL, CACertFile: ca, Namespace: "refused", CheckURL: func(string) error { return errors.New("refused") }})
	if err != nil {
		t.Fatal(err)
	}
	for name, ok := range map[string]bool{"main": false, "trusts": true, "refused": false} {
		if err := all.byIssuer["https://"+name+".example"].refresh(t.Context()); (err == nil) != ok {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestIssuersThatClash(t *testing.T) {
	main := Config{Issuer: "https://a.example"}
	for name, extra := range map[string][]Config{
		"same issuer":      {{Issuer: "https://a.example", Namespace: "x"}},
		"no issuer":        {{Namespace: "x"}},
		"no namespace":     {{Issuer: "https://b.example"}},
		"bad namespace":    {{Issuer: "https://b.example", Namespace: "x:y"}},
		"same namespace":   {{Issuer: "https://b.example", Namespace: "x"}, {Issuer: "https://c.example", Namespace: "x"}},
		"no such CA files": {{Issuer: "https://b.example", Namespace: "x", CACertFile: "/does/not/exist"}},
	} {
		if _, err := NewIssuers(append([]Config{main}, extra...)...); err == nil {
			t.Errorf("took it: %s", name)
		}
	}
}
