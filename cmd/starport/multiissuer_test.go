// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/dbtest"
)

// idp is an OIDC issuer, with its keys at its own URL. The key of each has the same ID.
type idp struct {
	*testing.T
	*httptest.Server
	key *ecdsa.PrivateKey
}

func newIDP(t *testing.T) *idp {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	point, err := key.PublicKey.Bytes() // 4, x and y
	must(t, err)
	text := base64.RawURLEncoding.EncodeToString
	i := &idp{T: t, key: key, Server: httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(obj{"keys": []obj{{"kty": "EC", "crv": "P-256", "alg": "ES256", "kid": "k1", "x": text(point[1:33]), "y": text(point[33:])}}})
	}))}
	t.Cleanup(i.Close)
	return i
}

// token is signed with the key of i, whatever issuer it names.
func (i *idp) token(iss, sub, audience string) string {
	i.Helper()
	text := base64.RawURLEncoding.EncodeToString
	claims, err := json.Marshal(obj{"iss": iss, "sub": sub, "aud": audience, "exp": time.Now().Add(time.Hour).Unix()})
	must(i.T, err)
	signed := text([]byte(`{"alg":"ES256","kid":"k1"}`)) + "." + text(claims)
	sum := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, i.key, sum[:])
	must(i.T, err)
	return signed + "." + text(append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...))
}

// TestMultiIssuerIsolation has a real daemon with a main issuer, an extra one and one that
// is never there, on each database.
func TestMultiIssuerIsolation(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		const projects, all = "/api/v1/projects", "/api/v1/projects/prj_a/installations"
		unreachable := "http://127.0.0.1:1"
		write := func(who domain.Principal) domain.Grant {
			return domain.Grant{Principal: who, ProjectID: "prj_a", Permission: domain.PermissionWrite}
		}
		document, err := json.Marshal(domain.Operator{
			Settings: &domain.Settings{FactoryURL: unreachable, RegistryHost: "registry.example", NexusURL: unreachable, NexusCredential: "nexus"},
			Grants: []domain.Grant{write("oidc:tester:worker"), write("oidc:tester:keyless"), write("mtls:builder"), write("user:ann"),
				{Principal: "user:tester:x", ProjectID: "prj_main", Permission: domain.PermissionRead},
				{Principal: "oidc:tester:x", ProjectID: "prj_extra", Permission: domain.PermissionRead}},
			SecretGrants: []domain.SecretGrant{{Principal: "oidc:tester:worker", Ref: "sec_tls"}, {Principal: "oidc:tester:secretive", Ref: "sec_tls"},
				{Principal: "user:keyless", Ref: "sec_tls"}, {Principal: "user:tester:keyless", Ref: "sec_tls"}, {Principal: "mtls:builder", Ref: "sec_tls"}},
			Enrollments: []domain.Enrollment{{ID: "enr_a", ProjectID: "prj_a", Slug: "wiki", PinPrefix: "wiki.", PinCredential: "pin-a",
				PullCredential: "pull", NetworkCIDR: "10.90.1.0/24", Secrets: []string{"sec_tls"}}},
		})
		must(t, err)
		apply := command(t, "operator", "apply", "--db", db)
		apply.Stdin = bytes.NewReader(document)
		must(t, apply.Run())

		main, extra, away := newIDP(t), newIDP(t), newIDP(t)
		away.Close()
		file := filepath.Join(t.TempDir(), "config.yaml")
		must(t, os.WriteFile(file, fmt.Appendf(nil, `
oidc-issuer: %[1]s
oidc-jwks-url: %[1]s
oidc-audience: starport
oidc-extra-issuers:
  - {issuer: "%[2]s", jwks_url: "%[2]s", audiences: [testing], namespace: tester}
  - {issuer: "%[3]s", jwks_url: "%[3]s", audiences: [testing], namespace: away}
`, main.URL, extra.URL, away.URL), 0o600))
		ca := newCA(t)
		d := startDual(t, ca, ca.files(), db, "--config", file)

		call := func(token, method, path string, body any) (int, obj) {
			t.Helper()
			res, out, err := d.send(nil, 0, method, d.plain+path, http.Header{"Authorization": {"Bearer " + token}}, body)
			must(t, err)
			return res.StatusCode, out
		}
		expect := func(why string, want int, token, method, path string, body any) obj {
			t.Helper()
			code, out := call(token, method, path, body)
			if code != want {
				t.Errorf("%s: got %d %v, want %d", why, code, out, want)
			}
			return out
		}
		byMain := func(sub string) string { return main.token(main.URL, sub, "starport") }
		byExtra := func(sub string) string { return extra.token(extra.URL, sub, "testing") }
		for _, token := range []string{byMain("x"), byExtra("x")} { // it may still be fetching the keys
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				code, out := call(token, "GET", projects, nil)
				if code == 200 {
					break
				}
				if code != 503 || time.Now().After(deadline) {
					t.Fatalf("got %d %v", code, out)
				}
			}
		}

		// Who it is, and what only that caller may see.
		for _, c := range []struct{ token, who, project string }{
			{byMain("tester:x"), "user:tester:x", "prj_main"}, {byExtra("x"), "oidc:tester:x", "prj_extra"},
			{byMain("x"), "user:x", ""}, {byMain("oidc:tester:x"), "user:oidc:tester:x", ""}, {byExtra("tester:x"), "oidc:tester:tester:x", ""},
			// Nobody gets what an agent or a user of the same name has.
			{byExtra("builder"), "oidc:tester:builder", ""}, {byExtra("mtls:builder"), "oidc:tester:mtls:builder", ""},
			{byExtra("ann"), "oidc:tester:ann", ""}, {byExtra("user:ann"), "oidc:tester:user:ann", ""}, {byMain("mtls:builder"), "user:mtls:builder", ""},
		} {
			out := expect(c.who, 200, c.token, "GET", projects, nil)
			found, _ := out["projects"].([]any)
			if out["principal"] != c.who || (len(found) > 0) != (c.project != "") || !strings.Contains(fmt.Sprint(found), c.project) {
				t.Errorf("want %s with %q, got %v", c.who, c.project, out)
			}
		}

		// Each issuer's key, audience and iss count only together.
		for why, token := range map[string]string{
			"main, by the extra key": extra.token(main.URL, "ann", "starport"), "extra, by the main key": main.token(extra.URL, "worker", "testing"),
			"main, for the extra audience": main.token(main.URL, "ann", "testing"), "extra, for the main audience": extra.token(extra.URL, "worker", "starport"),
			"unknown issuer": extra.token("https://other.example", "worker", "testing"), "no issuer": extra.token("", "worker", "testing"),
			"other spelling": extra.token(extra.URL+"/", "worker", "testing"),
		} {
			expect(why, 401, token, "GET", projects, nil)
		}

		// Workers of the extra issuer need both the project and the secret.
		body := createBody("create", release(web("a", "v1")))
		for _, sub := range []string{"keyless", "secretive", "stranger", "builder"} {
			if code, out := call(byExtra(sub), "POST", all, body); code != 403 && code != 404 {
				t.Errorf("%s: got %d %v", sub, code, out)
			}
		}
		op := expect("worker", 202, byExtra("worker"), "POST", all, body)
		if who, _ := op["created_by"].(obj); who["kind"] != "oidc" || who["id"] != "tester:worker" {
			t.Errorf("created by %v", op["created_by"])
		}
		expect("worker", 200, byExtra("worker"), "GET", all, nil)

		// The issuer that is away only matters to its own callers, and so does the next one.
		expect("away", 503, away.token(away.URL, "x", "testing"), "GET", projects, nil)
		extra.Close()
		expect("main during the outage", 200, byMain("ann"), "GET", all, nil)
		d.stop()
	})
}

func TestExtraIssuersRefuseToStart(t *testing.T) {
	t.Parallel()
	for name, extra := range map[string]string{
		"the main issuer again": `[{"issuer": "https://id.example", "audiences": ["a"], "namespace": "x"}]`,
		"no certificates":       `[{"issuer": "https://x.example", "audiences": ["a"], "namespace": "x", "ca_cert": "/does/not/exist.pem"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			host, port := freeAddr(t)
			err := command(t, "daemon", "--bind", host, "--port", port, "--db", filepath.Join(t.TempDir(), "s.db"),
				"--oidc-issuer", "https://id.example", "--oidc-audience", "a", "--oidc-extra-issuers", extra).Run()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 || status("http://"+net.JoinHostPort(host, port)+"/v1/health") != 0 {
				t.Errorf("got %v, want exit status 1", err)
			}
		})
	}
}
