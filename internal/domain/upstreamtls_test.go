// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net/url"
	"testing"
)

func TestCheckCSR(t *testing.T) {
	const name = "a.apps.example"
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	use := func(ids ...asn1.ObjectIdentifier) pkix.Extension {
		value, err := asn1.Marshal(ids)
		if err != nil {
			t.Fatal(err)
		}
		return pkix.Extension{Id: oidEKU, Value: value}
	}
	encode := func(kind string, der []byte) (string, string) {
		sum := sha256.Sum256(der)
		return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})), hex.EncodeToString(sum[:])
	}
	for what, c := range map[string]struct {
		in x509.CertificateRequest
		ok bool
	}{
		"plain":            {x509.CertificateRequest{DNSNames: []string{name}}, true},
		"with its name":    {x509.CertificateRequest{Subject: pkix.Name{CommonName: name}, DNSNames: []string{name}}, true},
		"for servers":      {x509.CertificateRequest{DNSNames: []string{name}, ExtraExtensions: []pkix.Extension{use(oidServer)}}, true},
		"for clients":      {x509.CertificateRequest{DNSNames: []string{name}, ExtraExtensions: []pkix.Extension{use(asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 3, 2})}}, false},
		"for both":         {x509.CertificateRequest{DNSNames: []string{name}, ExtraExtensions: []pkix.Extension{use(oidServer, asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 3, 2})}}, false},
		"an authority":     {x509.CertificateRequest{DNSNames: []string{name}, ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 19}, Value: []byte{0x30, 3, 1, 1, 0xff}}}}, false},
		"no name":          {x509.CertificateRequest{Subject: pkix.Name{CommonName: name}}, false},
		"two names":        {x509.CertificateRequest{DNSNames: []string{name, "b.apps.example"}}, false},
		"a URI too":        {x509.CertificateRequest{DNSNames: []string{name}, URIs: []*url.URL{{Scheme: "spiffe", Host: "x"}}}, false},
		"an email too":     {x509.CertificateRequest{DNSNames: []string{name}, EmailAddresses: []string{"a@apps.example"}}, false},
		"a wildcard":       {x509.CertificateRequest{DNSNames: []string{"*.apps.example"}}, false},
		"upper case":       {x509.CertificateRequest{DNSNames: []string{"A.apps.example"}}, false},
		"one label":        {x509.CertificateRequest{DNSNames: []string{"localhost"}}, false},
		"another subject":  {x509.CertificateRequest{Subject: pkix.Name{CommonName: "x"}, DNSNames: []string{name}}, false},
		"more in the name": {x509.CertificateRequest{Subject: pkix.Name{CommonName: name, Organization: []string{"x"}}, DNSNames: []string{name}}, false},
	} {
		der, err := x509.CreateCertificateRequest(rand.Reader, &c.in, key)
		if err != nil {
			t.Fatal(err)
		}
		text, sum := encode("CERTIFICATE REQUEST", der)
		if got, err := CheckCSR(text, sum); (err == nil) != c.ok || c.ok && got != name || !c.ok && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %q, %v", what, got, err)
		}
		if !c.ok {
			continue
		}
		broken := append([]byte{}, der...)
		broken[len(broken)-1] ^= 1
		unsigned, its := encode("CERTIFICATE REQUEST", broken)
		other, _ := encode("CERTIFICATE", der)
		for why, bad := range map[string][2]string{"a wrong signature": {unsigned, its}, "another kind": {other, sum}, "two": {text + text, sum},
			"something before": {"x\n" + text, sum}, "another fingerprint": {text, its}, "nothing": {"", ""}} {
			if _, err := CheckCSR(bad[0], bad[1]); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s with %s: got %v", what, why, err)
			}
		}
	}
}

func TestCheckAllWantsTheSameOfEveryPylon(t *testing.T) {
	s := slot()
	s.UpstreamTLS = UpstreamTLS{ServerName: "a.apps.example", CASource: CASourceInternal, IssuerProfile: "p"}
	in := IngressIntent{Slot: "main", AppNativeAuth: true}
	e := Endpoint{ID: "ep_1", ProjectID: "prj_1", Source: "starport", SourceRef: "ins_1"}
	to := Address{Protocol: ProtocolHTTPS, Host: "10.0.0.9", Port: 443}
	good := Route{ID: "rt_1", ProjectID: "prj_1", EndpointID: "ep_1", Host: s.Host, PathPrefix: "/", Listener: s.Listener, Access: s.Access, State: RouteActive,
		UpstreamHTTPS: true, UpstreamServerName: "a.apps.example", UpstreamCASource: CASourceInternal}
	if v, ok := s.CheckAll(in, []Route{good, good}, e, to); !ok || v.UpstreamServerName != "a.apps.example" || !v.UpstreamInternalCA {
		t.Errorf("got %+v, %t", v, ok)
	}
	if _, ok := s.CheckAll(in, nil, e, to); ok {
		t.Error("no route fits")
	}
	if _, ok := s.CheckAll(in, []Route{good}, e, Address{Protocol: ProtocolHTTP, Host: "127.0.0.1", Port: 80}); ok {
		t.Error("an app without TLS fits")
	}
	old := good // of a Pylon that doesn't know the fields
	old.UpstreamServerName, old.UpstreamCASource = "", ""
	for _, routes := range [][]Route{{good, old}, {old, good}, {old}} {
		if v, ok := s.CheckAll(in, routes, e, to); ok || v.UpstreamServerName != "" || v.UpstreamInternalCA {
			t.Errorf("got %+v, %t", v, ok)
		}
	}
}
