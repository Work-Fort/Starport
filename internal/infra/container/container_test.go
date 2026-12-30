// SPDX-License-Identifier: Apache-2.0

package container

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/enginetest"
)

const secretValue = "hunter2-tls-key"

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// credentials is one credential, whatever its name.
type credentials string

func (c credentials) Credential(context.Context, string) (domain.Secret, error) {
	return domain.NewSecret([]byte(c)), nil
}

// host is an engine to test on. fake is nil for a real one.
type host struct {
	testing.TB
	*Client
	fake  *enginetest.Engine
	image string
	id    string // of the test, for its names
	cidr  string
}

var serial atomic.Int32

func newHost(t testing.TB, endpoint, image string) *host {
	t.Helper()
	c, err := New(Options{Engine: endpoint, RegistryCredential: "registry"}, credentials("puller:token"))
	must(t, err)
	n := serial.Add(1)
	return &host{TB: t, Client: c, image: image, id: fmt.Sprintf("t%d-%d", os.Getpid(), n), cidr: fmt.Sprintf("10.213.%d.0/24", n)}
}

func fakeHost(t testing.TB, podman bool) *host {
	t.Helper()
	fake := enginetest.New(t, podman)
	image := "registry.example/apps/web@sha256:" + strings.Repeat("a", 64)
	fake.Images[image] = true
	h := newHost(t, fake.Endpoint, image)
	h.fake = fake
	return h
}

// eachEngine runs test on a fake of Docker and one of Podman, and on the real ones whose
// sockets are there. CI has Docker. STARPORT_TEST_ENGINES can name others, with commas.
func eachEngine(t *testing.T, test func(h *host)) {
	t.Parallel()
	for name, podman := range map[string]bool{"fake docker": false, "fake podman": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(fakeHost(t, podman))
		})
	}
	t.Run("real", func(t *testing.T) {
		endpoints := strings.Split(os.Getenv("STARPORT_TEST_ENGINES"), ",")
		if endpoints[0] == "" {
			socket, err := socketOf("")
			if err != nil {
				t.Skip("there is no Docker or Podman here: ", err)
			}
			endpoints[0] = "unix://" + socket
		}
		for _, endpoint := range endpoints {
			t.Run(endpoint, func(t *testing.T) {
				h := newHost(t, endpoint, "")
				h.image = imported(t, h.engine, endpoint)
				t.Cleanup(h.removeAll)
				test(h)
			})
		}
	})
}

var (
	imports  sync.Mutex
	imageIDs = map[string]string{}
)

// imported builds testdata/app, and gives it to the engine as an image, without a registry.
func imported(t testing.TB, e *engine, endpoint string) string {
	t.Helper()
	imports.Lock()
	defer imports.Unlock()
	if imageIDs[endpoint] != "" {
		return imageIDs[endpoint]
	}
	program := filepath.Join(t.TempDir(), "app")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", program, "./testdata/app")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	content, err := os.ReadFile(program)
	must(t, err)
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	must(t, w.WriteHeader(&tar.Header{Name: "app", Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}))
	_, err = w.Write(content)
	must(t, err)
	must(t, w.Close())
	body, err := e.open(t.Context(), http.MethodPost, "/images/create", url.Values{"fromSrc": {"-"}, "repo": {"starport-test-app"}, "tag": {"latest"},
		"changes": {`ENTRYPOINT ["/app"]`}}, http.Header{"Content-Type": {"application/x-tar"}}, archive.Bytes())
	must(t, err)
	defer body.Close() //nolint:errcheck // only read from
	must(t, pulled(body))
	var found struct{ ID string }
	must(t, e.call(t.Context(), http.MethodGet, "/images/starport-test-app:latest/json", nil, nil, &found))
	if !strings.HasPrefix(found.ID, "sha256:") {
		found.ID = "sha256:" + found.ID
	}
	imageIDs[endpoint] = found.ID
	return found.ID
}

// removeAll removes what a test made on a real engine: all with its ID in the name.
func (h *host) removeAll() {
	ctx := context.Background()
	list, err := h.engine.containers(ctx)
	must(h, err)
	for _, m := range list {
		if slices.ContainsFunc(m.Names, func(n string) bool { return strings.Contains(n, h.id+"-") }) {
			_ = h.engine.call(ctx, http.MethodDelete, "/containers/"+m.ID, url.Values{"force": {"true"}, "v": {"true"}}, nil, nil)
		}
	}
	for _, unit := range []string{"web", "api"} {
		_ = h.engine.call(ctx, http.MethodDelete, "/volumes/"+volumeName(h.name(unit)), nil, nil, nil)
	}
	for _, n := range []string{edgeName(h.name("net")), h.name("net"), h.name("other")} {
		_ = h.engine.call(ctx, http.MethodDelete, "/networks/"+n, nil, nil, nil)
	}
}

func (h *host) name(what string) string { return h.id + "-" + what }

func (h *host) network() domain.Network {
	h.Helper()
	n, err := h.EnsureNetwork(h.Context(), domain.Network{Name: h.name("net"), CIDR: h.cidr})
	must(h, err)
	return n
}

// workload is a front component with a secret file, or a backend without.
func (h *host) workload(n domain.Network, component string) domain.Workload {
	c := domain.Component{Name: component, Role: domain.RoleBackend, Cores: 1, MemoryMiB: 64, DrainSec: 1, Env: map[string]string{"COLOR": "red"},
		Ports: []domain.Port{{Name: "http", Port: 8080, Protocol: domain.ProtocolHTTP}}}
	if component == "web" {
		c.Role, c.Ports[0].Publishable = domain.RoleFront, true
		c.Readiness = &domain.Readiness{Port: "http", Path: "/ready", IntervalSec: 1, TimeoutSec: 2, StartupTimeoutSec: 60}
		c.SecretFiles = []domain.SecretFile{{Filename: "tls.key", Ref: "sec_tls", Version: "v1", Mode: 0o440, UID: 1000, GID: 1001}, {Filename: "token", Ref: "sec_tls", Version: "v1"}}
	}
	return domain.Workload{Name: h.name(component), Key: "key-" + component, InstallationID: "spi_1", Generation: 1, Network: n, Image: h.image, Component: c}
}

func unitOf(w domain.Workload) domain.Unit {
	return domain.Unit{InstallationID: w.InstallationID, Generation: w.Generation, Component: w.Component.Name, Name: w.Name}
}

func files(w domain.Workload) (out []domain.ResolvedFile) {
	for _, f := range w.Component.SecretFiles {
		out = append(out, domain.ResolvedFile{SecretFile: f, Content: domain.NewSecret([]byte(secretValue))})
	}
	return out
}

func (h *host) create(w domain.Workload) domain.Resource {
	h.Helper()
	r, err := h.Create(h.Context(), w)
	must(h, err)
	return r
}

// until finds the unit until ok, which a real engine takes a while for.
func (h *host) until(w domain.Workload, what string, ok func(domain.Resource) bool) domain.Resource {
	h.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		r, err := h.Find(h.Context(), unitOf(w))
		must(h, err)
		if ok(r) {
			return r
		}
		if time.Now().After(deadline) {
			h.Fatalf("%s isn't %s: %+v", w.Name, what, r)
		}
	}
}

func healthy(r domain.Resource) bool { return r.Running && r.Health == domain.UnitHealthy }
func stopped(r domain.Resource) bool { return !r.Running && r.Health == domain.UnitStopped }

func (h *host) run(w domain.Workload) domain.Resource {
	h.Helper()
	h.create(w)
	must(h, h.Start(h.Context(), w.Name, files(w)))
	return h.until(w, "healthy", healthy)
}

// ask gets a path from the app through its published port.
func (h *host) ask(r domain.Resource, path string) string {
	h.Helper()
	at := r.Endpoints["http"]
	res, err := http.Get(fmt.Sprintf("http://%s:%d%s", at.Host, at.Port, path))
	must(h, err)
	defer res.Body.Close() //nolint:errcheck // only read from
	body, err := io.ReadAll(res.Body)
	must(h, err)
	return string(body)
}

func (h *host) expect(err, want error) {
	h.Helper()
	if !errors.Is(err, want) {
		h.Errorf("got %v, want %v", err, want)
	}
}

// foreign makes and starts a container that isn't Starport's, like one that Scope manages.
func (h *host) foreign(name, network string) string {
	h.Helper()
	c := createContainer{Image: h.image, Labels: map[string]string{"dev.workfort.local": "1", "dev.workfort.app": "wiki"}, HostConfig: hostConfig{NetworkMode: network}}
	c.HostConfig.RestartPolicy.Name = "no"
	id, err := h.engine.create(h.Context(), name, c)
	must(h, err)
	must(h, h.engine.call(h.Context(), http.MethodPost, "/containers/"+id+"/start", nil, nil, nil))
	return id
}

func TestPrivateNetworkRefusesForeignMembers(t *testing.T) {
	eachEngine(t, func(h *host) {
		ctx, n := h.Context(), h.network()
		if again := h.network(); again != n || n.ID == "" {
			h.Errorf("a repeated call returned %+v, not %+v", again, n)
		}
		web := h.workload(n, "web")
		h.create(web)
		must(h, h.CheckNetwork(ctx, n))
		for name, wrong := range map[string]domain.Network{"no ID": {Name: n.Name, CIDR: n.CIDR}, "another name": {ID: n.ID, Name: "x", CIDR: n.CIDR},
			"another block": {ID: n.ID, Name: n.Name, CIDR: "10.214.0.0/24"}, "another member": {ID: n.ID, Name: n.Name, CIDR: n.CIDR, Only: "key-api"}} {
			if err := h.CheckNetwork(ctx, wrong); !errors.Is(err, domain.ErrPermissionDenied) {
				h.Errorf("%s: got %v", name, err)
			}
		}
		for _, on := range []string{n.Name, edgeName(n.Name)} {
			id := h.foreign(h.name("foreign"), on)
			h.expect(h.CheckNetwork(ctx, n), domain.ErrPermissionDenied)
			_, err := h.EnsureNetwork(ctx, domain.Network{Name: n.Name, CIDR: n.CIDR})
			h.expect(err, domain.ErrPermissionDenied)
			// Also one that has stopped, since it can start at any time.
			must(h, h.engine.call(ctx, http.MethodPost, "/containers/"+id+"/stop", url.Values{"t": {"1"}}, nil, nil))
			h.expect(h.CheckNetwork(ctx, n), domain.ErrPermissionDenied)
			must(h, h.engine.remove(ctx, id))
			must(h, h.CheckNetwork(ctx, n))
		}
	})
}

// TestAnOpenNetworkIsNotTaken has one of the right name that isn't Starport's or is open.
func TestAnOpenNetworkIsNotTaken(t *testing.T) {
	eachEngine(t, func(h *host) {
		must(h, h.engine.call(h.Context(), http.MethodPost, "/networks/create", nil, map[string]any{"Name": h.name("net"), "Driver": "bridge",
			"Labels": networkLabels(h.name("net")), "IPAM": map[string]any{"Config": []any{map[string]string{"Subnet": h.cidr}}}}, nil))
		_, err := h.EnsureNetwork(h.Context(), domain.Network{Name: h.name("net"), CIDR: h.cidr})
		h.expect(err, domain.ErrPermissionDenied)
	})
}

func TestTheEdgeHasNoWayOut(t *testing.T) {
	eachEngine(t, func(h *host) {
		n := h.network()
		web := h.run(h.workload(n, "web"))
		edge, err := h.engine.network(h.Context(), edgeName(n.Name))
		must(h, err)
		must(h, checkEdge(edge, n.Name))
		if got := h.ask(web, "/dial?to=1.1.1.1:443"); got != "no" {
			h.Errorf("a front component reaches the internet: %s", got)
		}
		if at := web.Endpoints["http"]; at.Host != loopback || at.Protocol != domain.ProtocolHTTP || len(web.Endpoints) != 1 {
			h.Errorf("it publishes %v", web.Endpoints)
		}
		// A component that publishes nothing isn't on the edge, and is reached by its address.
		api := h.workload(n, "api")
		if r := h.run(api); r.Endpoints != nil {
			h.Errorf("a backend publishes %v", r.Endpoints)
		}
		found, err := h.engine.inspect(h.Context(), api.Name)
		must(h, err)
		if len(found.NetworkSettings.Networks) != 1 {
			h.Errorf("a backend is on %v", found.NetworkSettings.Networks)
		}
		if h.fake == nil {
			r := h.until(api, "healthy", healthy)
			if got := h.ask(web, "/dial?to="+net.JoinHostPort(r.IP, "8080")); got != "yes" {
				h.Error("components of one installation don't reach each other")
			}
		}
	})
}

func TestOnlyStarportsContainersAreTouched(t *testing.T) {
	eachEngine(t, func(h *host) {
		ctx, n := h.Context(), h.network()
		web := h.workload(n, "web")
		must(h, h.engine.call(ctx, http.MethodPost, "/networks/create", nil, map[string]any{"Name": h.name("other"), "Driver": "bridge"}, nil))
		id := h.foreign(web.Name, h.name("other")) // it even has the name of a unit
		_, err := h.Find(ctx, unitOf(web))
		h.expect(err, domain.ErrNotFound)
		_, err = h.Create(ctx, web)
		h.expect(err, domain.ErrConflict)
		h.expect(h.SetEnv(ctx, web.Name, map[string]string{"A": "b"}), domain.ErrNotFound)
		h.expect(h.Start(ctx, web.Name, nil), domain.ErrNotFound)
		h.expect(h.Stop(ctx, web.Name, 1), domain.ErrNotFound)
		must(h, h.Delete(ctx, web.Name)) // there is nothing of Starport's to delete
		found, err := h.engine.inspect(ctx, web.Name)
		must(h, err)
		if found.ID != id || !found.State.Running {
			h.Errorf("the other container was changed: %+v", found)
		}
		// A unit of another generation isn't it either.
		api := h.workload(n, "api")
		h.create(api)
		u := unitOf(api)
		u.Generation++
		_, err = h.Find(ctx, u)
		h.expect(err, domain.ErrNotFound)
	})
}

func TestSecretFilesAndEnv(t *testing.T) {
	eachEngine(t, func(h *host) {
		ctx, n := h.Context(), h.network()
		w := h.workload(n, "web")
		made := h.create(w)
		if made.Running || made.Health != domain.UnitStarting || made.NetworkID != n.ID || made.Image != h.image {
			h.Errorf("it was made as %+v", made)
		}
		if _, err := n.Host(made.IP); err != nil {
			h.Errorf("it has no address before it starts: %v", err)
		}
		must(h, h.SetEnv(ctx, w.Name, map[string]string{"STARPORT_HOST_API": "10.0.0.9"}))
		h.expect(h.Start(ctx, w.Name, nil), domain.ErrInvalid)
		must(h, h.Start(ctx, w.Name, files(w)))
		r := h.until(w, "healthy", healthy)
		if r.ID != made.ID || r.IP != made.IP || r.NetworkID != n.ID || r.Env["STARPORT_HOST_API"] != "10.0.0.9" || r.Env["COLOR"] != "red" {
			h.Errorf("it runs as %+v, and was made as %+v", r, made)
		}
		if got := h.ask(r, "/env?name=STARPORT_HOST_API") + h.ask(r, "/env?name=COLOR"); got != "10.0.0.9red" {
			h.Errorf("the variables are %q", got)
		}
		want := "tls.key 440 1000:1001 " + secretValue + "\ntoken 400 0:0 " + secretValue + "\nread-only"
		if got := h.ask(r, "/files"); got != want {
			h.Errorf("the files are\n%s\nwant\n%s", got, want)
		}
		// A change of its variables needs a stop, and keeps the rest.
		h.expect(h.SetEnv(ctx, w.Name, map[string]string{"STARPORT_HOST_API": "10.0.0.10"}), domain.ErrUnavailable)
		must(h, h.Stop(ctx, w.Name, 1))
		h.until(w, "stopped", stopped)
		must(h, h.SetEnv(ctx, w.Name, map[string]string{"STARPORT_HOST_API": "10.0.0.10"}))
		must(h, h.Start(ctx, w.Name, files(w)))
		r = h.until(w, "healthy", healthy)
		if got := h.ask(r, "/env?name=STARPORT_HOST_API") + h.ask(r, "/env?name=COLOR") + h.ask(r, "/files"); got != "10.0.0.10red"+want || r.IP != made.IP {
			h.Errorf("after the change it has %q and %s", got, r.IP)
		}
		found, err := h.engine.inspect(ctx, w.Name)
		must(h, err)
		if raw, err := json.Marshal(found); err != nil || bytes.Contains(raw, []byte(secretValue)) {
			h.Errorf("the engine shows the secret, or %v", err)
		}
		if h.fake != nil {
			h.fake.Lock()
			defer h.fake.Unlock()
			if sent := strings.Join(h.fake.Bodies, "\n"); strings.Contains(sent, "hunter2") || strings.Contains(sent, "docker.sock") || strings.Contains(sent, h.fake.Endpoint) {
				h.Error("a secret or the socket is in a request")
			}
		}
	})
}

func TestLifecycleIsIdempotent(t *testing.T) {
	eachEngine(t, func(h *host) {
		ctx, n := h.Context(), h.network()
		w := h.workload(n, "web")
		first := h.create(w)
		if second := h.create(w); second.ID != first.ID || second.IP != first.IP {
			h.Errorf("a repeated create returned %+v, not %+v", second, first)
		}
		other := w
		other.Key = "another"
		_, err := h.Create(ctx, other)
		h.expect(err, domain.ErrIdempotencyMismatch)
		api := h.create(h.workload(n, "api"))
		if api.IP == first.IP {
			h.Errorf("two components have the address %s", api.IP)
		}
		for range 2 {
			must(h, h.Start(ctx, w.Name, files(w)))
		}
		h.until(w, "healthy", healthy)
		h.expect(h.Delete(ctx, w.Name), domain.ErrUnavailable) // never one that runs

		// A restart by the engine keeps the address, the variables and the secrets.
		must(h, h.engine.call(ctx, http.MethodPost, "/containers/"+w.Name+"/restart", url.Values{"t": {"1"}}, nil, nil))
		r := h.until(w, "healthy", healthy)
		if got := h.ask(r, "/files"); !strings.Contains(got, secretValue) || r.IP != first.IP {
			h.Errorf("after a restart it has %q and %s", got, r.IP)
		}
		for range 2 {
			must(h, h.Stop(ctx, w.Name, 1))
			h.until(w, "stopped", stopped)
		}
		must(h, h.Start(ctx, w.Name, files(w)))
		h.until(w, "healthy", healthy)
		must(h, h.Stop(ctx, w.Name, 1))
		h.until(w, "stopped", stopped)

		for range 2 {
			must(h, h.Delete(ctx, w.Name))
		}
		_, err = h.Find(ctx, unitOf(w))
		h.expect(err, domain.ErrNotFound)
		h.expect(h.engine.call(ctx, http.MethodGet, "/volumes/"+volumeName(w.Name), nil, nil, nil), domain.ErrNotFound)
		must(h, h.CheckNetwork(ctx, n)) // the other component still is on it
		must(h, h.Delete(ctx, api.ID))
		for _, name := range []string{n.Name, edgeName(n.Name)} {
			_, err = h.engine.network(ctx, name)
			h.expect(err, domain.ErrNotFound)
		}
	})
}

// TestCutOff has each single request fail that changes something, with and without
// effect. Whoever tries again must reach the same state, and leave nothing behind.
func TestCutOff(t *testing.T) {
	t.Parallel()
	for _, podman := range []bool{false, true} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("podman=%t,lost=%t", podman, lost), func(t *testing.T) {
				t.Parallel()
				for cut := 1; ; cut++ {
					h := fakeHost(t, podman)
					h.fake.CutOff, h.fake.Lost = cut, lost
					w := h.workload(domain.Network{}, "web")
					again := func(do func() error) {
						t.Helper()
						if err := do(); err != nil {
							if err := do(); err != nil {
								t.Fatalf("cut %d: the second try failed too: %v", cut, err)
							}
						}
					}
					again(func() (err error) {
						w.Network, err = h.EnsureNetwork(t.Context(), domain.Network{Name: h.name("net"), CIDR: h.cidr})
						return err
					})
					again(func() error { _, err := h.Create(t.Context(), w); return err })
					// What repeats these looks first, as the reconciler does.
					found := func(do func() error) func() error {
						return func() error {
							if _, err := h.Find(t.Context(), unitOf(w)); err != nil {
								return err
							}
							return do()
						}
					}
					again(found(func() error { return h.SetEnv(t.Context(), w.Name, map[string]string{"STARPORT_HOST_API": "10.0.0.9"}) }))
					again(found(func() error { return h.Start(t.Context(), w.Name, files(w)) }))
					r := h.until(w, "healthy", healthy)
					if got := h.ask(r, "/env?name=STARPORT_HOST_API") + h.ask(r, "/env?name=COLOR"); got != "10.0.0.9red" {
						t.Errorf("cut %d: the variables are %q", cut, got)
					}
					if got := h.ask(r, "/files"); strings.Count(got, secretValue) != 2 {
						t.Errorf("cut %d: the files are %q", cut, got)
					}
					again(func() error { return h.Stop(t.Context(), w.Name, 1) })
					h.until(w, "stopped", stopped)
					again(func() error { return h.Delete(t.Context(), w.Name) })
					_, err := h.Find(t.Context(), unitOf(w))
					h.expect(err, domain.ErrNotFound)
					h.fake.Lock()
					if len(h.fake.Containers)+len(h.fake.Volumes) > 0 {
						t.Errorf("cut %d: %d containers and %d volumes are left", cut, len(h.fake.Containers), len(h.fake.Volumes))
					}
					done := h.fake.CutOff > 0
					h.fake.Unlock()
					if done {
						if cut < 15 {
							t.Errorf("there were only %d changes", cut)
						}
						return
					}
				}
			})
		}
	}
}

func TestContainersGetNothingOfTheHost(t *testing.T) {
	t.Parallel()
	h := fakeHost(t, false)
	w := h.workload(h.network(), "web")
	h.run(w)
	h.fake.Lock()
	defer h.fake.Unlock()
	c := h.fake.Named(w.Name).Request.HostConfig
	if len(c.Binds) > 0 || c.Privileged || len(c.Mounts) != 1 || c.Mounts[0].Type != "volume" || !c.Mounts[0].ReadOnly ||
		!slices.Contains(c.SecurityOpt, "no-new-privileges") || c.NanoCpus != 1e9 || c.Memory != 64<<20 || c.RestartPolicy.Name != "unless-stopped" {
		t.Errorf("it was made with %+v", c)
	}
	for port, on := range c.PortBindings {
		if len(on) != 1 || on[0].HostIP != loopback || port != "8080/tcp" {
			t.Errorf("port %s is published on %v", port, on)
		}
	}
}

func TestReadiness(t *testing.T) {
	t.Parallel()
	h := fakeHost(t, false)
	h.fake.Unready = true
	w := h.workload(h.network(), "web")
	w.Component.Readiness.StartupTimeoutSec = 1
	h.create(w)
	must(t, h.Start(t.Context(), w.Name, files(w)))
	if r, err := h.Find(t.Context(), unitOf(w)); err != nil || r.Health != domain.UnitStarting {
		t.Errorf("got %+v, %v", r, err)
	}
	h.until(w, "unhealthy", func(r domain.Resource) bool { return r.Running && r.Health == domain.UnitUnhealthy })
	h.fake.Lock()
	h.fake.Unready = false
	h.fake.Unlock()
	h.until(w, "healthy", healthy)
}

// TestReadinessPortOfABackend is only published if the host can't reach the container.
func TestReadinessPortOfABackend(t *testing.T) {
	t.Parallel()
	w := fakeHost(t, false).workload(domain.Network{}, "web")
	w.Component.Role, w.Component.Ports[0].Publishable = domain.RoleBackend, false
	if s := newSpec(w, facts{direct: true}); len(s.Published) != 0 || s.ProbePort != 8080 {
		t.Errorf("got %+v", s)
	}
	if s := newSpec(w, facts{}); len(s.Published) != 1 || len(s.Endpoints) != 0 {
		t.Errorf("got %+v", s)
	}
}

// TestSlowWorkGoesOn has a pull and a stop take longer than a call waits.
func TestSlowWorkGoesOn(t *testing.T) {
	t.Parallel()
	h := fakeHost(t, false)
	h.jobs.patience = 20 * time.Millisecond
	w := h.workload(h.network(), "web")
	pulling, stopping := make(chan struct{}), make(chan struct{})
	h.fake.Lock()
	clear(h.fake.Images)
	h.fake.Pulling, h.fake.Stopping = pulling, stopping
	h.fake.Unlock()
	for range 2 {
		_, err := h.Create(t.Context(), w)
		h.expect(err, domain.ErrNotReady)
	}
	close(pulling)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := h.Create(t.Context(), w); err == nil {
			break
		} else if !errors.Is(err, domain.ErrNotReady) || time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	h.fake.Lock()
	raw, err := base64.URLEncoding.DecodeString(h.fake.Auth)
	h.fake.Unlock()
	if want := `{"password":"token","serveraddress":"registry.example","username":"puller"}`; err != nil || string(raw) != want {
		t.Errorf("it pulled with %s, %v", raw, err)
	}
	must(t, h.Start(t.Context(), w.Name, files(w)))
	for range 2 {
		must(t, h.Stop(t.Context(), w.Name, 1))
	}
	if r, err := h.Find(t.Context(), unitOf(w)); err != nil || !r.Draining || r.Health != domain.UnitDraining {
		t.Errorf("got %+v, %v", r, err)
	}
	h.expect(h.Start(t.Context(), w.Name, files(w)), domain.ErrUnavailable)
	close(stopping)
	h.until(w, "stopped", stopped)
	h.fake.Lock()
	defer h.fake.Unlock()
	stops := slices.DeleteFunc(h.fake.Changes, func(c string) bool { return !strings.HasSuffix(c, "/stop") })
	if len(stops) != 1 {
		t.Errorf("it was told to stop %d times", len(stops))
	}
}

func TestAFailedPullIsTriedAgain(t *testing.T) {
	t.Parallel()
	h := fakeHost(t, true)
	w := h.workload(h.network(), "web")
	h.fake.Lock()
	clear(h.fake.Images)
	h.fake.PullError = "unauthorized"
	h.fake.Unlock()
	_, err := h.Create(t.Context(), w)
	if h.expect(err, domain.ErrUnavailable); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Errorf("got %v", err)
	}
	h.fake.Lock()
	h.fake.PullError = ""
	h.fake.Unlock()
	h.create(w)
	w.Image = "registry.example/apps/web:latest"
	_, err = h.Create(t.Context(), w)
	h.expect(err, domain.ErrInvalid)
}

func TestUnsupportedCapabilitiesAreRefused(t *testing.T) {
	t.Parallel()
	must(t, CheckRelease(domain.Release{Components: []domain.Component{{Name: "web"}}}))
	for field, r := range map[string]domain.Release{"release.database": {Database: &domain.DatabaseSpec{}}, "release.pre_switch_job": {Migration: &domain.JobSpec{}},
		"release.ingress": {Ingress: []domain.IngressIntent{{}}}} {
		var wrong *domain.FieldError
		if err := CheckRelease(r); !errors.As(err, &wrong) || wrong.Field != field || !errors.Is(err, domain.ErrInvalid) || !strings.Contains(err.Error(), "only Nexus") {
			t.Errorf("%s: got %v", field, err)
		}
	}
	ctx := t.Context()
	var databases domain.DatabaseRuntime = Databases{}
	var drives domain.CredentialDrives = CredentialDrives{}
	var jobs domain.JobRuntime = Jobs{}
	_, drive := databases.CreateDrive(ctx, domain.Drive{})
	_, running := databases.Running(ctx, domain.Instance{})
	_, at := databases.Host(ctx, domain.Instance{})
	_, snapshot := databases.Snapshot(ctx, "", "")
	_, restore := databases.Restore(ctx, "", "", domain.Drive{})
	_, observe := jobs.Observe(ctx, "")
	_, profiles := drives.IssuerProfiles(ctx, "")
	_, make := drives.CreateCredentialDrive(ctx, domain.UpstreamEnrollment{})
	_, enroll := drives.EnrollCredential(ctx, domain.UpstreamEnrollment{}, domain.Secret{})
	_, credential := drives.Credential(ctx, domain.UpstreamEnrollment{})
	for i, err := range []error{drive, running, at, snapshot, restore, observe, profiles, make, enroll, credential,
		databases.StartInstance(ctx, domain.Instance{}, domain.Secret{}), databases.Check(ctx, domain.Instance{}), databases.Fence(ctx, "", 0, ""),
		databases.DeleteSnapshot(ctx, ""), jobs.Start(ctx, domain.JobRun{}, domain.JobStart{}), jobs.Stop(ctx, ""),
		drives.AttachCredential(ctx, domain.UpstreamEnrollment{}), drives.DiscardCredential(ctx, domain.UpstreamEnrollment{})} {
		if !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%d: got %v", i, err)
		}
	}
}

func TestSocketOf(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///run/other.sock")
	if got, err := socketOf(""); got != "/run/other.sock" || err != nil {
		t.Errorf("got %q, %v", got, err)
	}
	if got, err := socketOf("unix:///run/engine.sock"); got != "/run/engine.sock" || err != nil {
		t.Errorf("got %q, %v", got, err)
	}
	for _, bad := range []string{"tcp://10.0.0.1:2375", "/run/engine.sock", "unix://engine.sock"} {
		if _, err := socketOf(bad); err == nil {
			t.Errorf("took %s", bad)
		}
	}
}
