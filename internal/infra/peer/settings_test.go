// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

type settings struct{ now domain.Settings }

func (s settings) Settings(context.Context) (domain.Settings, error) { return s.now, nil }

type credentials map[string]string

func (c credentials) Credential(_ context.Context, name string) (domain.Secret, error) {
	if c[name] == "" {
		return domain.Secret{}, domain.ErrSecretsMissing
	}
	return domain.NewSecret([]byte(c[name])), nil
}

// identity returns a certificate for a name and its key.
func identity(t *testing.T, name string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	of := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotAfter: time.Now().Add(time.Hour)}
	certificate, err := x509.CreateCertificate(rand.Reader, of, of, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate})) +
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}))
}

func TestPeersKnowStarportByItsCertificate(t *testing.T) {
	var caller string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller = r.TLS.PeerCertificates[0].Subject.CommonName
		w.WriteHeader(http.StatusNotFound)
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()

	held := credentials{"peer": identity(t, "one"), "ca": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))}
	s := domain.Settings{PylonURL: server.URL, PeerCredential: "peer", PeerCA: "ca"}
	slot := domain.IngressSlot{RouteID: "rt_1", EndpointID: "ep_1"}
	ask := func() error {
		_, err := New(settings{s}, held).Routes(t.Context(), slot.RouteID)
		return err
	}
	if err := ask(); err == nil || caller != "one" {
		t.Errorf("Pylon was called by %q: %v", caller, err)
	}
	// A new certificate counts without a restart.
	peers := New(settings{s}, held)
	for _, name := range []string{"two", "three"} {
		held["peer"] = identity(t, name)
		_, _ = peers.Routes(t.Context(), slot.RouteID)
		if caller != name {
			t.Errorf("Pylon was called by %q, want %s", caller, name)
		}
	}
	held["peer"] = "-----BEGIN " + "PRIVATE KEY-----\nhunter2\n"
	if err := ask(); !errors.Is(err, domain.ErrUnavailable) || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("with a broken certificate: %v", err)
	}
	delete(held, "peer")
	if err := ask(); !errors.Is(err, domain.ErrSecretsMissing) {
		t.Errorf("without a certificate: %v", err)
	}
	s.PylonURL = ""
	if err := ask(); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("without Pylon: %v", err)
	}
}
