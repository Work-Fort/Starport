// SPDX-License-Identifier: Apache-2.0

// Package catest gives tests a step-ca of their own, with new keys. Only tests import it.
package catest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Provisioner is the name of the X5C provisioner.
const Provisioner = "starport"

// Authority can sign certificates.
type Authority struct {
	t    testing.TB
	Cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// NewAuthority returns a root, or one that parent has signed.
func NewAuthority(t testing.TB, parent *Authority) *Authority {
	t.Helper()
	a := &Authority{t: t, key: newKey(t)}
	signer := parent
	c := &x509.Certificate{IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, Subject: pkix.Name{CommonName: "Test " + rand.Text()}}
	if signer == nil {
		signer = &Authority{t: t, Cert: c, key: a.key}
	}
	a.Cert = signer.Sign(c, a.key.Public())
	return a
}

func newKey(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// Sign completes c and signs it.
func (a *Authority) Sign(c *x509.Certificate, key crypto.PublicKey) *x509.Certificate {
	a.t.Helper()
	var err error
	if c.SerialNumber, err = rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127)); err != nil {
		a.t.Fatal(err)
	}
	if c.NotBefore.IsZero() {
		c.NotBefore = time.Now().Add(-time.Minute)
	}
	if c.NotAfter.IsZero() {
		c.NotAfter = time.Now().Add(time.Hour)
	}
	der, err := x509.CreateCertificate(rand.Reader, c, a.Cert, key, a.key)
	if err != nil {
		a.t.Fatal(err)
	}
	out, err := x509.ParseCertificate(der)
	if err != nil {
		a.t.Fatal(err)
	}
	return out
}

// Issue returns a certificate with a new key, and then those of between.
func (a *Authority) Issue(c *x509.Certificate, between ...*Authority) tls.Certificate {
	a.t.Helper()
	key := newKey(a.t)
	out := tls.Certificate{Certificate: [][]byte{a.Sign(c, key.Public()).Raw}, PrivateKey: key}
	for _, b := range between {
		out.Certificate = append(out.Certificate, b.Cert.Raw)
	}
	return out
}

// Leaf returns what a good certificate for name says.
func Leaf(name string) *x509.Certificate {
	return &x509.Certificate{Subject: pkix.Name{CommonName: name}, DNSNames: []string{name}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
}

// PEM encodes certificates.
func PEM(list ...*x509.Certificate) string {
	out := ""
	for _, c := range list {
		out += string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
	}
	return out
}

// CA is a step-ca with an X5C provisioner.
type CA struct {
	URL                 string
	RootFile, Cert, Key string // files for Starport
	Root, Between       *Authority
	x5c                 *Authority
	t                   testing.TB
	mu                  sync.Mutex
	signed              int
	shape               func(*x509.Certificate)
	before              func()
	status              int
	lose                bool
	chain               func(leaf *x509.Certificate) []string
	used                map[string]bool
}

// New starts a CA, and writes the files that Starport needs for it.
func New(t testing.TB) *CA {
	t.Helper()
	root, x5c, dir := NewAuthority(t, nil), NewAuthority(t, nil), t.TempDir()
	ca := &CA{t: t, Root: root, Between: NewAuthority(t, root), x5c: x5c, used: map[string]bool{},
		RootFile: filepath.Join(dir, "root.pem"), Cert: filepath.Join(dir, "x5c.pem"), Key: filepath.Join(dir, "x5c.key")}
	ca.Write(ca.RootFile, PEM(root.Cert))
	ca.NewCredential()
	server := httptest.NewUnstartedServer(ca)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{
		root.Issue(&x509.Certificate{IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})}}
	server.StartTLS()
	t.Cleanup(server.Close)
	ca.URL = server.URL
	return ca
}

// Write replaces one of the files.
func (ca *CA) Write(file, content string) {
	ca.t.Helper()
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		ca.t.Fatal(err)
	}
}

// NewCredential writes a new X5C certificate and key.
func (ca *CA) NewCredential() {
	ca.t.Helper()
	c := ca.x5c.Issue(&x509.Certificate{Subject: pkix.Name{CommonName: "starport"}, KeyUsage: x509.KeyUsageDigitalSignature})
	der, err := x509.MarshalPKCS8PrivateKey(c.PrivateKey)
	if err != nil {
		ca.t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		ca.t.Fatal(err)
	}
	ca.Write(ca.Cert, PEM(leaf))
	ca.Write(ca.Key, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
}

// Behave is how a CA can differ from a good one.
type Behave struct {
	Shape  func(*x509.Certificate)               // changes what it signs
	Before func()                                // runs before it signs, without a lock
	Status int                                   // it answers that and signs nothing
	Lose   bool                                  // it signs, and nobody hears of it
	Chain  func(leaf *x509.Certificate) []string // what it answers with
}

// Behave changes the CA.
func (ca *CA) Behave(b Behave) {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	ca.shape, ca.before, ca.status, ca.lose, ca.chain = b.Shape, b.Before, b.Status, b.Lose, b.Chain
}

// Signed returns how many certificates were signed.
func (ca *CA) Signed() int {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	return ca.signed
}

// ServeHTTP implements http.Handler.
func (ca *CA) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ca.mu.Lock()
	b := Behave{ca.shape, ca.before, ca.status, ca.lose, ca.chain}
	ca.mu.Unlock()
	if b.Before != nil {
		b.Before()
	}
	if b.Status != 0 {
		w.WriteHeader(b.Status)
		return
	}
	var in struct{ CSR, OTT string }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.Method+" "+r.URL.Path != "POST /1.0/sign" {
		ca.t.Errorf("the CA was asked %s %s: %v", r.Method, r.URL.Path, err)
	}
	block, _ := pem.Decode([]byte(in.CSR))
	if block == nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil || csr.CheckSignature() != nil || !ca.allows(in.OTT, csr) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	c := Leaf(csr.DNSNames[0])
	if b.Shape != nil {
		b.Shape(c)
	}
	leaf := ca.Between.Sign(c, csr.PublicKey)
	ca.mu.Lock()
	ca.signed++
	ca.mu.Unlock()
	if b.Lose {
		panic(http.ErrAbortHandler)
	}
	chain := []string{PEM(leaf), PEM(ca.Between.Cert)}
	if b.Chain != nil {
		chain = b.Chain(leaf)
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"crt": chain[0], "ca": PEM(ca.Between.Cert), "certChain": chain})
}

// allows checks a token as the X5C provisioner does.
func (ca *CA) allows(ott string, csr *x509.CertificateRequest) bool {
	refuse := func(why string, err error) bool {
		ca.t.Errorf("the token: %s: %v", why, err)
		return false
	}
	token, err := jwt.ParseSigned(ott, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return refuse("can't be read", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca.x5c.Cert)
	chains, err := token.Headers[0].Certificates(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	if err != nil {
		return refuse("isn't signed by a known certificate", err)
	}
	var claims jwt.Claims
	var more struct {
		SANs []string          `json:"sans"`
		CNF  map[string]string `json:"cnf"`
	}
	if err := token.Claims(chains[0][0].PublicKey, &claims, &more); err != nil {
		return refuse("has a wrong signature", err)
	}
	if err := claims.Validate(jwt.Expected{Issuer: Provisioner, AnyAudience: jwt.Audience{ca.URL + "/1.0/sign#x5c/" + Provisioner}, Time: time.Now()}); err != nil {
		return refuse("isn't for this", err)
	}
	sum := crypto.SHA256.New()
	sum.Write(csr.Raw)
	if len(csr.DNSNames) != 1 || len(more.SANs) != 1 || more.SANs[0] != csr.DNSNames[0] || claims.Subject != csr.DNSNames[0] ||
		more.CNF["x5rt#S256"] != base64.RawURLEncoding.EncodeToString(sum.Sum(nil)) {
		return refuse("isn't for this request", nil)
	}
	ca.mu.Lock()
	defer ca.mu.Unlock()
	if claims.ID == "" || ca.used[claims.ID] {
		return refuse("was used before", nil)
	}
	ca.used[claims.ID] = true
	return true
}
