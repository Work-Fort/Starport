// SPDX-License-Identifier: Apache-2.0

package stepca

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

const probeTimeout = 10 * time.Second

// Prober implements domain.UpstreamProber.
type Prober struct{ ca *CA }

var _ domain.UpstreamProber = Prober{}

// NewProber returns a Prober. Without ca nothing that needs the internal CA passes.
func NewProber(ca *CA) Prober { return Prober{ca} }

// errLeaf is what is wrong with the certificate of an app.
type errLeaf struct{ error }

// ProbeUpstream implements domain.UpstreamProber. It verifies what Pylon will, and
// never sends anything but the handshake.
func (p Prober) ProbeUpstream(ctx context.Context, at domain.Address, name string, source domain.CASource) error {
	config := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: name}
	switch {
	case source == domain.CASourceInternal && p.ca != nil:
		pool, _, err := p.ca.roots()
		if err != nil {
			return fmt.Errorf("%w: %w", domain.ErrUnavailable, err)
		}
		config.RootCAs = pool
	case source == domain.CASourceSystem:
	default:
		return fmt.Errorf("there is no CA to verify the app with: %w", domain.ErrUnavailable)
	}
	config.VerifyConnection = func(s tls.ConnectionState) error {
		leaf := s.PeerCertificates[0]
		if source == domain.CASourceSystem { // public CAs may add names
			if !slices.Contains(leaf.DNSNames, name) || !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
				return errLeaf{errors.New("it doesn't have the exact name")}
			}
			return nil
		}
		if err := checkLeaf(leaf, name, time.Now()); err != nil {
			return errLeaf{err}
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(at.Host, strconv.Itoa(at.Port)))
	if err != nil {
		return fmt.Errorf("connect to the app: %w", domain.ErrUnavailable)
	}
	defer raw.Close() //nolint:errcheck // nothing was sent that matters
	err = tls.Client(raw, config).HandshakeContext(ctx)
	var untrusted *tls.CertificateVerificationError
	var plain tls.RecordHeaderError
	var leaf errLeaf
	switch {
	case err == nil:
		return nil
	case errors.As(err, &untrusted), errors.As(err, &leaf), errors.As(err, &plain):
		return fmt.Errorf("%w: %w", domain.ErrUpstreamIdentity, err)
	}
	return fmt.Errorf("TLS with the app: %w: %w", domain.ErrUnavailable, err)
}
