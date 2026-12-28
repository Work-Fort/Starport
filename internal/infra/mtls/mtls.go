// SPDX-License-Identifier: Apache-2.0

// Package mtls knows callers by their client certificate.
package mtls

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

// Files are the PEM files of the listener.
type Files struct {
	Cert, Key string // of the server
	ClientCA  string // the only authorities of clients
}

// ServerConfig returns a configuration that only takes clients with a certificate of
// ClientCA. It reads the files again when they change, since certificates can be
// short-lived. Files that it can't use are an error now, and later leave the last
// good ones in place.
func ServerConfig(files Files) (*tls.Config, error) {
	r := &reloader{files: files}
	if err := r.reload(); err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ClientAuth:         tls.RequireAndVerifyClientCert, // current says so too, and replaces this
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) { return r.current(), nil },
	}, nil
}

type reloader struct {
	files Files

	mu     sync.Mutex
	config *tls.Config
	mtimes [3]time.Time
	failed string // the last warning, which isn't repeated for each connection
}

func (r *reloader) current() *tls.Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	failed := ""
	if err := r.reload(); err != nil {
		failed = err.Error()
		if failed != r.failed {
			slog.Warn("mtls: going on with the certificates in use", "err", err)
		}
	}
	r.failed = failed
	return r.config
}

func (r *reloader) reload() error {
	var mtimes [3]time.Time // read first, so that a later change is noticed
	for i, name := range []string{r.files.Cert, r.files.Key, r.files.ClientCA} {
		info, err := os.Stat(name)
		if err != nil {
			return err
		}
		mtimes[i] = info.ModTime()
	}
	if r.config != nil && mtimes == r.mtimes {
		return nil
	}
	certificate, err := tls.LoadX509KeyPair(r.files.Cert, r.files.Key)
	if err != nil {
		return fmt.Errorf("load the server certificate: %w", err)
	}
	pem, err := os.ReadFile(r.files.ClientCA)
	if err != nil {
		return err
	}
	authorities := x509.NewCertPool()
	if !authorities.AppendCertsFromPEM(pem) {
		return fmt.Errorf("no certificates in %s", r.files.ClientCA)
	}
	r.mtimes, r.config = mtimes, &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{certificate},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    authorities,
		NextProtos:   []string{"h2", "http/1.1"},
		// Each connection proves its certificate to the authorities of now.
		SessionTicketsDisabled: true,
	}
	return nil
}

// Identify returns how to know a caller: by the DNS SAN <name>.<suffix> of the
// verified certificate of the connection. Nothing else in the certificate or the
// request counts.
func Identify(suffix string) func(*http.Request) (domain.Principal, error) {
	suffix = "." + strings.ToLower(strings.TrimPrefix(suffix, "."))
	return func(r *http.Request) (domain.Principal, error) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
			return "", refused("Connect with a client certificate.")
		}
		leaf := r.TLS.VerifiedChains[0][0]
		// The handshake checked the time, but a connection can outlive the certificate.
		if now := time.Now(); now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
			return "", refused("The client certificate isn't valid now.")
		}
		if !slices.ContainsFunc(leaf.ExtKeyUsage, func(u x509.ExtKeyUsage) bool {
			return u == x509.ExtKeyUsageClientAuth || u == x509.ExtKeyUsageAny
		}) {
			return "", refused("The certificate isn't for client authentication.")
		}
		var who domain.Principal
		for _, san := range leaf.DNSNames {
			label, ok := strings.CutSuffix(strings.ToLower(san), suffix)
			if !ok {
				continue
			}
			p, err := domain.MTLSPrincipal(label)
			if err != nil {
				continue // more than one label, a wildcard or none
			}
			if who != "" && who != p {
				return "", refused("The client certificate has more than one name.")
			}
			who = p
		}
		if who == "" {
			return "", refused("The client certificate has no DNS name that is accepted here.")
		}
		return who, nil
	}
}

func refused(why string) error {
	return &domain.FieldError{Problem: why, Kind: domain.ErrUnauthenticated}
}
