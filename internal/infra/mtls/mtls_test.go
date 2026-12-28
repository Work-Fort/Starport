// SPDX-License-Identifier: Apache-2.0

package mtls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

func TestIdentify(t *testing.T) {
	now := time.Now()
	client := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	leaf := func(names ...string) *x509.Certificate {
		return &x509.Certificate{DNSNames: names, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), ExtKeyUsage: client}
	}
	with := func(c *x509.Certificate, change func(*x509.Certificate)) *x509.Certificate { change(c); return c }
	for name, c := range map[string]struct {
		leaf *x509.Certificate
		want domain.Principal
	}{
		"name":            {leaf("builder.agents.example"), "mtls:builder"},
		"upper case":      {leaf("Builder.AGENTS.example"), "mtls:builder"},
		"the same twice":  {leaf("builder.agents.example", "BUILDER.agents.example"), "mtls:builder"},
		"others besides":  {leaf("localhost", "builder.agents.example", "builder.other.example"), "mtls:builder"},
		"ambiguous":       {leaf("builder.agents.example", "admin.agents.example"), ""},
		"other suffix":    {leaf("builder.people.example"), ""},
		"suffix as part":  {leaf("builder.badagents.example"), ""},
		"suffix inside":   {leaf("builder.agents.example.evil.example"), ""},
		"only the suffix": {leaf("agents.example"), ""},
		"empty label":     {leaf(".agents.example"), ""},
		"two labels":      {leaf("a.b.agents.example"), ""},
		"wildcard":        {leaf("*.agents.example"), ""},
		"part wildcard":   {leaf("b*.agents.example"), ""},
		"not a label":     {leaf("a:b.agents.example"), ""},
		"no names":        {leaf(), ""},
		"common name":     {with(leaf(), func(c *x509.Certificate) { c.Subject.CommonName = "builder.agents.example" }), ""},
		"expired":         {with(leaf("builder.agents.example"), func(c *x509.Certificate) { c.NotAfter = now.Add(-time.Second) }), ""},
		"not yet valid":   {with(leaf("builder.agents.example"), func(c *x509.Certificate) { c.NotBefore = now.Add(time.Minute) }), ""},
		"for servers":     {with(leaf("builder.agents.example"), func(c *x509.Certificate) { c.ExtKeyUsage = client[:1] }), ""},
		"for nothing":     {with(leaf("builder.agents.example"), func(c *x509.Certificate) { c.ExtKeyUsage = nil }), ""},
	} {
		for _, suffix := range []string{"agents.example", ".Agents.example"} {
			r := httptest.NewRequest("GET", "/", nil)
			r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{c.leaf}}}
			who, err := Identify(suffix)(r)
			if who != c.want || (c.want == "") != errors.Is(err, domain.ErrUnauthenticated) {
				t.Errorf("%s: got %q, %v, want %q", name, who, err, c.want)
			}
		}
	}

	good := leaf("builder.agents.example")
	for name, state := range map[string]*tls.ConnectionState{
		"no TLS": nil, "no certificate": {}, "empty chain": {VerifiedChains: [][]*x509.Certificate{{}}},
		"not verified": {PeerCertificates: []*x509.Certificate{good}},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("X-Forwarded-Client-Cert", `DNS=builder.agents.example`)
		r.TLS = state
		if who, err := Identify("agents.example")(r); who != "" || !errors.Is(err, domain.ErrUnauthenticated) {
			t.Errorf("%s: got %q, %v", name, who, err)
		}
	}
}

func TestServerConfigNeedsGoodFiles(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "bad.pem")
	if err := os.WriteFile(bad, []byte("not PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, files := range []Files{{}, {Cert: bad, Key: bad, ClientCA: bad}, {Cert: bad, Key: bad, ClientCA: bad + "x"}} {
		if c, err := ServerConfig(files); err == nil || c != nil {
			t.Errorf("took %+v", files)
		}
	}
}
