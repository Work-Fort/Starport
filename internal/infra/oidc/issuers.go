// SPDX-License-Identifier: Apache-2.0

package oidc

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/Work-Fort/Starport/internal/domain"
)

// Issuers checks tokens of several issuers. Each has a Verifier of its own, which shares
// no keys, authorities or connections with the others.
type Issuers struct {
	byIssuer map[string]*Verifier
}

var _ domain.TokenVerifier = (*Issuers)(nil)

// NewIssuers returns the issuers without keys. Run must be called for them to get any.
// No two may have the same iss claim or namespace.
func NewIssuers(configs ...Config) (*Issuers, error) {
	all := &Issuers{byIssuer: map[string]*Verifier{}}
	namespaces := map[string]bool{}
	for _, cfg := range configs {
		if cfg.Issuer == "" || all.byIssuer[cfg.Issuer] != nil || namespaces[cfg.Namespace] {
			return nil, fmt.Errorf("issuer %q: its URL or namespace is missing or there twice", cfg.Issuer)
		}
		v, err := New(cfg)
		if err != nil {
			return nil, fmt.Errorf("issuer %q: %w", cfg.Issuer, err)
		}
		all.byIssuer[cfg.Issuer], namespaces[cfg.Namespace] = v, true
	}
	return all, nil
}

// Run keeps the keys of every issuer up to date until ctx ends. None waits for another.
func (i *Issuers) Run(ctx context.Context) {
	var running sync.WaitGroup
	for _, v := range i.byIssuer {
		running.Go(func() { v.Run(ctx) })
	}
	running.Wait()
}

// Verify implements domain.TokenVerifier. The iss claim only chooses who checks the
// token: that Verifier checks the claim again, once it knows the signature.
func (i *Issuers) Verify(token string) (domain.Principal, error) {
	tok, err := jwt.ParseSigned(token, algorithms)
	if err != nil {
		return "", invalid(err)
	}
	var claims jwt.Claims
	if err := tok.UnsafeClaimsWithoutVerification(&claims); err != nil {
		return "", invalid(err)
	}
	v := i.byIssuer[claims.Issuer]
	if v == nil {
		return "", invalid(errors.New("unknown issuer"))
	}
	return v.verify(tok)
}
