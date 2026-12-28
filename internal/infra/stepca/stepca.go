// SPDX-License-Identifier: Apache-2.0

// Package stepca has the certificates of apps signed by a step-ca with an X5C
// provisioner, and looks at those that apps show. Starport signs one-time tokens with a
// certificate of its own that the provisioner trusts; it never has a key of the CA or of
// an app.
package stepca

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	callTimeout   = 15 * time.Second
	tokenLifetime = 5 * time.Minute
	maxAnswer     = 1 << 20
)

// Config says which CA, and how Starport signs in there. The files are PEM and are read
// for each use, so that new ones need no restart.
type Config struct {
	URL         string
	Provisioner string
	// Root has the only authorities that are trusted, for the CA's own server and for
	// what it issues.
	Root string
	// Cert, the leaf first, and Key are what the provisioner knows Starport by.
	Cert, Key string
}

// CA implements domain.UpstreamSigner.
type CA struct{ config Config }

var _ domain.UpstreamSigner = (*CA)(nil)

// New returns a CA. It fails if its files can't be used now.
func New(c Config) (*CA, error) {
	ca := &CA{c}
	if _, _, err := ca.roots(); err != nil {
		return nil, err
	}
	if _, err := ca.credential(); err != nil {
		return nil, err
	}
	return ca, nil
}

func (ca *CA) roots() (*x509.CertPool, []*x509.Certificate, error) {
	text, err := os.ReadFile(ca.config.Root)
	if err != nil {
		return nil, nil, err
	}
	list, err := parse(string(text))
	if err != nil {
		return nil, nil, fmt.Errorf("the root certificates: %w", err)
	}
	pool := x509.NewCertPool()
	for _, c := range list {
		if !c.IsCA {
			return nil, nil, errors.New("the root certificates: one isn't of an authority")
		}
		pool.AddCert(c)
	}
	return pool, list, nil
}

func (ca *CA) credential() (*tls.Certificate, error) {
	info, err := os.Stat(ca.config.Key)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("others than its owner may use the X5C key: give it the mode 0400 or 0600")
	}
	c, err := tls.LoadX509KeyPair(ca.config.Cert, ca.config.Key)
	if err != nil {
		return nil, fmt.Errorf("load the X5C certificate: %w", err)
	}
	return &c, nil
}

// token returns a one-time token to have exactly this request signed.
func (ca *CA) token(csr []byte, name string) (string, error) {
	c, err := ca.credential()
	if err != nil {
		return "", err
	}
	if now := time.Now(); now.Before(c.Leaf.NotBefore) || now.After(c.Leaf.NotAfter) {
		return "", errors.New("the X5C certificate isn't valid now")
	}
	key, ok := c.PrivateKey.(crypto.Signer)
	if !ok {
		return "", errors.New("the X5C key can't sign")
	}
	algorithm := jose.EdDSA
	switch public := key.Public().(type) {
	case *ecdsa.PublicKey:
		algorithm = map[int]jose.SignatureAlgorithm{256: jose.ES256, 384: jose.ES384, 521: jose.ES512}[public.Curve.Params().BitSize]
	default:
		if c.Leaf.PublicKeyAlgorithm == x509.RSA {
			algorithm = jose.RS256
		}
	}
	chain := make([]string, len(c.Certificate))
	for i, der := range c.Certificate {
		chain[i] = base64.StdEncoding.EncodeToString(der)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: algorithm, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("x5c", chain))
	if err != nil {
		return "", errors.New("the X5C key can't sign tokens")
	}
	now, sum := time.Now(), sha256.Sum256(csr)
	return jwt.Signed(signer).Claims(jwt.Claims{
		Issuer: ca.config.Provisioner, Subject: name, ID: rand.Text(),
		Audience: jwt.Audience{ca.url() + "#x5c/" + ca.config.Provisioner},
		IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(tokenLifetime)),
	}).Claims(map[string]any{"sans": []string{name},
		"cnf": map[string]string{"x5rt#S256": base64.RawURLEncoding.EncodeToString(sum[:])}}).Serialize()
}

func (ca *CA) url() string { return strings.TrimRight(ca.config.URL, "/") + "/1.0/sign" }

// SignUpstream implements domain.UpstreamSigner.
func (ca *CA) SignUpstream(ctx context.Context, csr, name string) (domain.UpstreamCertificate, error) {
	refused := func(err error) (domain.UpstreamCertificate, error) {
		return domain.UpstreamCertificate{}, fmt.Errorf("the CA for apps: %w: %w", domain.ErrRefused, err)
	}
	unknown := func(err error) (domain.UpstreamCertificate, error) {
		return domain.UpstreamCertificate{}, fmt.Errorf("the CA for apps: %w", err)
	}
	block, _ := pem.Decode([]byte(csr))
	if block == nil {
		return refused(errors.New("no signing request"))
	}
	request, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return refused(errors.New("no signing request"))
	}
	pool, roots, err := ca.roots()
	if err != nil {
		return refused(err)
	}
	token, err := ca.token(block.Bytes, name)
	if err != nil {
		return refused(err)
	}
	body, err := json.Marshal(map[string]string{"csr": csr, "ott": token})
	if err != nil {
		return refused(err)
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, ca.url(), bytes.NewReader(body))
	if err != nil {
		return refused(errors.New("its URL can't be used"))
	}
	r.Header.Set("Content-Type", "application/json")
	r.GetBody = nil // it is never sent twice
	client := http.Client{Timeout: callTimeout,
		// The token is for this CA only.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
			DisableKeepAlives: true, ForceAttemptHTTP2: true}}
	res, err := client.Do(r)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err // without the address
		}
		var untrusted *tls.CertificateVerificationError
		if errors.As(err, &untrusted) {
			return refused(err) // it was never asked
		}
		return unknown(err)
	}
	defer res.Body.Close() //nolint:errcheck // only read from
	if res.StatusCode/100 == 4 && res.StatusCode != http.StatusRequestTimeout {
		return refused(fmt.Errorf("it answered %d", res.StatusCode))
	}
	if res.StatusCode/100 != 2 {
		return unknown(fmt.Errorf("it answered %d", res.StatusCode))
	}
	var answer struct {
		Chain []string `json:"certChain"`
	}
	text, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if err != nil {
		return unknown(errors.New("the answer was cut off"))
	}
	if json.Unmarshal(text, &answer) != nil {
		return unknown(errors.New("the answer can't be read"))
	}
	c, err := accept(strings.Join(answer.Chain, "\n"), request, name, pool, roots, time.Now())
	if err != nil {
		return unknown(fmt.Errorf("what it issued isn't accepted: %w", err))
	}
	return c, nil
}

// accept checks an issued chain without relying on anything that the CA says.
func accept(text string, request *x509.CertificateRequest, name string, pool *x509.CertPool, roots []*x509.Certificate, now time.Time) (domain.UpstreamCertificate, error) {
	none := domain.UpstreamCertificate{}
	chain, err := parse(text)
	if err != nil {
		return none, err
	}
	if last := chain[len(chain)-1]; len(chain) > 1 && last.CheckSignatureFrom(last) == nil {
		chain = chain[:len(chain)-1] // the root is never served
	}
	leaf, between := chain[0], x509.NewCertPool()
	for i, c := range chain[1:] {
		if !c.IsCA || c.CheckSignatureFrom(c) == nil || chain[i].CheckSignatureFrom(c) != nil {
			return none, errors.New("the chain isn't the leaf and then its intermediates")
		}
		between.AddCert(c)
	}
	if err := checkLeaf(leaf, name, now); err != nil {
		return none, err
	}
	if key, ok := request.PublicKey.(interface{ Equal(crypto.PublicKey) bool }); !ok || !key.Equal(leaf.PublicKey) {
		return none, errors.New("it is for another key")
	}
	verified, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: between, DNSName: name, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	if err != nil {
		return none, err
	}
	var trust *x509.Certificate
	for _, root := range roots {
		if root.Equal(verified[0][len(verified[0])-1]) {
			trust = root
		}
	}
	if trust == nil {
		return none, errors.New("it has another root")
	}
	sum := sha256.Sum256(leaf.Raw)
	return domain.UpstreamCertificate{ChainPEM: encode(chain...), CAPEM: encode(trust), Serial: leaf.SerialNumber.Text(16),
		SHA256: hex.EncodeToString(sum[:]), NotBefore: leaf.NotBefore.UTC(), NotAfter: leaf.NotAfter.UTC()}, nil
}

// checkLeaf wants a certificate for name alone, only for servers, and valid now.
func checkLeaf(c *x509.Certificate, name string, now time.Time) error {
	switch {
	case c.IsCA || c.SerialNumber.Sign() <= 0:
		return errors.New("it isn't the certificate of a server")
	case len(c.DNSNames) != 1 || c.DNSNames[0] != name || len(c.IPAddresses)+len(c.URIs)+len(c.EmailAddresses) > 0:
		return errors.New("its names aren't exactly the one that is expected")
	case len(c.ExtKeyUsage) != 1 || c.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth || len(c.UnknownExtKeyUsage) > 0:
		return errors.New("it isn't for server authentication alone")
	case now.Before(c.NotBefore) || now.After(c.NotAfter):
		return errors.New("it isn't valid now")
	}
	return nil
}

func encode(list ...*x509.Certificate) string {
	var b strings.Builder
	for _, c := range list {
		b.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
	}
	return b.String()
}

// parse reads PEM certificates, and refuses anything else among them.
func parse(text string) (out []*x509.Certificate, err error) {
	for rest := bytes.TrimSpace([]byte(text)); len(rest) > 0; rest = bytes.TrimSpace(rest) {
		var block *pem.Block
		if !bytes.HasPrefix(rest, []byte("-----BEGIN CERTIFICATE-----")) {
			return nil, errors.New("there is something else than certificates")
		}
		if block, rest = pem.Decode(rest); block == nil {
			return nil, errors.New("a certificate can't be read")
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.New("a certificate can't be read")
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, errors.New("there is no certificate")
	}
	return out, nil
}
