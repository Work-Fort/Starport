// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"sync"

	"github.com/Work-Fort/Starport/internal/domain"
)

// Peers implements domain.Gateway, domain.Nodes and domain.CatalogApprovals for the services that the settings
// name. It reads settings and credentials for each call, so a change of them needs
// no restart.
type Peers struct {
	settings    domain.SettingsReader
	credentials domain.CredentialSource

	mu    sync.Mutex
	known [sha256.Size]byte // what client was made from
	http  *http.Client
}

var (
	_ domain.Gateway = (*Peers)(nil)
	_ domain.Nodes   = (*Peers)(nil)

	_ domain.CatalogApprovals = (*Peers)(nil)
)

// New returns Peers.
func New(settings domain.SettingsReader, credentials domain.CredentialSource) *Peers {
	return &Peers{settings: settings, credentials: credentials}
}

// client returns a client that knows Starport's certificate, and trusts that of the
// peers. It is the same one until the credentials change.
func (p *Peers) client(ctx context.Context, s domain.Settings) (*http.Client, error) {
	var identity, roots []byte
	for _, c := range []struct {
		name string
		to   *[]byte
	}{{s.PeerCredential, &identity}, {s.PeerCA, &roots}} {
		if c.name == "" {
			continue
		}
		secret, err := p.credentials.Credential(ctx, c.name)
		if err != nil {
			return nil, err
		}
		*c.to = secret.Bytes()
	}
	defer clear(identity)
	key := sha256.Sum256(fmt.Appendf(nil, "%x %x", sha256.Sum256(identity), sha256.Sum256(roots)))
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.http != nil && p.known == key {
		return p.http, nil
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if len(identity) > 0 {
		certificate, err := tls.X509KeyPair(identity, identity)
		if err != nil {
			// The cause could quote the key.
			return nil, fmt.Errorf("credential %q isn't a certificate with its key: %w", s.PeerCredential, domain.ErrUnavailable)
		}
		config.Certificates = []tls.Certificate{certificate}
	}
	if len(roots) > 0 {
		config.RootCAs = x509.NewCertPool()
		if !config.RootCAs.AppendCertsFromPEM(roots) {
			return nil, fmt.Errorf("credential %q has no certificate: %w", s.PeerCA, domain.ErrUnavailable)
		}
	}
	if p.http != nil {
		p.http.CloseIdleConnections()
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = config
	p.http, p.known = &http.Client{Transport: transport}, key
	return p.http, nil
}

// to returns a client of the service that pick finds in the settings.
func (p *Peers) to(ctx context.Context, what string, pick func(domain.Settings) string) (*Client, error) {
	s, err := p.settings.Settings(ctx)
	if err != nil {
		return nil, err
	}
	base := pick(s)
	if base == "" {
		return nil, fmt.Errorf("the settings have no URL for %s: %w", what, domain.ErrUnavailable)
	}
	client, err := p.client(ctx, s)
	if err != nil {
		return nil, err
	}
	return NewClient(base, client)
}

func (p *Peers) pylon(ctx context.Context) (*Pylon, error) {
	var instances []string
	c, err := p.to(ctx, "pylon", func(s domain.Settings) string {
		instances = s.PylonInstances
		return s.PylonURL
	})
	if err != nil {
		return nil, err
	}
	readers := make([]*Client, len(instances))
	for i, url := range instances {
		if readers[i], err = p.to(ctx, "pylon", func(domain.Settings) string { return url }); err != nil {
			return nil, err
		}
	}
	return NewPylon(c, readers...), nil
}

// HTTP returns the client that knows Starport's certificate and trusts the peers.
func (p *Peers) HTTP(ctx context.Context) (*http.Client, error) {
	s, err := p.settings.Settings(ctx)
	if err != nil {
		return nil, err
	}
	return p.client(ctx, s)
}

// Routes implements domain.Gateway.
func (p *Peers) Routes(ctx context.Context, id string) ([]domain.Route, error) {
	g, err := p.pylon(ctx)
	if err != nil {
		return nil, err
	}
	return g.Routes(ctx, id)
}

// Endpoint implements domain.Gateway.
func (p *Peers) Endpoint(ctx context.Context, id string) (domain.Endpoint, error) {
	g, err := p.pylon(ctx)
	if err != nil {
		return domain.Endpoint{}, err
	}
	return g.Endpoint(ctx, id)
}

// PointEndpoint implements domain.Gateway.
func (p *Peers) PointEndpoint(ctx context.Context, e domain.Endpoint, to *domain.Address) (int64, error) {
	g, err := p.pylon(ctx)
	if err != nil {
		return 0, err
	}
	return g.PointEndpoint(ctx, e, to)
}

// CatalogSources implements domain.CatalogApprovals.
func (p *Peers) CatalogSources(ctx context.Context) ([]domain.CatalogSource, error) {
	g, err := p.pylon(ctx)
	if err != nil {
		return nil, err
	}
	return g.CatalogSources(ctx)
}

// Publishing implements domain.Nodes.
func (p *Peers) Publishing(ctx context.Context, node string) (domain.NodePublishing, error) {
	c, err := p.to(ctx, "node "+node, func(s domain.Settings) string { return s.Nodes[node] })
	if err != nil {
		return domain.NodePublishing{}, err
	}
	return NewNodes(map[string]*Client{node: c}).Publishing(ctx, node)
}
