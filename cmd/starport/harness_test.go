// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/app"
	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/armory"
	"github.com/Work-Fort/Starport/internal/infra/container"
	"github.com/Work-Fort/Starport/internal/infra/dbtest"
	"github.com/Work-Fort/Starport/internal/infra/factory"
	"github.com/Work-Fort/Starport/internal/infra/httpapi"
	"github.com/Work-Fort/Starport/internal/infra/peer"
	"github.com/Work-Fort/Starport/internal/infra/secretfiles"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
	"github.com/Work-Fort/Starport/internal/infra/stepca"
)

const secretValue = "hunter2-tls-key"

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func digest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// tokens takes the name of a user as their token.
type tokens struct{}

func (tokens) Verify(token string) (domain.Principal, error) {
	if token == "forged" {
		return "", domain.ErrUnauthenticated
	}
	return domain.Principal("user:" + token), nil
}

// authority can be made unavailable.
type authority struct {
	*sqlstore.Store
	down bool
}

func (a *authority) Permissions(ctx context.Context, who domain.Principal, project string, id domain.InstallationID) ([]domain.Permission, error) {
	if a.down {
		return nil, os.ErrDeadlineExceeded
	}
	return a.Store.Permissions(ctx, who, project, id)
}

func (a *authority) Projects(ctx context.Context, who domain.Principal) ([]domain.ProjectAccess, error) {
	if a.down {
		return nil, os.ErrDeadlineExceeded
	}
	return a.Store.Projects(ctx, who)
}

// service is Starport between a fake Factory and a fake Nexus, which outlive it.
type service struct {
	*testing.T
	db, dir   string
	factory   *fakeFactory
	nexus     *fakeNexus
	clock     time.Time
	store     *sqlstore.Store
	authority *authority
	handler   http.Handler
	*app.Reconciler
	worker *app.Worker
	// ca is what the daemon would be told of the CA for apps, or nothing.
	ca       *stepca.Config
	upstream *app.UpstreamTLS
	nodeAPI  http.Handler // what callers with a client certificate reach
	// engine runs the apps instead of nexus, if it is set.
	engine *container.Client
	// catalogs is how catalogs are reached, if not as usual.
	catalogs http.RoundTripper
	imports  *app.Importer
	watcher  *app.AdvisoryWatcher
	alerts   *alertLog // outlives a restart
}

const appSuffix = "apps.example"

func operator(f *fakeFactory, n *fakeNexus) domain.Operator {
	return domain.Operator{
		Settings: &domain.Settings{FactoryURL: f.url, RegistryHost: "registry.example", NexusURL: n.url, NexusCredential: "nexus"},
		Grants: []domain.Grant{
			{Principal: "user:ann", ProjectID: "prj_a", Permission: domain.PermissionWrite},
			{Principal: "user:rea", ProjectID: "prj_a", Permission: domain.PermissionRead},
			{Principal: "user:bob", ProjectID: "prj_b", Permission: domain.PermissionAdmin},
		},
		SecretGrants: []domain.SecretGrant{{Principal: "user:ann", Ref: "sec_tls"}, {Principal: "user:ann", Ref: "sec_other"}, {Principal: "user:bob", Ref: "sec_tls"}},
		Enrollments: []domain.Enrollment{
			{ID: "enr_a", ProjectID: "prj_a", Slug: "wiki", PinPrefix: "wiki.", PinCredential: "pin-a", PullCredential: "pull", NetworkCIDR: "10.90.1.0/24", Secrets: []string{"sec_tls"}},
			{ID: "enr_b", ProjectID: "prj_b", Slug: "blog", PinPrefix: "blog.", PinCredential: "pin-b", PullCredential: "pull", NetworkCIDR: "10.90.2.0/24"},
		},
	}
}

func eachService(t *testing.T, test func(s *service)) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		s := &service{T: t, db: db, dir: dbtest.Dir(t), factory: newFactory(t), nexus: newNexus(t), clock: time.Now()}
		for name, content := range map[string]string{"credentials/nexus": "nexus-token\n", "credentials/pull": "pull-token",
			"credentials/pin-a": "pin-a-token", "credentials/pin-b": "pin-b-token", "secrets/sec_tls/v1": secretValue, "secrets/sec_tls/v2": secretValue + "-2"} {
			file := filepath.Join(s.dir, name)
			must(t, os.MkdirAll(filepath.Dir(file), 0o700))
			must(t, os.WriteFile(file, []byte(content), 0o600))
		}
		s.factory.grants = map[string]string{"pull-token": "read", "pin-a-token": "wiki.", "pin-b-token": "blog."}
		for _, repo := range []string{"web", "api", "cache"} {
			for _, d := range []string{"a", "b", "c"} {
				s.factory.images[repo+"@"+digest(d)] = true
			}
		}
		s.open()
		defer func() { must(t, s.store.Close()) }()
		must(t, s.store.ApplyOperator(t.Context(), operator(s.factory, s.nexus)))
		test(s)
	})
}

func (s *service) open() {
	s.Helper()
	store, err := sqlstore.Open(s.Context(), s.db)
	must(s.T, err)
	secrets, clock := secretfiles.New(s.dir), func() time.Time { return s.clock }
	s.store, s.authority = store, &authority{Store: store}
	registry, peers := factory.New(store, secrets), peer.New(store, secrets)
	catalogs := armory.New(s.catalogs, s.dir)
	s.imports = app.NewImporter(peers, catalogs, registry)
	if s.alerts == nil {
		s.alerts = &alertLog{}
	}
	s.watcher = app.NewAdvisoryWatcher(peers, catalogs, store, clock, slog.New(slog.NewJSONHandler(s.alerts, nil)))
	runs := runtimeOf(s.engine, store, secrets, peers)
	s.worker = app.NewWorker(store, app.Runtimes{Databases: runs.databases, Jobs: runs.jobs, Secrets: secrets, Registry: registry, Now: clock})
	var signer domain.UpstreamSigner
	var ca *stepca.CA
	var nodes map[domain.Principal]string
	if s.ca != nil {
		ca, err = stepca.New(*s.ca)
		must(s.T, err)
		signer, nodes = ca, map[domain.Principal]string{"mtls:node-1": "node_1", "mtls:node-2": "node_2"}
	}
	s.upstream = app.NewUpstreamTLS(store, runs.drives, signer, appSuffix, clock)
	deployer := app.NewDeployer(store, registry, runs.compute, secrets, clock).
		With(s.worker, app.NewIngress(store, peers, peers).Verify(stepca.NewProber(ca))).Enroll(s.upstream).Import(s.imports)
	s.Reconciler = app.NewReconciler(store, store, deployer)
	service := app.NewService(s.authority, store, store).Limit(runs.check).Import(s.imports)
	api := &httpapi.API{Health: app.NewHealth(store), Service: service, Tasks: app.NewTasks(service, store), Tokens: tokens{}, Upstream: s.upstream, Nodes: nodes}
	s.handler = api.Server("").Handler
	// TestTheNodeAPIOfTheDaemon has the real listener.
	s.nodeAPI = api.CertificateServer("", func(r *http.Request) (domain.Principal, error) {
		return domain.Principal(r.Header.Get("Test-Caller")), nil
	}).Handler
}

func (s *service) restart() {
	s.Helper()
	must(s.T, s.store.Close())
	s.open()
}

// api sends a request as a user and expects a status.
func (s *service) api(status int, who, method, path string, body any) obj {
	s.Helper()
	raw, err := json.Marshal(body)
	must(s.T, err)
	r := httptest.NewRequestWithContext(s.Context(), method, "/api/v1/projects/"+path, bytes.NewReader(raw))
	r.Header.Set("Authorization", "Bearer "+who)
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, r)
	var out obj
	must(s.T, json.Unmarshal(w.Body.Bytes(), &out))
	if w.Code != status {
		s.Fatalf("%s %s as %s: got %d %s, want %d", method, path, who, w.Code, w.Body, status)
	}
	if strings.Contains(w.Body.String(), "hunter2") {
		s.Errorf("%s %s shows a secret", method, path)
	}
	return out
}

func component(name, role, d string, more obj) obj {
	c := obj{"name": name, "role": "COMPONENT_ROLE_" + role, "image": obj{"factory_repository_id": name, "digest": digest(d)},
		"resources": obj{"cores": 1, "memory_mib": 256}}
	for k, v := range more {
		c[k] = v
	}
	return c
}

func web(d, version string) obj {
	return component("web", "FRONT", d, obj{
		"ports": []obj{{"name": "http", "port": 8080, "protocol": "PORT_PROTOCOL_HTTP", "publishable": true},
			{"name": "metrics", "port": 9090, "protocol": "PORT_PROTOCOL_HTTP"}},
		"readiness":    obj{"port_name": "http", "path": "/ready"},
		"secret_files": []obj{{"filename": "tls.key", "ref_id": "sec_tls", "version": version, "uid": 1000, "gid": 1000}},
	})
}

func backend(name, d string) obj {
	return component(name, "BACKEND", d, obj{"ports": []obj{{"name": "http", "port": 8081, "protocol": "PORT_PROTOCOL_HTTP"}}})
}

func release(components ...obj) obj { return obj{"components": components} }

func createBody(key string, r obj) obj {
	return obj{"idempotency_key": key, "slug": "wiki", "display_name": "Wiki", "release": r}
}

// create asks for the installation wiki and returns its path.
func (s *service) create(r obj) string {
	s.Helper()
	return "prj_a/installations/" + s.api(202, "ann", "POST", "prj_a/installations", createBody("create", r))["installation_id"].(string)
}

func (s *service) rollout(path, key string, generation int, r obj) obj {
	s.Helper()
	return s.api(202, "ann", "POST", path+"/rollouts", obj{"idempotency_key": key, "expected_generation": generation, "release": r})
}

func (s *service) operation(op obj) obj {
	s.Helper()
	return s.api(200, "ann", "GET", "prj_a/installations/"+op["installation_id"].(string)+"/operations/"+op["operation_id"].(string), nil)
}

// settle reconciles until nothing changes any more, and returns the last error.
func (s *service) settle() (err error) {
	for range 8 {
		err = s.Pass(s.Context())
		if e := s.Maintain(s.Context()); err == nil {
			err = e
		}
		s.nexus.tick()
	}
	return err
}

func (s *service) deployed(r obj) string {
	s.Helper()
	path := s.create(r)
	must(s.T, s.settle())
	if i := s.api(200, "ann", "GET", path, nil); i["lifecycle_state"] != "INSTALLATION_LIFECYCLE_STATE_RUNNING" {
		s.Fatalf("it doesn't run: %v", i)
	}
	return path
}

func (s *service) expectPins(want map[string]string) {
	s.Helper()
	s.factory.mu.Lock()
	defer s.factory.mu.Unlock()
	got := map[string]string{}
	for name, p := range s.factory.pins {
		got[name] = p.digest
	}
	for name, d := range want {
		if got[name] != digest(d) {
			s.Errorf("pin %s is on %.12s, want %s", name, got[name], d)
		}
		delete(got, name)
	}
	if len(got) > 0 {
		s.Errorf("more pins than wanted: %v", got)
	}
}

// logs collects everything that is logged meanwhile.
func logs(t *testing.T) *bytes.Buffer {
	var out bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(before) })
	return &out
}
