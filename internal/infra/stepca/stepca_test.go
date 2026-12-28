// SPDX-License-Identifier: Apache-2.0

package stepca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/catest"
)

const app = "wiki.apps.example"

func request(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: []string{app}}, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

func client(t *testing.T, fake *catest.CA) *CA {
	t.Helper()
	ca, err := New(Config{URL: fake.URL, Provisioner: catest.Provisioner, Root: fake.RootFile, Cert: fake.Cert, Key: fake.Key})
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func TestSign(t *testing.T) {
	fake := catest.New(t)
	ca := client(t, fake)
	for _, withRoot := range []bool{false, true} {
		if withRoot {
			fake.Behave(catest.Behave{Chain: func(leaf *x509.Certificate) []string {
				return []string{catest.PEM(leaf), catest.PEM(fake.Between.Cert), catest.PEM(fake.Root.Cert)}
			}})
		}
		c, err := ca.SignUpstream(t.Context(), request(t), app)
		if err != nil {
			t.Fatal(err)
		}
		chain, err := parse(c.ChainPEM)
		if err != nil || len(chain) != 2 || !chain[1].Equal(fake.Between.Cert) || c.CAPEM != catest.PEM(fake.Root.Cert) {
			t.Fatalf("got %+v, %v", c, err)
		}
		sum := sha256.Sum256(chain[0].Raw)
		if c.Serial != chain[0].SerialNumber.Text(16) || c.SHA256 != hex.EncodeToString(sum[:]) || !c.NotBefore.Equal(chain[0].NotBefore) || !c.NotAfter.Equal(chain[0].NotAfter) {
			t.Errorf("it isn't described as it is: %+v", c)
		}
	}
	// New files count without a restart.
	fake.NewCredential()
	if _, err := ca.SignUpstream(t.Context(), request(t), app); err != nil {
		t.Error(err)
	}
	fake.Write(fake.RootFile, catest.PEM(catest.NewAuthority(t, nil).Cert))
	if _, err := ca.SignUpstream(t.Context(), request(t), app); !errors.Is(err, domain.ErrRefused) {
		t.Errorf("another root is trusted: %v", err)
	}
}

// TestWhatTheCAMustNotIssue: nothing that is wrong is ever given on. The CA signed
// something, so what became of it isn't known.
func TestWhatTheCAMustNotIssue(t *testing.T) {
	fake := catest.New(t)
	other := catest.NewAuthority(t, nil)
	strange := other.Sign(catest.Leaf(app), other.Cert.PublicKey)
	shape := func(change func(*x509.Certificate)) catest.Behave { return catest.Behave{Shape: change} }
	chain := func(change func(leaf *x509.Certificate) []string) catest.Behave { return catest.Behave{Chain: change} }
	for name, b := range map[string]catest.Behave{
		"wrong SAN":     shape(func(c *x509.Certificate) { c.DNSNames = []string{"blog.apps.example"} }),
		"extra SAN":     shape(func(c *x509.Certificate) { c.DNSNames = append(c.DNSNames, "blog.apps.example") }),
		"extra address": shape(func(c *x509.Certificate) { c.IPAddresses = []net.IP{net.IPv4(10, 0, 0, 1)} }),
		"extra URI":     shape(func(c *x509.Certificate) { c.URIs = []*url.URL{{Scheme: "spiffe", Host: "x"}} }),
		"wildcard":      shape(func(c *x509.Certificate) { c.DNSNames = []string{"*.apps.example"} }),
		"no SAN":        shape(func(c *x509.Certificate) { c.DNSNames = nil }),
		"clientAuth":    shape(func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} }),
		"both uses":     shape(func(c *x509.Certificate) { c.ExtKeyUsage = append(c.ExtKeyUsage, x509.ExtKeyUsageClientAuth) }),
		"any use":       shape(func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageAny} }),
		"no use":        shape(func(c *x509.Certificate) { c.ExtKeyUsage = nil }),
		"an authority":  shape(func(c *x509.Certificate) { c.IsCA, c.BasicConstraintsValid = true, true }),
		"expired": shape(func(c *x509.Certificate) {
			c.NotBefore, c.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
		}),
		"not yet valid": shape(func(c *x509.Certificate) { c.NotBefore = time.Now().Add(30 * time.Minute) }),
		"another CA":    chain(func(*x509.Certificate) []string { return []string{catest.PEM(strange), catest.PEM(other.Cert)} }),
		"another key": chain(func(*x509.Certificate) []string {
			return []string{catest.PEM(fake.Between.Sign(catest.Leaf(app), other.Cert.PublicKey)), catest.PEM(fake.Between.Cert)}
		}),
		"no intermediate": chain(func(leaf *x509.Certificate) []string { return []string{catest.PEM(leaf)} }),
		"wrong order": chain(func(leaf *x509.Certificate) []string {
			return []string{catest.PEM(fake.Between.Cert), catest.PEM(leaf)}
		}),
		"something else": chain(func(leaf *x509.Certificate) []string {
			return []string{catest.PEM(leaf), "hello", catest.PEM(fake.Between.Cert)}
		}),
		"nothing":    chain(func(*x509.Certificate) []string { return []string{""} }),
		"no answer":  {Lose: true},
		"broken":     {Status: 500},
		"a redirect": {Status: 307},
	} {
		fake.Behave(b)
		c, err := client(t, fake).SignUpstream(t.Context(), request(t), app)
		if err == nil || errors.Is(err, domain.ErrRefused) || c != (domain.UpstreamCertificate{}) {
			t.Errorf("%s: got %+v, %v", name, c, err)
		}
	}
	for _, status := range []int{400, 401, 403, 429} {
		fake.Behave(catest.Behave{Status: status})
		if _, err := client(t, fake).SignUpstream(t.Context(), request(t), app); !errors.Is(err, domain.ErrRefused) {
			t.Errorf("%d: got %v", status, err)
		}
	}
}

func TestFilesThatCantBeUsed(t *testing.T) {
	for name, spoil := range map[string]func(*catest.CA) error{
		"no bundle":       func(ca *catest.CA) error { return os.Remove(ca.RootFile) },
		"an empty bundle": func(ca *catest.CA) error { return os.WriteFile(ca.RootFile, nil, 0o600) },
		"no authority": func(ca *catest.CA) error {
			ca.Write(ca.RootFile, catest.PEM(ca.Root.Sign(catest.Leaf(app), ca.Root.Cert.PublicKey)))
			return nil
		},
		"no certificate":    func(ca *catest.CA) error { return os.Remove(ca.Cert) },
		"no key":            func(ca *catest.CA) error { return os.Remove(ca.Key) },
		"a key for all":     func(ca *catest.CA) error { return os.Chmod(ca.Key, 0o644) },
		"a key for a group": func(ca *catest.CA) error { return os.Chmod(ca.Key, 0o640) },
		"another key": func(ca *catest.CA) error {
			was, err := os.ReadFile(ca.Cert)
			ca.NewCredential()
			ca.Write(ca.Cert, string(was))
			return err
		},
	} {
		fake := catest.New(t)
		ca := client(t, fake)
		if err := spoil(fake); err != nil {
			t.Fatal(err)
		}
		if _, err := New(ca.config); err == nil || strings.Contains(err.Error(), "BEGIN") {
			t.Errorf("%s: got %v", name, err)
		}
		if _, err := ca.SignUpstream(t.Context(), request(t), app); !errors.Is(err, domain.ErrRefused) || fake.Signed() > 0 {
			t.Errorf("%s, later: got %v", name, err)
		}
	}
}

func TestProbe(t *testing.T) {
	fake := catest.New(t)
	ca, other := client(t, fake), catest.NewAuthority(t, nil)
	good := fake.Between.Issue(catest.Leaf(app), fake.Between)
	leaf := func(change func(*x509.Certificate)) *tls.Certificate {
		c := catest.Leaf(app)
		change(c)
		out := fake.Between.Issue(c, fake.Between)
		return &out
	}
	strange, alone := other.Issue(catest.Leaf(app)), fake.Between.Issue(catest.Leaf(app))
	for name, c := range map[string]struct {
		shows  *tls.Certificate // nil: no TLS
		prober Prober
		source domain.CASource
		want   error
	}{
		"good":            {&good, NewProber(ca), domain.CASourceInternal, nil},
		"no CA":           {&good, NewProber(nil), domain.CASourceInternal, domain.ErrUnavailable},
		"no source":       {&good, NewProber(ca), "", domain.ErrUnavailable},
		"system":          {&good, NewProber(ca), domain.CASourceSystem, domain.ErrUpstreamIdentity},
		"no TLS":          {nil, NewProber(ca), domain.CASourceInternal, domain.ErrUpstreamIdentity},
		"another CA":      {&strange, NewProber(ca), domain.CASourceInternal, domain.ErrUpstreamIdentity},
		"no intermediate": {&alone, NewProber(ca), domain.CASourceInternal, domain.ErrUpstreamIdentity},
		"wrong SAN":       {leaf(func(c *x509.Certificate) { c.DNSNames = []string{"b.apps.example"} }), NewProber(ca), domain.CASourceInternal, domain.ErrUpstreamIdentity},
		"extra SAN":       {leaf(func(c *x509.Certificate) { c.DNSNames = append(c.DNSNames, "b.apps.example") }), NewProber(ca), domain.CASourceInternal, domain.ErrUpstreamIdentity},
		"wildcard":        {leaf(func(c *x509.Certificate) { c.DNSNames = []string{"*.apps.example"} }), NewProber(ca), domain.CASourceInternal, domain.ErrUpstreamIdentity},
		"clientAuth":      {leaf(func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} }), NewProber(ca), domain.CASourceInternal, domain.ErrUpstreamIdentity},
		"both uses":       {leaf(func(c *x509.Certificate) { c.ExtKeyUsage = append(c.ExtKeyUsage, x509.ExtKeyUsageClientAuth) }), NewProber(ca), domain.CASourceInternal, domain.ErrUpstreamIdentity},
		"expired": {leaf(func(c *x509.Certificate) {
			c.NotBefore, c.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
		}), NewProber(ca), domain.CASourceInternal, domain.ErrUpstreamIdentity},
	} {
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the probe sent a request") }))
		s.Config.ErrorLog = nil
		if c.shows == nil {
			s.Config.Handler = http.NotFoundHandler()
			s.Start()
		} else {
			s.TLS = &tls.Config{Certificates: []tls.Certificate{*c.shows}, MinVersion: tls.VersionTLS12}
			s.StartTLS()
		}
		host, port, _ := net.SplitHostPort(s.Listener.Addr().String())
		n, _ := strconv.Atoi(port)
		at := domain.Address{Protocol: domain.ProtocolHTTPS, Host: host, Port: n}
		if err := c.prober.ProbeUpstream(t.Context(), at, app, c.source); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", name, err, c.want)
		}
		s.Close()
		if err := c.prober.ProbeUpstream(t.Context(), at, app, domain.CASourceSystem); !errors.Is(err, domain.ErrUnavailable) {
			t.Errorf("nobody there: got %v", err)
		}
	}
}
