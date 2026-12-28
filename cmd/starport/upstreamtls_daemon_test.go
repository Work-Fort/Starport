// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Starport/internal/config"
	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/catest"
)

func upstreamArgs(ca *catest.CA) []string {
	return []string{"--upstream-ca-url", ca.URL, "--upstream-ca-provisioner", catest.Provisioner, "--upstream-ca-root", ca.RootFile,
		"--upstream-ca-x5c-cert", ca.Cert, "--upstream-ca-x5c-key", ca.Key, "--upstream-ca-dns-suffix", appSuffix,
		"--upstream-tls-node-identities", "node_1=node-1"}
}

// TestTheNodeAPIOfTheDaemon: only the listener for certificates has it, only for nodes,
// and only if there is a CA.
func TestTheNodeAPIOfTheDaemon(t *testing.T) {
	t.Parallel()
	callers, server, ca := newCA(t), newCA(t), catest.New(t)
	f := server.files()
	callers.writeCA(f)
	const path = "/api/v1/internal/upstream-tls/enrollments/ute_1/"
	_, csr := csrFor(t, nil)
	body := obj{"enrollment_id": "ute_1", "node_id": "node_1", "principal_id": "utp_1", "drive_id": "drv_1", "csr_pem": csr, "csr_fingerprint": fingerprint(csr)}
	node, agent := callers.client("node-1.agents.example"), callers.client("builder.agents.example")

	d := startDual(t, server, f, filepath.Join(t.TempDir(), "with.db"), upstreamArgs(ca)...)
	for _, action := range []string{"sign", "renew"} {
		for name, cert := range map[string]*tls.Certificate{"a node without an enrollment": node, "an agent": agent} {
			if out := d.expect(403, cert, "POST", d.mtls+path+action, nil, body); out["code"] != "STARPORT_ERROR_CODE_PERMISSION_DENIED" {
				t.Errorf("%s: got %v", name, out)
			}
		}
		d.expect(401, callers.client("node-1.others.example"), "POST", d.mtls+path+action, nil, body)
		if _, _, err := d.send(nil, 0, "POST", d.mtls+path+action, nil, body); err == nil {
			t.Error("somebody without a certificate was let in")
		}
		if _, _, err := d.send(newCA(t).client("node-1.agents.example"), 0, "POST", d.mtls+path+action, nil, body); err == nil {
			t.Error("a certificate of another authority was let in")
		}
		d.expect(404, nil, "POST", d.plain+path+action, nil, body)
	}
	d.stop()

	d = startDual(t, server, f, filepath.Join(t.TempDir(), "without.db"))
	d.expect(404, node, "POST", d.mtls+path+"sign", nil, body)
	d.stop()
	if ca.Signed() > 0 {
		t.Error("something was signed")
	}

	// It doesn't start with files that it can't use.
	ca.Write(ca.RootFile, "")
	host, port := freeAddr(t)
	args := append([]string{"daemon", "--bind", host, "--port", port, "--db", filepath.Join(t.TempDir(), "bad.db")}, f.args("127.0.0.1:0")...)
	if err := command(t, append(args, upstreamArgs(ca)...)...).Run(); err == nil {
		t.Error("it started without a root certificate")
	}
}

func TestOperatorChecksServerNames(t *testing.T) {
	t.Parallel()
	c := &cloud{service: &service{T: t, factory: &fakeFactory{}, nexus: &fakeNexus{}}, pylon: &gateway{route: obj{"url": "https://pylon.example"}}}
	c.factory.url, c.nexus.url = "https://factory.example", "https://nexus.example"
	for name, u := range map[string]struct {
		domain.UpstreamTLS
		ok bool
	}{
		"good":            {domain.UpstreamTLS{ServerName: appName, CASource: "internal", IssuerProfile: appProfile}, true},
		"none":            {domain.UpstreamTLS{}, true},
		"no profile":      {domain.UpstreamTLS{ServerName: appName, CASource: "internal"}, false},
		"no source":       {domain.UpstreamTLS{ServerName: appName, IssuerProfile: appProfile}, false},
		"no name":         {domain.UpstreamTLS{CASource: "internal", IssuerProfile: appProfile}, false},
		"another source":  {domain.UpstreamTLS{ServerName: appName, CASource: "any", IssuerProfile: appProfile}, false},
		"another domain":  {domain.UpstreamTLS{ServerName: "app.other.example", CASource: "internal", IssuerProfile: appProfile}, false},
		"two labels":      {domain.UpstreamTLS{ServerName: "a.b." + appSuffix, CASource: "internal", IssuerProfile: appProfile}, false},
		"the domain":      {domain.UpstreamTLS{ServerName: appSuffix, CASource: "internal", IssuerProfile: appProfile}, false},
		"a wildcard":      {domain.UpstreamTLS{ServerName: "*." + appSuffix, CASource: "internal", IssuerProfile: appProfile}, false},
		"upper case":      {domain.UpstreamTLS{ServerName: strings.ToUpper(appName), CASource: "internal", IssuerProfile: appProfile}, false},
		"one label":       {domain.UpstreamTLS{ServerName: "app", CASource: "internal", IssuerProfile: appProfile}, false},
		"system":          {domain.UpstreamTLS{ServerName: appName, CASource: "system"}, true},
		"system, profile": {domain.UpstreamTLS{ServerName: appName, CASource: "system", IssuerProfile: appProfile}, false},
	} {
		c.approve = func(o *domain.Operator) { o.Enrollments[0].IngressSlots[0].UpstreamTLS = u.UpstreamTLS }
		document, err := json.Marshal(c.operator())
		must(t, err)
		cfg := &config.Config{DB: filepath.Join(t.TempDir(), "s.db"), UpstreamCA: config.UpstreamCA{DNSSuffix: appSuffix}}
		if err := applyOperator(t.Context(), cfg, bytes.NewReader(document)); (err == nil) != u.ok {
			t.Errorf("%s: got %v", name, err)
		}
	}
}
