// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/catest"
	"github.com/Work-Fort/Starport/internal/infra/dbtest"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
	"github.com/Work-Fort/Starport/internal/infra/stepca"
)

const (
	appName    = "app-7f3a9c." + appSuffix
	appProfile = "starport-upstream"
	appPath    = "/etc/starport/upstream-tls/main"
)

// keyDrive is a drive with the key of an app.
type keyDrive struct {
	id, name, path string
	vm             string // the only one that ever had it
	attached       bool
	enrollment     obj // as Starport sent it, but for the token
	key            *ecdsa.PrivateKey
	csr            string
	serial         string
	chain          [][]byte
	status         string
}

// appNode is the part of a Nexus node that makes the keys of apps, as strict as the
// real one. It asks Starport for their certificates, and its VMs serve TLS with them.
type appNode struct {
	*cloud
	mu       sync.Mutex
	profiles []string // nil: it can't enroll at all
	drives   map[string]*keyDrive
	past     []string // the drives there were
	keys     map[string]string
	tokens   []string
	private  []string // the keys, which nobody else may see
	asleep   bool     // it doesn't ask Starport yet
	shows    func(*tls.Certificate) *tls.Certificate
}

func (n *appNode) serves(r *http.Request, body []byte) bool {
	return r.URL.Path == "/v1/node/status" || strings.HasPrefix(r.URL.Path, "/v1/drives/drv_key_") || strings.HasPrefix(r.URL.Path, "/v1/drives/sp-tls") ||
		r.URL.Path == "/v1/keyed/drives" && bytes.Contains(body, []byte(`"sp-tls`))
}

func (d *keyDrive) json() obj {
	out := obj{"id": d.id, "name": d.name, "node_id": "node_1", "mount_path": d.path}
	if d.attached {
		out["attachments"] = []obj{{"vm_id": d.vm, "read_only": true}}
	}
	return out
}

func (d *keyDrive) credential() obj {
	return obj{"credential": obj{"drive_id": d.id, "enrollment_id": d.enrollment["enrollment_id"], "node_id": "node_1", "status": "DRIVE_CREDENTIAL_STATUS_" + d.status,
		"issuer_profile": d.enrollment["issuer_profile"], "cert_serial": d.serial}}
}

// state returns the state of a VM of the components.
func (n *appNode) state(vm string) string {
	n.nexus.mu.Lock()
	defer n.nexus.mu.Unlock()
	for _, v := range n.nexus.vms {
		if v.id == vm {
			return v.state
		}
	}
	return ""
}

func (n *appNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var in obj
	_ = json.NewDecoder(r.Body).Decode(&in)
	status, out := n.answer(r, in)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(out)
}

func (n *appNode) answer(r *http.Request, in obj) (int, any) {
	if r.Header.Get("Authorization") != "Bearer nexus-token" {
		return 401, obj{}
	}
	if r.URL.Path == "/v1/node/status" {
		if n.profiles == nil {
			return 200, obj{"node_id": "node_1", "drives": 1}
		}
		return 200, obj{"node_id": "node_1", "csr_issuer": obj{"available": true, "node_id": "node_1", "issuer_profiles": n.profiles}}
	}
	if r.URL.Path == "/v1/keyed/drives" {
		key, name := in["idempotency_key"].(string), in["name"].(string)
		if !nexusName.MatchString(name) || in["mount_path"] != appPath {
			n.Errorf("Starport asks for the drive %v", in)
		}
		if n.keys[key] == "" {
			id := fmt.Sprintf("drv_key_%d", len(n.past)+1)
			n.past, n.keys[key] = append(n.past, id), name
			n.drives[name] = &keyDrive{id: id, name: name, path: appPath}
		}
		if n.drives[name] == nil {
			return refuse(409, "RESOURCE_CHANGED")
		}
		return 201, obj{"drive": n.drives[name].json(), "revision": "1"}
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/drives/"), "/")
	var d *keyDrive
	for name, one := range n.drives {
		if name == parts[0] || one.id == parts[0] {
			d = one
		}
	}
	if d == nil {
		return refuse(404, "")
	}
	switch r.Method + " " + strings.Join(parts[1:], "/") {
	case "GET ":
		return 200, d.json()
	case "DELETE ":
		if d.attached || d.enrollment != nil && d.status != "RETIRED" {
			return refuse(409, "")
		}
		delete(n.drives, d.name)
		return 204, nil
	case "POST attach":
		if vm := in["vm_id"].(string); d.attached || d.vm != "" && d.vm != vm || in["read_only"] != true || n.state(vm) != "created" || d.status != "ENROLLED" {
			n.Errorf("%s is attached with %v", d.json(), in)
			return refuse(409, "")
		}
		d.vm, d.attached = in["vm_id"].(string), true
		return 200, d.json()
	case "POST detach":
		if n.state(d.vm) == "running" {
			n.Error("a drive is taken from a VM that runs")
			return refuse(409, "")
		}
		d.attached = false
		return 200, d.json()
	case "GET credential":
		if d.enrollment == nil || r.URL.Query().Get("enrollment_id") != d.enrollment["enrollment_id"] {
			return refuse(404, "")
		}
		if d.status == "PENDING" && !n.asleep {
			n.sign(d, "") // the token isn't kept
		}
		return 200, d.credential()
	case "POST credential":
		return n.enroll(d, in)
	case "POST credential/retire":
		if d.enrollment == nil {
			return refuse(404, "")
		}
		d.status, d.key = "RETIRED", nil
		return 200, d.credential()
	}
	return 500, obj{}
}

func (n *appNode) enroll(d *keyDrive, in obj) (int, any) {
	token, _ := in["enrollment_token"].(string)
	delete(in, "enrollment_token")
	if d.enrollment != nil {
		return 200, d.credential()
	}
	if !slices.Contains(n.profiles, fmt.Sprint(in["issuer_profile"])) || in["subject_common_name"] != appName || fmt.Sprint(in["dns_sans"]) != "["+appName+"]" ||
		in["node_id"] != "node_1" || in["drive_id"] != d.id || in["principal_id"] == "" || len(token) < 40 {
		n.Errorf("Starport enrolls %v", in)
		return refuse(400, "")
	}
	d.enrollment, d.status = in, "PENDING"
	n.tokens = append(n.tokens, token)
	n.newKey(d)
	if n.asleep {
		return 200, d.credential()
	}
	n.sign(d, token)
	return 200, d.credential()
}

func csrFor(t *testing.T, change func(*x509.CertificateRequest)) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	in := &x509.CertificateRequest{Subject: pkix.Name{CommonName: appName}, DNSNames: []string{appName}}
	if change != nil {
		change(in)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, in, key)
	must(t, err)
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

func (n *appNode) newKey(d *keyDrive) {
	d.key, d.csr = csrFor(n.T, nil)
	raw, err := x509.MarshalPKCS8PrivateKey(d.key)
	must(n.T, err)
	n.private = append(n.private, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})))
}

func fingerprint(csr string) string {
	block, _ := pem.Decode([]byte(csr))
	sum := sha256.Sum256(block.Bytes)
	return hex.EncodeToString(sum[:])
}

// body is what the node sends for d.
func (d *keyDrive) body(more obj) obj {
	out := obj{"enrollment_id": d.enrollment["enrollment_id"], "node_id": "node_1", "principal_id": d.enrollment["principal_id"], "drive_id": d.id,
		"csr_pem": d.csr, "csr_fingerprint": fingerprint(d.csr)}
	maps.Copy(out, more)
	return out
}

// callStarport sends a request with the client certificate of who.
func (c *cloud) callStarport(who, enrollment, action string, body obj) (int, obj) {
	c.Helper()
	raw, err := json.Marshal(body)
	must(c.T, err)
	r := httptest.NewRequestWithContext(c.Context(), "POST", "/api/v1/internal/upstream-tls/enrollments/"+enrollment+"/"+action, bytes.NewReader(raw))
	r.Header.Set("Test-Caller", who)
	w := httptest.NewRecorder()
	c.nodeAPI.ServeHTTP(w, r)
	var out obj
	must(c.T, json.Unmarshal(w.Body.Bytes(), &out))
	return w.Code, out
}

// sign has the first certificate signed, and looks at it as Nexus does.
func (n *appNode) sign(d *keyDrive, token string) {
	code, out := n.callStarport("mtls:node-1", d.enrollment["enrollment_id"].(string), "sign", d.body(obj{"enrollment_token": token}))
	n.take(d, code, out)
}

func (n *appNode) take(d *keyDrive, code int, out obj) {
	n.Helper()
	switch {
	case code/100 == 4 && code != 429 || out["status"] == "UPSTREAM_TLS_ENROLLMENT_STATUS_RETIRED":
		d.status = "FAILED"
	case out["status"] == "UPSTREAM_TLS_ENROLLMENT_STATUS_ISSUED":
		c := out["certificate"].(obj)
		d.chain = nil
		for rest := []byte(c["certificate_pem"].(string)); len(rest) > 0; {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			d.chain = append(d.chain, block.Bytes)
		}
		leaf, err := x509.ParseCertificate(d.chain[0])
		must(n.T, err)
		sum := sha256.Sum256(leaf.Raw)
		if !d.key.PublicKey.Equal(leaf.PublicKey) || c["cert_serial"] != leaf.SerialNumber.Text(16) || c["cert_sha256"] != hex.EncodeToString(sum[:]) ||
			c["dns_server_name"] != appName || len(d.chain) != 2 || !strings.HasPrefix(c["ca_pem"].(string), "-----BEGIN CERTIFICATE") || c["issuer_operation_id"] == "" {
			n.Errorf("Starport answered with %v", c)
		}
		d.serial, d.status = leaf.SerialNumber.Text(16), "ENROLLED"
	}
}

// listen serves TLS like the app in a VM, with what is on the drive that is mounted.
func (n *appNode) listen(vm string) string {
	s := httptest.NewUnstartedServer(http.NotFoundHandler())
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.TLS = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		if n.state(vm) != "running" {
			return nil, errors.New("the VM doesn't run")
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		for _, d := range n.drives {
			if d.attached && d.vm == vm && d.status == "ENROLLED" {
				c := &tls.Certificate{Certificate: d.chain, PrivateKey: d.key}
				if n.shows != nil {
					c = n.shows(c)
				}
				return c, nil
			}
		}
		return nil, errors.New("there is no key")
	}}
	s.StartTLS()
	n.Cleanup(s.Close)
	return s.Listener.Addr().String()
}

// only returns the one drive that there is.
func (n *appNode) only() *keyDrive {
	n.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.drives) != 1 {
		n.Fatalf("there are %d drives with keys", len(n.drives))
	}
	for _, d := range n.drives {
		return d
	}
	return nil
}

func (n *appNode) set(change func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	change()
}

// appCloud is a cloud with a CA for apps, and a slot that needs it.
type appCloud struct {
	*cloud
	ca *catest.CA
	// second is a further Pylon that serves the same route, as it knows it.
	second *gateway
}

func newAppCloud(t *testing.T, db string) *appCloud {
	a := &appCloud{ca: catest.New(t), second: &gateway{}}
	a.cloud = newCloud(t, db, func(c *cloud) {
		c.ca = &stepca.Config{URL: a.ca.URL, Provisioner: catest.Provisioner, Root: a.ca.RootFile, Cert: a.ca.Cert, Key: a.ca.Key}
		c.node = &appNode{cloud: c, profiles: []string{"another", appProfile}, drives: map[string]*keyDrive{}, keys: map[string]string{}}
		c.nexus.listen = c.node.listen
		url := c.pylon.route["url"]
		c.pylon.route, a.second.route = openAppRoute(), openAppRoute()
		c.pylon.route["url"] = url
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a.second.mu.Lock()
			defer a.second.mu.Unlock()
			if r.Method+" "+r.URL.Path != "GET /v1/routes/rt_1" {
				t.Errorf("the second Pylon was asked %s %s", r.Method, r.URL.Path)
			}
			if a.second.down {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_ = json.NewEncoder(w).Encode(obj{"route": a.second.route})
		}))
		t.Cleanup(server.Close)
		c.approve = func(o *domain.Operator) {
			o.Settings.PylonInstances = []string{o.Settings.PylonURL, server.URL}
			slot := &o.Enrollments[0].IngressSlots[0]
			slot.UpstreamTLS = domain.UpstreamTLS{ServerName: appName, CASource: domain.CASourceInternal, IssuerProfile: appProfile}
		}
	})
	return a
}

// secure is full, whose front speaks TLS.
func secure(d string) obj {
	r := full(d)
	front := r["components"].([]obj)[0]
	front["ports"] = []obj{{"name": "https", "port": 8443, "protocol": "PORT_PROTOCOL_HTTPS", "publishable": true}, {"name": "http", "port": 8080, "protocol": "PORT_PROTOCOL_HTTP"}}
	r["ingress"].([]obj)[0]["front_port"] = "https"
	return r
}

// eachAppCloud runs test with release a in service, by its certificate.
func eachAppCloud(t *testing.T, test func(a *appCloud)) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		a := newAppCloud(t, db)
		a.install(secure("a"))
		must(t, a.steady())
		a.expect("deploy", "a")
		a.trusted(true)
		test(a)
	})
}

// trusted expects whether the binding says that Pylon verifies the app.
func (c *cloud) trusted(want bool) {
	c.Helper()
	b := c.binding()
	name, internal := b["upstream_tls_server_name"], b["upstream_tls_internal_ca_configured"]
	if want && (name != appName || internal != true) || !want && (name != nil && name != "" || internal == true) {
		c.Errorf("the binding is %v", b)
	}
}

func (a *appCloud) enrollments() []domain.UpstreamEnrollment {
	a.Helper()
	list, err := a.store.UpstreamEnrollments(a.Context(), domain.InstallationID(strings.TrimPrefix(a.path, "prj_a/installations/")))
	must(a.T, err)
	return list
}

func TestAnAppGetsItsOwnCertificate(t *testing.T) {
	out := logs(t)
	dbtest.Each(t, func(t *testing.T, db string) {
		a := newAppCloud(t, db)
		a.install(secure("a"))
		must(t, a.steady())
		a.expect("deploy", "a")
		a.trusted(true)
		first := a.node.only()
		for _, vm := range a.nexus.running(t) {
			told, front := vm.told["STARPORT_UPSTREAM_TLS_MAIN"], vm.id == first.vm
			if front != (told == appPath) || !front && told != nil {
				t.Errorf("%v is told %v", vm.request["name"], told)
			}
		}
		// Every revision has a VM, an enrollment, a drive and a key of its own.
		a.post("/rollouts", "r", obj{"release": secure("b")})
		must(t, a.steady())
		a.expect("rollout", "b")
		a.trusted(true)
		second := a.node.only()
		list := a.enrollments()
		if second.id == first.id || second.vm == first.vm || second.enrollment["enrollment_id"] == first.enrollment["enrollment_id"] ||
			second.enrollment["principal_id"] == first.enrollment["principal_id"] || len(list) != 2 || a.ca.Signed() != 2 {
			t.Errorf("something is used again: %+v", list)
		}
		if list[0].Status != domain.UpstreamRetired || !list[0].Discarded || list[1].Status != domain.UpstreamIssued {
			t.Errorf("the enrollments are %+v", list)
		}
		a.post("/stop", "s", nil)
		must(t, a.steady())
		a.expect("stop", "")
		if list := a.enrollments(); len(a.node.drives) > 0 || list[1].Status != domain.UpstreamRetired || !list[1].Discarded {
			t.Errorf("after the stop there are %d drives, %+v", len(a.node.drives), list)
		}
		a.post("/start", "s", nil)
		must(t, a.steady())
		a.expect("start", "b")
		if last := a.node.only(); last.id == second.id || len(a.node.past) != 3 {
			t.Error("the start used an old drive")
		}
		a.post("/uninstall", "u", nil)
		must(t, a.steady())
		if len(a.node.drives) > 0 {
			t.Error("the uninstall left a key")
		}

		shown := fmt.Sprint(a.api(200, "ann", "GET", a.path, nil), a.api(200, "ann", "GET", a.path+"/operations", nil), a.enrollments(), a.changes)
		stored := a.dump()
		for _, secret := range append(slices.Clone(a.node.tokens), a.node.private...) {
			secret = strings.TrimPrefix(secret, "-----BEGIN PRIVATE KEY-----\n")[:40]
			for where, text := range map[string]string{"the API": shown, "the database": stored, "the log": out.String()} {
				if strings.Contains(text, secret) {
					t.Errorf("%s has a token or a key", where)
				}
			}
		}
		if len(a.node.tokens) != 3 || !strings.Contains(stored, domain.HashToken(domain.NewSecret([]byte(a.node.tokens[0])))) {
			t.Error("the search doesn't find what is there")
		}
	})
}

// dump returns all that is in the database.
func (a *appCloud) dump() string {
	a.Helper()
	driver, tables := "sqlite", `SELECT name FROM sqlite_master WHERE type = 'table'`
	if sqlstore.IsPostgres(a.db) {
		driver, tables = "pgx", `SELECT table_name FROM information_schema.tables WHERE table_schema = 'public'`
	}
	db, err := sql.Open(driver, a.db)
	must(a.T, err)
	defer db.Close() //nolint:errcheck // only read
	read := func(query string) (out []string) {
		rows, err := db.QueryContext(a.Context(), query)
		must(a.T, err)
		defer rows.Close() //nolint:errcheck // only read
		columns, err := rows.Columns()
		must(a.T, err)
		for rows.Next() {
			values := make([]sql.NullString, len(columns))
			into := make([]any, len(columns))
			for i := range values {
				into[i] = &values[i]
			}
			must(a.T, rows.Scan(into...))
			for _, v := range values {
				out = append(out, v.String)
			}
		}
		must(a.T, rows.Err())
		return out
	}
	var all []string
	for _, table := range read(tables) {
		all = append(all, read(`SELECT * FROM `+table)...) //nolint:gosec // our own tables
	}
	return strings.Join(all, "\n")
}

// stage gets release a as far as a node that has a token and hasn't used it.
func stage(t *testing.T, test func(a *appCloud, d *keyDrive, token string)) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		a := newAppCloud(t, db)
		a.node.asleep = true
		a.install(secure("a"))
		for n := 0; n < 8 && len(a.node.tokens) == 0; n++ {
			_ = a.step()
		}
		a.clock = time.Now()
		if len(a.node.tokens) != 1 {
			t.Fatalf("%d tokens were sent", len(a.node.tokens))
		}
		test(a, a.node.only(), a.node.tokens[0])
	})
}

// answers expects an answer. status is that of the enrollment, or the code of the error.
func (a *appCloud) answers(what string, code int, status string, got int, out obj) obj {
	a.Helper()
	is, _ := out["status"].(string)
	if got != 200 {
		is, _ = out["code"].(string)
	}
	c, _ := out["certificate"].(obj)
	if got != code || !strings.HasSuffix(is, status) || (c != nil) != (status == "ISSUED") {
		a.Errorf("%s: got %d %v, want %d %s", what, got, out, code, status)
	}
	return c
}

func (a *appCloud) ask(who, action string, d *keyDrive, more obj) (int, obj) {
	a.Helper()
	body := d.body(more)
	return a.callStarport(who, body["enrollment_id"].(string), action, body)
}

func TestWhoMayHaveWhatSigned(t *testing.T) {
	stage(t, func(a *appCloud, d *keyDrive, token string) {
		csr := func(change func(*x509.CertificateRequest)) obj {
			_, text := csrFor(a.T, change)
			return obj{"csr_pem": text, "csr_fingerprint": fingerprint(text)}
		}
		for name, c := range map[string]struct {
			who    string
			more   obj
			code   int
			status string
		}{
			"another node":                 {"mtls:node-2", nil, 403, "PERMISSION_DENIED"},
			"another node, as itself":      {"mtls:node-2", obj{"node_id": "node_2"}, 403, "PERMISSION_DENIED"},
			"a node in the name of others": {"mtls:node-1", obj{"node_id": "node_2"}, 403, "PERMISSION_DENIED"},
			"an agent":                     {"mtls:builder", nil, 403, "PERMISSION_DENIED"},
			"a user":                       {"user:ann", nil, 403, "PERMISSION_DENIED"},
			"nobody":                       {"", nil, 403, "PERMISSION_DENIED"},
			"another principal":            {"mtls:node-1", obj{"principal_id": "utp_x"}, 403, "PERMISSION_DENIED"},
			"another drive":                {"mtls:node-1", obj{"drive_id": "drv_x"}, 403, "PERMISSION_DENIED"},
			"no token":                     {"mtls:node-1", obj{"enrollment_token": ""}, 403, "PERMISSION_DENIED"},
			"another token":                {"mtls:node-1", obj{"enrollment_token": token + "x"}, 403, "PERMISSION_DENIED"},
			"another name":                 {"mtls:node-1", csr(func(r *x509.CertificateRequest) { r.Subject.CommonName = ""; r.DNSNames = []string{"b." + appSuffix} }), 403, "PERMISSION_DENIED"},
			"two names":                    {"mtls:node-1", csr(func(r *x509.CertificateRequest) { r.DNSNames = append(r.DNSNames, "b."+appSuffix) }), 400, ""},
			"a wildcard":                   {"mtls:node-1", csr(func(r *x509.CertificateRequest) { r.Subject.CommonName = ""; r.DNSNames = []string{"*." + appSuffix} }), 400, ""},
			"another common name":          {"mtls:node-1", csr(func(r *x509.CertificateRequest) { r.Subject.CommonName = "x" }), 400, ""},
			"another fingerprint":          {"mtls:node-1", obj{"csr_fingerprint": strings.Repeat("0", 64)}, 400, ""},
			"no request":                   {"mtls:node-1", obj{"csr_pem": "x"}, 400, ""},
			"an unknown field":             {"mtls:node-1", obj{"ca": "x"}, 400, ""},
		} {
			more := obj{"enrollment_token": token}
			maps.Copy(more, c.more)
			code, out := a.ask(c.who, "sign", d, more)
			a.answers(name, c.code, c.status, code, out)
		}
		code, out := a.callStarport("mtls:node-1", "ute_x", "sign", d.body(obj{"enrollment_token": token}))
		a.answers("another path", 400, "", code, out)
		code, out = a.callStarport("mtls:node-1", "ute_x", "sign", d.body(obj{"enrollment_token": token, "enrollment_id": "ute_x"}))
		a.answers("another enrollment", 403, "PERMISSION_DENIED", code, out)
		code, out = a.ask("mtls:node-1", "renew", d, obj{"current_cert_serial": ""})
		a.answers("renewal of nothing", 403, "PERMISSION_DENIED", code, out)
		if a.ca.Signed() > 0 {
			t.Fatal("something was signed")
		}

		code, out = a.ask("mtls:node-1", "sign", d, obj{"enrollment_token": token})
		c := a.answers("sign", 200, "ISSUED", code, out)
		// Who lost the answer gets the same, also without the token.
		for _, again := range []string{token, ""} {
			code, out = a.ask("mtls:node-1", "sign", d, obj{"enrollment_token": again})
			if same := a.answers("replay", 200, "ISSUED", code, out); same["certificate_pem"] != c["certificate_pem"] {
				t.Error("the replay has another certificate")
			}
			more := csr(nil)
			more["enrollment_token"] = again
			code, out = a.ask("mtls:node-1", "sign", d, more)
			a.answers("a spent token for another key", 403, "PERMISSION_DENIED", code, out)
		}
		code, out = a.ask("mtls:node-1", "sign", d, obj{"enrollment_token": token + "x"})
		a.answers("replay with another token", 403, "PERMISSION_DENIED", code, out)
		if a.ca.Signed() != 1 {
			t.Errorf("%d certificates were signed", a.ca.Signed())
		}
	})
}

// next returns the body of a renewal with a new key, or with that of d.
func (a *appCloud) next(serial any) obj {
	_, text := csrFor(a.T, nil)
	return obj{"csr_pem": text, "csr_fingerprint": fingerprint(text), "current_cert_serial": serial}
}

func TestRenewal(t *testing.T) {
	eachAppCloud(t, func(a *appCloud) {
		d := a.node.only()
		one := a.next(d.serial)
		code, out := a.ask("mtls:node-2", "renew", d, one)
		a.answers("another node", 403, "PERMISSION_DENIED", code, out)
		code, out = a.ask("mtls:node-1", "renew", d, a.next("abc"))
		a.answers("another serial", 403, "PERMISSION_DENIED", code, out)

		code, out = a.ask("mtls:node-1", "renew", d, one)
		second := a.answers("renew", 200, "ISSUED", code, out)
		code, out = a.ask("mtls:node-1", "renew", d, one)
		if same := a.answers("replay", 200, "ISSUED", code, out); same["cert_serial"] != second["cert_serial"] || second["cert_serial"] == d.serial {
			t.Errorf("the replay has %v, not %v", same["cert_serial"], second["cert_serial"])
		}
		code, out = a.ask("mtls:node-1", "renew", d, a.next(d.serial))
		a.answers("a spent serial for another key", 403, "PERMISSION_DENIED", code, out)
		two := a.next(second["cert_serial"])
		code, out = a.ask("mtls:node-1", "renew", d, two)
		a.answers("the next one", 200, "ISSUED", code, out)
		if a.ca.Signed() != 3 {
			t.Errorf("%d certificates were signed", a.ca.Signed())
		}

		// The CA refuses, so nothing is lost and the node may ask again.
		third := a.next(out["certificate"].(obj)["cert_serial"])
		a.ca.Behave(catest.Behave{Status: 503})
		code, out = a.ask("mtls:node-1", "renew", d, third)
		a.answers("no answer", 200, "UNKNOWN_OUTCOME", code, out)

		// A stop goes before everything that was issued.
		a.ca.Behave(catest.Behave{})
		a.post("/stop", "s", nil)
		must(t, a.steady())
		for name, body := range map[string]obj{"replay": two, "a spent serial": one, "an unknown outcome": third, "a new one": a.next("abc")} {
			code, out = a.ask("mtls:node-1", "renew", d, body)
			a.answers(name+" after the stop", 200, "RETIRED", code, out)
		}
		code, out = a.ask("mtls:node-1", "sign", d, nil)
		a.answers("sign after the stop", 200, "RETIRED", code, out)
		if a.ca.Signed() != 3 {
			t.Errorf("%d certificates were signed after the stop", a.ca.Signed())
		}
	})
}

func TestTheCARefuses(t *testing.T) {
	stage(t, func(a *appCloud, d *keyDrive, token string) {
		a.ca.Behave(catest.Behave{Status: 403})
		code, out := a.ask("mtls:node-1", "sign", d, obj{"enrollment_token": token})
		a.answers("refused", 503, "UNAVAILABLE", code, out)
		a.ca.Behave(catest.Behave{})
		code, out = a.ask("mtls:node-1", "sign", d, obj{"enrollment_token": token})
		a.answers("again", 200, "ISSUED", code, out)
	})
}

// TestAnUnknownOutcome: whatever the CA may have signed, it isn't asked again.
func TestAnUnknownOutcome(t *testing.T) {
	stage(t, func(a *appCloud, d *keyDrive, token string) {
		a.ca.Behave(catest.Behave{Lose: true})
		code, out := a.ask("mtls:node-1", "sign", d, obj{"enrollment_token": token})
		a.answers("lost", 200, "UNKNOWN_OUTCOME", code, out)
		a.ca.Behave(catest.Behave{})
		code, out = a.ask("mtls:node-1", "sign", d, nil)
		a.answers("while it may still be asked", 503, "UNAVAILABLE", code, out)
		a.clock = a.clock.Add(time.Minute)
		for _, again := range []string{token, ""} {
			code, out = a.ask("mtls:node-1", "sign", d, obj{"enrollment_token": again})
			a.answers("later", 200, "UNKNOWN_OUTCOME", code, out)
		}
		more := a.next(nil)
		delete(more, "current_cert_serial")
		more["enrollment_token"] = token
		code, out = a.ask("mtls:node-1", "sign", d, more)
		a.answers("another key", 403, "PERMISSION_DENIED", code, out)
		if a.ca.Signed() != 1 || a.pylon.serves() != "" {
			t.Errorf("%d were signed, %q is served", a.ca.Signed(), a.pylon.serves())
		}

		// The exact request is kept. What comes of it late is given out, as long as it may.
		r := domain.UpstreamRequest{EnrollmentID: d.enrollment["enrollment_id"].(string), Node: "node_1", PrincipalID: d.enrollment["principal_id"].(string),
			DriveID: d.id, CSR: d.csr, CSRFingerprint: fingerprint(d.csr)}
		issue, fresh, err := a.store.BeginUpstreamIssue(t.Context(), r, appName)
		must(t, err)
		if fresh || issue.CSR != d.csr || issue.OperationID == "" || issue.Status != domain.UpstreamUnknown {
			t.Fatalf("got %+v", issue)
		}
		leaf := a.ca.Between.Sign(catest.Leaf(appName), d.key.Public())
		sum := sha256.Sum256(leaf.Raw)
		late := domain.UpstreamCertificate{ChainPEM: catest.PEM(leaf, a.ca.Between.Cert), CAPEM: catest.PEM(a.ca.Root.Cert), Serial: leaf.SerialNumber.Text(16),
			SHA256: hex.EncodeToString(sum[:]), NotBefore: leaf.NotBefore, NotAfter: leaf.NotAfter}
		if done, err := a.store.FinishUpstreamIssue(t.Context(), issue.OperationID, late); err != nil || done.Status != domain.UpstreamIssued {
			t.Fatalf("got %+v, %v", done, err)
		}
		code, out = a.ask("mtls:node-1", "sign", d, nil)
		a.answers("late", 200, "ISSUED", code, out)
		must(t, a.store.RetireUpstreamEnrollment(t.Context(), r.EnrollmentID))
		code, out = a.ask("mtls:node-1", "sign", d, nil)
		a.answers("late, but retired", 200, "RETIRED", code, out)
	})
}

func TestAnUnknownOutcomeEndsTheRollout(t *testing.T) {
	eachAppCloud(t, func(a *appCloud) {
		was := a.pylon.serves()
		a.ca.Behave(catest.Behave{Lose: true})
		a.clock = time.Now()
		a.post("/rollouts", "r", obj{"release": secure("b")})
		for range 3 {
			_ = a.step()
		}
		a.ended("BLOCKED", "UNAVAILABLE") // the outcome may still be found
		for range 12 {
			_ = a.step()
			if a.pylon.serves() != was {
				t.Fatalf("%q is served", a.pylon.serves())
			}
		}
		_ = a.steady()
		a.ended("FAILED", "COMPONENT_NOT_READY")
		a.expect("failed", "a")
		if a.ca.Signed() != 2 {
			t.Errorf("%d were signed", a.ca.Signed())
		}
		a.ca.Behave(catest.Behave{})
		a.post("/rollouts", "again", obj{"release": secure("b")})
		must(t, a.steady())
		a.expect("again", "b")
		if a.node.only().id != a.node.past[2] || a.ca.Signed() != 3 {
			t.Error("the next rollout used an old enrollment")
		}
	})
}

// TestRetiredWhileTheCAWorks: a certificate that comes too late is given to nobody.
func TestRetiredWhileTheCAWorks(t *testing.T) {
	stage(t, func(a *appCloud, d *keyDrive, token string) {
		a.ca.Behave(catest.Behave{Before: func() { a.post("/stop", "s", nil) }})
		code, out := a.ask("mtls:node-1", "sign", d, obj{"enrollment_token": token})
		a.answers("sign", 200, "RETIRED", code, out)
		if a.ca.Signed() != 1 {
			t.Error("the CA signed nothing")
		}
	})
	t.Run("renew", func(t *testing.T) {
		eachAppCloud(t, func(a *appCloud) {
			d := a.node.only()
			a.ca.Behave(catest.Behave{Before: func() {
				must(t, a.store.RetireUpstreamEnrollment(a.Context(), d.enrollment["enrollment_id"].(string)))
			}})
			one := a.next(d.serial)
			for range 2 {
				code, out := a.ask("mtls:node-1", "renew", d, one)
				a.answers("renew", 200, "RETIRED", code, out)
			}
		})
	})
}

// TestWithoutTheProfileNoTokenIsMade: the node would take another issuer.
func TestWithoutTheProfileNoTokenIsMade(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		a := newAppCloud(t, db)
		for _, profiles := range [][]string{nil, {}, {"another", appProfile + "-2"}} {
			a.node.set(func() { a.node.profiles = profiles })
			if a.path == "" {
				a.install(secure("a"))
			}
			_ = a.steady()
			if list := a.enrollments(); len(a.node.tokens) > 0 || len(a.node.past) > 0 || a.ca.Signed() > 0 || a.pylon.serves() != "" || len(list) != 1 || list[0].TokenHash != "" {
				t.Fatalf("with %v: %d tokens, %d drives, %+v", profiles, len(a.node.tokens), len(a.node.past), list)
			}
			a.ended("BLOCKED", "UNAVAILABLE")
		}
		a.node.set(func() { a.node.profiles = []string{appProfile} })
		must(t, a.steady())
		a.expect("with the profile", "a")
	})
}

func TestWithoutACANothingIsEnrolled(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		a := newAppCloud(t, db)
		a.service.ca = nil
		a.restart()
		a.install(secure("a"))
		_ = a.steady()
		if len(a.nexus.vms) > 0 || len(a.enrollments()) > 0 || a.pylon.serves() != "" {
			t.Error("it was rolled out")
		}
		if code, _ := a.callStarport("mtls:node-1", "ute_1", "sign", obj{}); code != 404 {
			t.Errorf("got %d", code)
		}
	})
}

func TestAnAppNeedsAPortWithTLS(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		a := newAppCloud(t, db)
		a.install(full("a"))
		_ = a.steady()
		a.ended("FAILED", "INVALID_ARGUMENT")
		if len(a.nexus.vms) > 0 || a.pylon.serves() != "" {
			t.Error("it was rolled out")
		}
	})
}

// TestOneStalePylonHoldsTheTraffic: each instance serves callers.
func TestOneStalePylonHoldsTheTraffic(t *testing.T) {
	for name, spoil := range map[string]func(route obj){
		"another name": func(r obj) { r["upstream"].(obj)["service_endpoint"].(obj)["tls_server_name"] = "b." + appSuffix },
		"no name":      func(r obj) { delete(r["upstream"].(obj)["service_endpoint"].(obj), "tls_server_name") },
		"another CA": func(r obj) {
			r["upstream"].(obj)["service_endpoint"].(obj)["tls_ca_source"] = "UPSTREAM_CA_SOURCE_SYSTEM"
		},
		"no CA":        func(r obj) { delete(r["upstream"].(obj)["service_endpoint"].(obj), "tls_ca_source") },
		"no TLS":       func(r obj) { r["upstream"].(obj)["service_endpoint"].(obj)["protocol"] = "ROUTE_PROTOCOL_HTTP" },
		"another host": func(r obj) { r["upstream"].(obj)["service_endpoint"].(obj)["preserve_host"] = false },
		"forwarding":   func(r obj) { r["access"].(obj)["forward_authorization"] = true },
		"other access": func(r obj) { r["access"].(obj)["policy_ref"] = "pol_x" },
		"public":       func(r obj) { r["listener"].(obj)["bind"].(obj)["scope"] = "BIND_SCOPE_PUBLIC" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dbtest.Each(t, func(t *testing.T, db string) {
				a := newAppCloud(t, db)
				good, bad := openAppRoute(), openAppRoute()
				spoil(bad)
				a.second.edit(func() { a.second.route = bad })
				a.install(secure("a"))
				_ = a.steady()
				if a.pylon.serves() != "" || a.pylon.patches > 0 {
					t.Fatalf("%q is served", a.pylon.serves())
				}
				a.second.edit(func() { a.second.route = good })
				a.post("/rollouts", "again", obj{"release": secure("a")})
				must(t, a.steady())
				a.expect("once it fits", "a")
				a.trusted(true)
				// Drift in service.
				a.second.edit(func() { a.second.route = bad })
				_ = a.steady()
				if a.pylon.serves() != "" {
					t.Errorf("%q is served over a route that doesn't fit", a.pylon.serves())
				}
				if b := a.binding(); b["state"] != "INGRESS_BINDING_STATE_MISMATCH" {
					t.Errorf("the binding is %v", b)
				}
				a.trusted(false)
				a.second.edit(func() { a.second.route = good })
				must(t, a.steady())
				a.expect("back again", "a")
				a.trusted(true)
			})
		})
	}
}

func openAppRoute() obj {
	r := openRoute()
	upstream := r["upstream"].(obj)["service_endpoint"].(obj)
	upstream["protocol"], upstream["tls_server_name"], upstream["tls_ca_source"] = "ROUTE_PROTOCOL_HTTPS", appName, "UPSTREAM_CA_SOURCE_INTERNAL"
	return r
}

func TestAPylonThatDoesntAnswerHoldsTheTraffic(t *testing.T) {
	eachAppCloud(t, func(a *appCloud) {
		was := a.pylon.serves()
		a.second.edit(func() { a.second.down = true })
		a.post("/rollouts", "r", obj{"release": secure("b")})
		_ = a.steady()
		if a.pylon.serves() != was {
			t.Errorf("%q is served", a.pylon.serves())
		}
		if b := a.binding(); b["state"] != "INGRESS_BINDING_STATE_UNAVAILABLE" {
			t.Errorf("the binding is %v", b)
		}
		a.trusted(false)
		// What the others say still counts.
		a.pylon.edit(func() {
			a.pylon.route["upstream"].(obj)["service_endpoint"].(obj)["tls_server_name"] = "b." + appSuffix
		})
		_ = a.steady()
		if a.pylon.serves() != "" {
			t.Errorf("%q is served over a route that doesn't fit", a.pylon.serves())
		}
	})
}

// TestTheHandshakeComesBeforeTheTraffic: a route that says the right thing isn't enough.
func TestTheHandshakeComesBeforeTheTraffic(t *testing.T) {
	leaf := func(change func(*x509.Certificate)) func(a *appCloud) tls.Certificate {
		return func(a *appCloud) tls.Certificate {
			c := catest.Leaf(appName)
			change(c)
			return a.ca.Between.Issue(c, a.ca.Between)
		}
	}
	for name, shows := range map[string]func(a *appCloud) tls.Certificate{
		"wrong SAN":  leaf(func(c *x509.Certificate) { c.DNSNames = []string{"b." + appSuffix} }),
		"extra SAN":  leaf(func(c *x509.Certificate) { c.DNSNames = append(c.DNSNames, "b."+appSuffix) }),
		"wildcard":   leaf(func(c *x509.Certificate) { c.DNSNames = []string{"*." + appSuffix} }),
		"clientAuth": leaf(func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} }),
		"expired": leaf(func(c *x509.Certificate) {
			c.NotBefore, c.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
		}),
		"another CA": func(a *appCloud) tls.Certificate { return catest.NewAuthority(a.T, nil).Issue(catest.Leaf(appName)) },
	} {
		t.Run(name, func(t *testing.T) {
			eachAppCloud(t, func(a *appCloud) {
				was, bad := a.pylon.serves(), shows(a)
				a.node.set(func() { a.node.shows = func(*tls.Certificate) *tls.Certificate { return &bad } })
				a.post("/rollouts", "r", obj{"release": secure("b")})
				for range 12 {
					_ = a.step()
					if a.pylon.serves() != was {
						t.Fatalf("%q is served", a.pylon.serves())
					}
				}
				_ = a.steady()
				a.ended("FAILED", "COMPONENT_NOT_READY")
				a.expect("failed", "a")
				if d := a.node.only(); d.id != a.node.past[0] {
					t.Error("the drive of the failed revision is left")
				}
			})
		})
	}
}

// TestARevokedSlotRetiresItsCertificate, whether or not Pylon answers.
func TestARevokedSlotRetiresItsCertificate(t *testing.T) {
	eachAppCloud(t, func(a *appCloud) {
		d := a.node.only()
		a.pylon.edit(func() { a.pylon.down = true })
		a.revoke(func(o *domain.Operator) { o.Enrollments[0].IngressSlots = nil })
		code, out := a.ask("mtls:node-1", "sign", d, nil)
		a.answers("sign", 200, "RETIRED", code, out)
		_ = a.steady()
		if list := a.enrollments(); list[0].Status != domain.UpstreamRetired {
			t.Errorf("it is %+v", list)
		}
		a.pylon.edit(func() { a.pylon.down = false })
		_ = a.steady()
		if a.pylon.serves() != "" {
			t.Errorf("%q is served", a.pylon.serves())
		}
	})
}

// TestStarportCanEndWhileItEnrolls is TestStarportCanEndAfterEveryChange for apps with
// a certificate. No key is left, and none is used by two VMs. It only cuts after what
// has to do with keys, and the VMs that have them: the other test has the rest.
func TestStarportCanEndWhileItEnrolls(t *testing.T) {
	run := func(a *appCloud) {
		a.phases(func() {
			a.install(secure("a"))
			_ = a.steady()
			a.expect("deploy", "a")
		}, func() {
			a.post("/rollouts", "r", obj{"release": secure("b")})
			_ = a.steady()
			a.expect("rollout", "b")
		})
		if len(a.node.drives) > 0 {
			a.Errorf("%d drives are left", len(a.node.drives))
		}
	}
	var cuts []int
	t.Run("whole", func(t *testing.T) {
		a := newAppCloud(t, filepath.Join(t.TempDir(), "starport.db"))
		run(a)
		for i, change := range a.changes {
			if strings.Contains(change, "drv_key") || strings.Contains(change, "/v1/keyed/") || strings.HasPrefix(change, "DELETE /v1/vms") || change == "PATCH endpoint" {
				cuts = append(cuts, i+1)
			}
		}
	})
	if len(cuts) < 15 {
		t.Fatalf("only %d changes", len(cuts))
	}
	for _, n := range cuts {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			t.Parallel()
			dbtest.Each(t, func(t *testing.T, db string) {
				a := newAppCloud(t, db)
				a.cutAt = n
				run(a)
				if a.count() < n {
					t.Error("Starport was never cut off")
				} else if t.Failed() {
					t.Logf("cut after %s; %v", a.changes[n-1], a.api(200, "ann", "GET", a.path+"/operations", nil))
				}
			})
		})
	}
}
