// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/dbtest"
)

// testCA issues certificates for a test.
type testCA struct {
	*testing.T
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newCA(t *testing.T) *testCA {
	t.Helper()
	ca := &testCA{T: t}
	ca.cert, ca.key = ca.sign(&x509.Certificate{IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, Subject: pkix.Name{CommonName: "Test CA"}})
	return ca
}

// sign completes a certificate, and signs it itself as long as there is no authority.
func (ca *testCA) sign(c *x509.Certificate) (*x509.Certificate, *ecdsa.PrivateKey) {
	ca.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(ca.T, err)
	c.SerialNumber, err = rand.Int(rand.Reader, big.NewInt(1<<62))
	must(ca.T, err)
	if c.NotAfter.IsZero() {
		c.NotAfter = time.Now().Add(time.Hour)
	}
	c.NotBefore = time.Now().Add(-2 * time.Hour)
	parent, signer := ca.cert, ca.key
	if parent == nil {
		parent, signer = c, key
	}
	der, err := x509.CreateCertificate(rand.Reader, c, parent, key.Public(), signer)
	must(ca.T, err)
	out, err := x509.ParseCertificate(der)
	must(ca.T, err)
	return out, key
}

// client returns a client certificate with these DNS SANs.
func (ca *testCA) client(names ...string) *tls.Certificate {
	ca.Helper()
	return ca.issue(&x509.Certificate{DNSNames: names, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
}

func (ca *testCA) issue(c *x509.Certificate) *tls.Certificate {
	ca.Helper()
	cert, key := ca.sign(c)
	return &tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: key}
}

// listenerFiles are the files of the daemon's client-certificate listener.
type listenerFiles struct{ cert, key, clientCA string }

func (ca *testCA) files() listenerFiles {
	dir := ca.TempDir()
	f := listenerFiles{filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), filepath.Join(dir, "ca.pem")}
	ca.writeServer(f)
	ca.writeCA(f)
	return f
}

var fileClock = time.Now().Add(-time.Hour)

// replace writes a file at once, and with a time that no file had before.
func (ca *testCA) replace(name string, content []byte, at time.Duration) {
	ca.Helper()
	must(ca.T, os.WriteFile(name+".new", content, 0o600))
	must(ca.T, os.Chtimes(name+".new", time.Time{}, fileClock.Add(at)))
	must(ca.T, os.Rename(name+".new", name))
}

func (ca *testCA) writeServer(f listenerFiles) *x509.Certificate {
	ca.Helper()
	cert, key := ca.sign(&x509.Certificate{IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	must(ca.T, err)
	at := time.Since(fileClock)
	ca.replace(f.key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw}), at)
	ca.replace(f.cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), at)
	return cert
}

func (ca *testCA) writeCA(f listenerFiles) {
	ca.Helper()
	ca.replace(f.clientCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}), time.Since(fileClock))
}

func (f listenerFiles) args(addr string) []string {
	return []string{"--mtls-addr", addr, "--mtls-cert", f.cert, "--mtls-key", f.key, "--mtls-client-ca", f.clientCA, "--mtls-san-suffix", ".agents.example"}
}

// dualDaemon is a real daemon with both listeners.
type dualDaemon struct {
	*testing.T
	cmd         *exec.Cmd
	ended       chan error
	plain, mtls string // URLs
	server      *testCA
}

func startDual(t *testing.T, server *testCA, f listenerFiles, db string, more ...string) *dualDaemon {
	t.Helper()
	host, port := freeAddr(t)
	d := &dualDaemon{T: t, ended: make(chan error, 1), plain: "http://" + net.JoinHostPort(host, port), server: server}
	secure := net.JoinHostPort(freeAddr(t))
	d.mtls = "https://" + secure
	d.cmd = command(t, append(append([]string{"daemon", "--bind", host, "--port", port, "--db", db}, f.args(secure)...), more...)...)
	must(t, d.cmd.Start())
	go func() { d.ended <- d.cmd.Wait() }()
	for deadline := time.Now().Add(20 * time.Second); status(d.plain+"/v1/health") != 200; time.Sleep(20 * time.Millisecond) {
		select {
		case err := <-d.ended:
			t.Fatalf("the daemon did not start: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the daemon doesn't answer")
		}
	}
	return d
}

func (d *dualDaemon) stop() {
	d.Helper()
	must(d.T, d.cmd.Process.Signal(syscall.SIGTERM))
	select {
	case err := <-d.ended:
		must(d.T, err)
	case <-time.After(15 * time.Second):
		d.Fatal("the daemon doesn't stop")
	}
}

// send makes a request on a connection of its own.
func (d *dualDaemon) send(cert *tls.Certificate, version uint16, method, url string, header http.Header, body any) (*http.Response, obj, error) {
	d.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(d.server.cert)
	config := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS10, MaxVersion: version}
	if cert != nil { // sent whatever authorities the server names
		config.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert, nil }
	}
	client := http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: config, DisableKeepAlives: true, ForceAttemptHTTP2: true}}
	raw, err := json.Marshal(body)
	must(d.T, err)
	r, err := http.NewRequestWithContext(d.Context(), method, url, bytes.NewReader(raw))
	must(d.T, err)
	if header != nil {
		r.Header = header
	}
	res, err := client.Do(r)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close() //nolint:errcheck // only read
	text, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, nil, err
	}
	var out obj
	must(d.T, json.Unmarshal(text, &out))
	return res, out, nil
}

func (d *dualDaemon) expect(want int, cert *tls.Certificate, method, url string, header http.Header, body any) obj {
	d.Helper()
	res, out, err := d.send(cert, 0, method, url, header, body)
	must(d.T, err)
	if res.StatusCode != want {
		d.Fatalf("%s %s: got %d %v, want %d", method, url, res.StatusCode, out, want)
	}
	return out
}

func (d *dualDaemon) cutOff(why string, cert *tls.Certificate) {
	d.Helper()
	if res, _, err := d.send(cert, 0, "GET", d.mtls+"/v1/health", nil, nil); err == nil {
		d.Errorf("%s: got %d, want no connection", why, res.StatusCode)
	}
}

// allow applies grants for certificates and a token's subject, with the real command.
func allow(t *testing.T, db string) {
	t.Helper()
	unreachable := "http://127.0.0.1:1"
	document, err := json.Marshal(domain.Operator{
		Settings: &domain.Settings{FactoryURL: unreachable, RegistryHost: "registry.example", NexusURL: unreachable, NexusCredential: "nexus"},
		Grants: []domain.Grant{
			{Principal: "mtls:builder", ProjectID: "prj_a", Permission: domain.PermissionWrite},
			{Principal: "mtls:keyless", ProjectID: "prj_a", Permission: domain.PermissionWrite},
			{Principal: "user:ann", ProjectID: "prj_a", Permission: domain.PermissionRead},
		},
		SecretGrants: []domain.SecretGrant{{Principal: "mtls:builder", Ref: "sec_tls"}},
		Enrollments: []domain.Enrollment{{ID: "enr_a", ProjectID: "prj_a", Slug: "wiki", PinPrefix: "wiki.", PinCredential: "pin-a",
			PullCredential: "pull", NetworkCIDR: "10.90.1.0/24", Secrets: []string{"sec_tls"}}},
	})
	must(t, err)
	cmd := command(t, "operator", "apply", "--db", db)
	cmd.Stdin = bytes.NewReader(document)
	must(t, cmd.Run())
}

// issuer is an OIDC issuer. It returns its URL and a token for user:<sub>.
func issuer(t *testing.T, sub string) (url, token string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	point, err := key.PublicKey.Bytes() // 4, x and y
	must(t, err)
	text := base64.RawURLEncoding.EncodeToString
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(obj{"keys": []obj{{"kty": "EC", "crv": "P-256", "alg": "ES256", "x": text(point[1:33]), "y": text(point[33:])}}})
	}))
	t.Cleanup(server.Close)
	claims, err := json.Marshal(obj{"iss": server.URL, "sub": sub, "aud": "starport", "exp": time.Now().Add(time.Hour).Unix()})
	must(t, err)
	signed := text([]byte(`{"alg":"ES256"}`)) + "." + text(claims)
	sum := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	must(t, err)
	return server.URL, signed + "." + text(append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...))
}

func TestCertificateListener(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		ca := newCA(t)
		allow(t, db)
		url, token := issuer(t, "ann")
		d := startDual(t, ca, ca.files(), db, "--oidc-issuer", url, "--oidc-jwks-url", url, "--oidc-audience", "starport")
		const all = "/api/v1/projects/prj_a/installations"
		builder := ca.client("Builder.agents.example")

		// The whole API, with grants and secret grants.
		body := createBody("create", release(web("a", "v1")))
		d.expect(403, ca.client("keyless.agents.example"), "POST", d.mtls+all, nil, body)
		op := d.expect(202, builder, "POST", d.mtls+all, nil, body)
		if who, _ := op["created_by"].(obj); who["kind"] != "mtls" || who["id"] != "builder" {
			t.Errorf("created by %v", op["created_by"])
		}
		one := all + "/" + op["installation_id"].(string)
		d.expect(200, builder, "GET", d.mtls+one, nil, nil)
		d.expect(404, ca.client("stranger.agents.example"), "GET", d.mtls+one, nil, nil)
		d.expect(200, builder, "GET", d.mtls+"/v1/health", nil, nil)
		d.expect(267, builder, "GET", d.mtls+"/ui/health", nil, nil)
		for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
			if res, _, err := d.send(builder, version, "GET", d.mtls+one, nil, nil); err != nil || res.StatusCode != 200 || res.TLS.Version != version {
				t.Errorf("TLS %x: got %v, %v", version, res, err)
			}
		}
		if _, _, err := d.send(builder, tls.VersionTLS11, "GET", d.mtls+one, nil, nil); err == nil {
			t.Error("it took TLS 1.1")
		}

		// Verified certificates that name nobody, whatever the headers say.
		spoofed := func() http.Header {
			return http.Header{"Authorization": {"Bearer " + token}, "X-Forwarded-Client-Cert": {"DNS=builder.agents.example"},
				"X-Client-Cert": {"builder"}, "X-Forwarded-User": {"mtls:builder"}}
		}
		for name, cert := range map[string]*tls.Certificate{
			"other suffix": ca.client("builder.people.example"), "two labels": ca.client("a.builder.agents.example"),
			"wildcard": ca.client("*.agents.example"), "ambiguous": ca.client("builder.agents.example", "keyless.agents.example"),
			"no usage": ca.issue(&x509.Certificate{DNSNames: []string{"builder.agents.example"}}),
		} {
			res, out, err := d.send(cert, 0, "GET", d.mtls+one, spoofed(), nil)
			must(t, err)
			if res.StatusCode != 401 || errorCode(obj{"error": out}) != "UNAUTHENTICATED" || res.Header.Get("WWW-Authenticate") != "" {
				t.Errorf("%s: got %d %v %v", name, res.StatusCode, out, res.Header)
			}
		}

		// Without a valid client certificate there is no connection.
		usage := []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		names := []string{"builder.agents.example"}
		d.cutOff("no certificate", nil)
		d.cutOff("other authority", newCA(t).client(names...))
		d.cutOff("expired", ca.issue(&x509.Certificate{DNSNames: names, ExtKeyUsage: usage, NotAfter: time.Now().Add(-time.Minute)}))
		d.cutOff("for servers", ca.issue(&x509.Certificate{DNSNames: names, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}))

		// The other listener takes tokens alone. The daemon may still be fetching the keys.
		bearer := http.Header{"Authorization": {"Bearer " + token}}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			res, out, err := d.send(nil, 0, "GET", d.plain+one, bearer.Clone(), nil)
			must(t, err)
			if res.StatusCode == 200 {
				break
			}
			if res.StatusCode != 503 || time.Now().After(deadline) {
				t.Fatalf("with a token: got %d %v", res.StatusCode, out)
			}
		}
		headers := spoofed()
		headers.Del("Authorization")
		res, _, err := d.send(builder, 0, "GET", d.plain+one, headers, nil)
		must(t, err)
		if res.StatusCode != 401 || res.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("without a token: got %d %v", res.StatusCode, res.Header)
		}
		d.stop()
	})
}

func TestCertificateListenerWithoutOIDC(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		ca := newCA(t)
		allow(t, db)
		d := startDual(t, ca, ca.files(), db)
		const all = "/api/v1/projects/prj_a/installations"
		builder := ca.client("builder.agents.example")
		d.expect(200, builder, "GET", d.mtls+all, nil, nil)
		d.expect(503, builder, "GET", d.plain+all, nil, nil)
		d.stop()
	})
}

// TestCertificateReload replaces the files under a running daemon.
func TestCertificateReload(t *testing.T) {
	t.Parallel()
	ca, next := newCA(t), newCA(t)
	files := ca.files()
	d := startDual(t, ca, files, filepath.Join(t.TempDir(), "s.db"))
	health := d.mtls + "/v1/health"
	old, young := ca.client("builder.agents.example"), next.client("builder.agents.example")
	serves := func(want *x509.Certificate, client *tls.Certificate) {
		t.Helper()
		res, _, err := d.send(client, 0, "GET", health, nil, nil)
		must(t, err)
		if !res.TLS.PeerCertificates[0].Equal(want) {
			t.Error("it serves another certificate")
		}
	}
	d.expect(200, old, "GET", health, nil, nil)
	d.cutOff("before the change", young)

	renewed := ca.writeServer(files)
	serves(renewed, old)
	next.writeCA(files)
	serves(renewed, young)
	d.cutOff("an authority that was removed", old)

	// What can't be used changes nothing, until it can be.
	at := time.Since(fileClock)
	ca.replace(files.cert, []byte("half a file"), at)
	serves(renewed, young)
	ca.replace(files.clientCA, nil, at)
	must(t, os.Remove(files.key))
	serves(renewed, young)
	d.cutOff("an authority that was removed", old)
	ca.writeCA(files)
	serves(ca.writeServer(files), old)
	d.cutOff("an authority that was removed", young)
	d.stop()
}

func TestCertificateListenerRefusesToStart(t *testing.T) {
	t.Parallel()
	ca := newCA(t)
	good, broken, missing := ca.files(), ca.files(), ca.files()
	must(t, os.WriteFile(broken.clientCA, []byte("not PEM"), 0o600))
	must(t, os.Remove(missing.key))
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = taken.Close() }) // after the parallel tests
	free := net.JoinHostPort(freeAddr(t))
	for name, args := range map[string][]string{
		"one setting": good.args(free)[:2], "four settings": good.args(free)[2:], "wildcard": append(good.args(free), "--mtls-san-suffix=*.agents.example"),
		"broken CA": broken.args(free), "no key": missing.args(free), "taken address": good.args(taken.Addr().String()),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			host, port := freeAddr(t)
			err := command(t, append([]string{"daemon", "--bind", host, "--port", port, "--db", filepath.Join(t.TempDir(), "s.db")}, args...)...).Run()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Errorf("got %v, want exit status 1", err)
			}
		})
	}
}

// TestDualShutdown holds a request on each listener. Both finish, after the end of
// the context and after the other listener fails.
func TestDualShutdown(t *testing.T) {
	t.Parallel()
	for _, failure := range []bool{false, true} {
		ca := newCA(t)
		files := ca.files()
		pair, err := tls.LoadX509KeyPair(files.cert, files.key)
		must(t, err)
		arrived, release := make(chan struct{}, 2), make(chan struct{})
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			arrived <- struct{}{}
			<-release
			_, _ = io.WriteString(w, "done")
		})
		servers := []*http.Server{{Addr: "127.0.0.1:0", ReadHeaderTimeout: time.Second, Handler: handler},
			{Addr: "127.0.0.1:0", ReadHeaderTimeout: time.Second, Handler: handler, TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}}}
		listeners, err := listen(servers)
		must(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ended := make(chan error, 1)
		go func() { ended <- serve(ctx, servers, listeners, 10*time.Second) }()

		roots := x509.NewCertPool()
		roots.AddCert(ca.cert)
		client := http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
		bodies := make(chan string, 2)
		for i, scheme := range []string{"http://", "https://"} {
			go func() {
				res, err := client.Get(scheme + listeners[i].Addr().String())
				if err != nil {
					bodies <- err.Error()
					return
				}
				defer res.Body.Close() //nolint:errcheck // only read
				text, _ := io.ReadAll(res.Body)
				bodies <- string(text)
			}()
		}
		<-arrived
		<-arrived
		if failure {
			must(t, listeners[1].Close())
		} else {
			cancel()
		}
		for _, l := range listeners { // neither takes more, while the requests go on
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				c, err := net.Dial("tcp", l.Addr().String())
				if err != nil {
					break
				}
				_ = c.Close()
				if time.Now().After(deadline) {
					t.Fatal("a listener is still open")
				}
			}
		}
		select {
		case err := <-ended:
			t.Fatalf("it ended during the requests: %v", err)
		default:
		}
		close(release)
		for range 2 {
			if got := <-bodies; !strings.HasSuffix(got, "done") {
				t.Errorf("a client got %q", got)
			}
		}
		if err := <-ended; (err != nil) != failure {
			t.Errorf("failure %t: got %v", failure, err)
		}
	}
}
