// SPDX-License-Identifier: Apache-2.0

// Package enginetest has an engine in memory that answers like Docker or Podman, also
// where the two differ. Only tests import it.
package enginetest

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// SecretsPath is where the app in the containers looks for its files.
const SecretsPath = "/run/nexus/secrets"

type obj = map[string]any

// Container is one in the engine.
type Container struct {
	ID, Name  string
	Request   Request
	State     string // created, running or exited
	StartedAt time.Time
	Networks  map[string]string // the fixed address on each, by name
	Restarts  int
	servers   map[string]*httptest.Server // by port, such as 8080/tcp
}

// Request is what a container was made from.
type Request struct {
	Image        string
	Env          []string
	Labels       map[string]string
	ExposedPorts map[string]struct{}
	HostConfig   struct {
		NetworkMode   string
		Mounts        []Mount
		Binds         []string
		Privileged    bool
		PortBindings  map[string][]struct{ HostIP, HostPort string }
		RestartPolicy struct{ Name string }
		SecurityOpt   []string
		NanoCpus      int64
		Memory        int64
	}
	NetworkingConfig struct {
		EndpointsConfig map[string]struct{ IPAMConfig struct{ IPv4Address string } }
	}
}

// Mount is a mount of a container.
type Mount struct {
	Type, Source, Target string
	ReadOnly             bool
}

// Network is one in the engine.
type Network struct {
	ID, Name, Subnet string
	Internal         bool
	Labels, Options  map[string]string
}

// Volume is one in the engine. Files has mode, owner and content by name.
type Volume struct {
	Labels map[string]string
	Files  map[string]string
}

// Engine is the fake. Lock it to look at its fields.
type Engine struct {
	sync.Mutex
	t      testing.TB
	Podman bool
	// Endpoint is unix:// and the path of its socket.
	Endpoint   string
	Containers map[string]*Container // by ID
	Networks   map[string]*Network   // by name
	Volumes    map[string]*Volume
	Images     map[string]bool
	// Auth is the X-Registry-Auth of the last pull. A pull waits for Pulling, if there is
	// one, and fails with PullError.
	Auth, PullError string
	Pulling         chan struct{}
	// Stopping holds up each stop, if there is one.
	Stopping chan struct{}
	// Unready has the app answer 503 to readiness checks.
	Unready bool
	// Changes has each request that changes something, and Bodies what was sent but for
	// archives.
	Changes, Bodies []string
	// CutOff is how many changes are left until one is answered with an error. Without
	// Lost that one isn't made, and with it, it is.
	CutOff int
	Lost   bool
	serial int
}

// New starts an Engine.
func New(t testing.TB, podman bool) *Engine {
	t.Helper()
	dir, err := os.MkdirTemp("", "engine") // the path of a socket has to be short
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{t: t, Podman: podman, Endpoint: "unix://" + socket, Containers: map[string]*Container{}, Networks: map[string]*Network{},
		Volumes: map[string]*Volume{}, Images: map[string]bool{}}
	server := &httptest.Server{Listener: l, Config: &http.Server{Handler: e.handler(), ReadHeaderTimeout: time.Minute}}
	server.Start()
	t.Cleanup(func() {
		server.Close()
		e.Lock()
		defer e.Unlock()
		for _, c := range e.Containers {
			c.halt()
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return e
}

type failure struct {
	status  int
	message string
}

func fail(status int, format string, args ...any) error {
	return &failure{status, fmt.Sprintf(format, args...)}
}

func (f *failure) Error() string { return f.message }

func (e *Engine) handler() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, do func(r *http.Request, body []byte) (int, any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			e.Lock()
			defer e.Unlock()
			lost := false
			if r.Method != http.MethodGet {
				e.Changes = append(e.Changes, r.Method+" "+r.URL.Path)
				if r.Method != http.MethodPut {
					e.Bodies = append(e.Bodies, r.URL.String()+" "+string(body))
				}
				if e.CutOff > 0 {
					if e.CutOff--; e.CutOff == 0 {
						if lost = e.Lost; !lost {
							http.Error(w, `{"message": "cut off"}`, http.StatusInternalServerError)
							return
						}
					}
				}
			}
			status, out, err := do(r, body)
			if lost {
				status, out, err = 0, nil, fail(http.StatusInternalServerError, "the answer is lost")
			}
			var f *failure
			if errors.As(err, &f) {
				status, out = f.status, obj{"message": f.message}
			}
			w.WriteHeader(status)
			if status != http.StatusNoContent && status != http.StatusNotModified {
				_ = json.NewEncoder(w).Encode(out)
			}
		})
	}
	handle("GET /version", func(*http.Request, []byte) (int, any, error) {
		name := "Engine"
		if e.Podman {
			name = "Podman Engine"
		}
		return 200, obj{"Components": []obj{{"Name": name}}}, nil
	})
	handle("GET /info", func(*http.Request, []byte) (int, any, error) {
		options := []string{"name=seccomp,profile=builtin"}
		if e.Podman {
			options = append(options, "name=rootless")
		}
		return 200, obj{"OSType": "linux", "SecurityOptions": options}, nil
	})
	handle("GET /images/{ref...}", func(r *http.Request, _ []byte) (int, any, error) {
		ref := strings.TrimSuffix(r.PathValue("ref"), "/json")
		if !e.Images[ref] {
			return 0, nil, fail(404, "no such image: %s", ref)
		}
		return 200, obj{"Id": "sha256:0"}, nil
	})
	handle("POST /images/create", e.pull)
	handle("POST /containers/create", e.create)
	handle("GET /containers/json", e.list)
	handle("GET /containers/{id}/json", e.inspect)
	handle("DELETE /containers/{id}", func(r *http.Request, _ []byte) (int, any, error) {
		c, err := e.container(r)
		if err != nil {
			return 0, nil, err
		}
		if c.State == "running" && r.URL.Query().Get("force") != "true" {
			return 0, nil, fail(409, "container %s is running", c.Name)
		}
		c.halt()
		delete(e.Containers, c.ID)
		return 204, nil, nil
	})
	handle("POST /containers/{id}/rename", func(r *http.Request, _ []byte) (int, any, error) {
		c, err := e.container(r)
		if err != nil {
			return 0, nil, err
		}
		name := r.URL.Query().Get("name")
		if e.Named(name) != nil {
			return 0, nil, fail(409, "the name %s is in use", name)
		}
		c.Name = name
		return 204, nil, nil
	})
	handle("POST /containers/{id}/start", func(r *http.Request, _ []byte) (int, any, error) {
		c, err := e.container(r)
		if err != nil {
			return 0, nil, err
		}
		if c.State == "running" {
			return 304, nil, nil
		}
		return 204, nil, e.start(c)
	})
	handle("POST /containers/{id}/restart", func(r *http.Request, _ []byte) (int, any, error) {
		c, err := e.container(r)
		if err != nil {
			return 0, nil, err
		}
		c.halt()
		c.Restarts++
		return 204, nil, e.start(c)
	})
	handle("POST /containers/{id}/stop", func(r *http.Request, _ []byte) (int, any, error) {
		c, err := e.container(r)
		if err != nil {
			return 0, nil, err
		}
		if c.State != "running" {
			return 304, nil, nil
		}
		if wait := e.Stopping; wait != nil {
			e.Unlock()
			<-wait
			e.Lock()
		}
		c.halt()
		return 204, nil, nil
	})
	handle("PUT /containers/{id}/archive", e.upload)
	handle("POST /networks/create", func(_ *http.Request, body []byte) (int, any, error) { return e.makeNetwork(body, !e.Podman) })
	if e.Podman {
		handle("POST /v4.0.0/libpod/networks/create", func(_ *http.Request, body []byte) (int, any, error) { return e.makeNetwork(body, true) })
	}
	handle("GET /networks/{id}", e.network)
	handle("DELETE /networks/{id}", func(r *http.Request, _ []byte) (int, any, error) {
		n := e.networkCalled(r.PathValue("id"))
		if n == nil {
			return 0, nil, fail(404, "no such network")
		}
		for _, c := range e.Containers {
			if _, on := c.Networks[n.Name]; on && (e.Podman || c.State == "running") {
				return 0, nil, fail(403, "network %s has active endpoints", n.Name)
			}
		}
		delete(e.Networks, n.Name)
		return 204, nil, nil
	})
	handle("POST /networks/{id}/connect", func(r *http.Request, body []byte) (int, any, error) {
		n := e.networkCalled(r.PathValue("id"))
		var in struct{ Container string }
		_ = json.Unmarshal(body, &in)
		c := e.Containers[in.Container]
		if c == nil {
			c = e.Named(in.Container)
		}
		if n == nil || c == nil {
			return 0, nil, fail(404, "no such network or container")
		}
		c.Networks[n.Name] = ""
		return 200, nil, nil
	})
	handle("POST /volumes/create", func(_ *http.Request, body []byte) (int, any, error) {
		var in struct {
			Name   string
			Labels map[string]string
		}
		_ = json.Unmarshal(body, &in)
		if e.Volumes[in.Name] == nil {
			e.Volumes[in.Name] = &Volume{Labels: in.Labels, Files: map[string]string{}}
		}
		return 201, obj{"Name": in.Name}, nil
	})
	handle("GET /volumes/{name}", func(r *http.Request, _ []byte) (int, any, error) {
		name, v := e.volume(r.PathValue("name"))
		if v == nil {
			return 0, nil, fail(404, "no such volume")
		}
		return 200, obj{"Name": name, "Labels": v.Labels}, nil
	})
	handle("DELETE /volumes/{name}", func(r *http.Request, _ []byte) (int, any, error) {
		name, v := e.volume(r.PathValue("name"))
		if v == nil {
			return 0, nil, fail(404, "no such volume")
		}
		for _, c := range e.Containers {
			if slices.ContainsFunc(c.Request.HostConfig.Mounts, func(m Mount) bool { return m.Source == name }) {
				return 0, nil, fail(409, "volume %s is in use by %s", name, c.Name)
			}
		}
		delete(e.Volumes, name)
		return 204, nil, nil
	})
	return mux
}

// volume returns the one called name. Podman also takes the start of a name.
func (e *Engine) volume(name string) (string, *Volume) {
	if v := e.Volumes[name]; v != nil || !e.Podman {
		return name, v
	}
	for full, v := range e.Volumes {
		if strings.HasPrefix(full, name) {
			return full, v
		}
	}
	return "", nil
}

// Named returns the container with exactly that name, or nil.
func (e *Engine) Named(name string) *Container {
	for _, c := range e.Containers {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func (e *Engine) container(r *http.Request) (*Container, error) {
	ref := r.PathValue("id")
	if c := e.Named(ref); c != nil {
		return c, nil
	}
	for id, c := range e.Containers {
		if strings.HasPrefix(id, ref) {
			return c, nil
		}
	}
	return nil, fail(404, "no such container: %s", ref)
}

func (e *Engine) networkCalled(ref string) *Network {
	if n := e.Networks[ref]; n != nil {
		return n
	}
	for _, n := range e.Networks {
		if strings.HasPrefix(n.ID, ref) {
			return n
		}
	}
	return nil
}

func (e *Engine) id(name string) string {
	e.serial++
	if e.Podman && name != "" { // its networks have the same ID each time
		e.serial--
		sum := sha256.Sum256([]byte(name))
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256([]byte(strconv.Itoa(e.serial)))
	return hex.EncodeToString(sum[:])
}

func (e *Engine) pull(r *http.Request, _ []byte) (int, any, error) {
	if wait := e.Pulling; wait != nil {
		e.Unlock()
		<-wait
		e.Lock()
	}
	e.Auth = r.Header.Get("X-Registry-Auth")
	if e.PullError != "" {
		return 200, obj{"error": e.PullError}, nil
	}
	e.Images[r.URL.Query().Get("fromImage")] = true
	return 200, obj{"status": "done"}, nil
}

func (e *Engine) create(r *http.Request, body []byte) (int, any, error) {
	name := r.URL.Query().Get("name")
	c := &Container{Name: name, State: "created", Networks: map[string]string{}, servers: map[string]*httptest.Server{}}
	if err := json.Unmarshal(body, &c.Request); err != nil {
		return 0, nil, fail(400, "%v", err)
	}
	if e.Named(name) != nil {
		return 0, nil, fail(409, "the name %s is in use", name)
	}
	if !e.Images[c.Request.Image] {
		return 0, nil, fail(404, "no such image: %s", c.Request.Image)
	}
	if mode := c.Request.HostConfig.NetworkMode; mode != "none" && mode != "" {
		if e.Networks[mode] == nil {
			return 0, nil, fail(404, "no such network: %s", mode)
		}
		c.Networks[mode] = c.Request.NetworkingConfig.EndpointsConfig[mode].IPAMConfig.IPv4Address
	}
	c.ID = e.id("")
	e.Containers[c.ID] = c
	return 201, obj{"Id": c.ID}, nil
}

func (e *Engine) networksOf(c *Container) obj {
	networks := obj{}
	for name, ip := range c.Networks {
		at := obj{"NetworkID": "", "IPAddress": ""}
		if n := e.Networks[name]; c.State == "running" && n != nil {
			at = obj{"NetworkID": n.ID, "IPAddress": ip}
		}
		if e.Podman {
			at["NetworkID"] = name
		}
		networks[name] = at
	}
	return networks
}

func (e *Engine) list(r *http.Request, _ []byte) (int, any, error) {
	out := []obj{}
	for _, c := range e.Containers {
		if c.State == "running" || r.URL.Query().Get("all") == "true" {
			out = append(out, obj{"Id": c.ID, "Names": []string{"/" + c.Name}, "Labels": c.Request.Labels, "NetworkSettings": obj{"Networks": e.networksOf(c)}})
		}
	}
	return 200, out, nil
}

func (e *Engine) inspect(r *http.Request, _ []byte) (int, any, error) {
	c, err := e.container(r)
	if err != nil {
		return 0, nil, err
	}
	ports := obj{}
	for port, s := range c.servers {
		host, number, _ := net.SplitHostPort(s.Listener.Addr().String())
		ports[port] = []obj{{"HostIp": host, "HostPort": number}}
	}
	return 200, obj{"Id": c.ID, "Name": "/" + c.Name, "RestartCount": c.Restarts,
		"State":           obj{"Status": c.State, "Running": c.State == "running", "StartedAt": c.StartedAt},
		"Config":          obj{"Env": append([]string{"PATH=/bin"}, c.Request.Env...), "Labels": c.Request.Labels},
		"NetworkSettings": obj{"Networks": e.networksOf(c), "Ports": ports}}, nil
}

func (e *Engine) makeNetwork(body []byte, takesOptions bool) (int, any, error) {
	var in struct {
		Name     string
		Internal bool
		IPAM     struct{ Config []struct{ Subnet string } }
		Labels   map[string]string
		Options  map[string]string
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return 0, nil, fail(400, "%v", err)
	}
	if e.Networks[in.Name] != nil {
		return 0, nil, fail(409, "network %s exists", in.Name)
	}
	n := &Network{ID: e.id(in.Name), Name: in.Name, Subnet: fmt.Sprintf("172.20.%d.0/24", len(e.Networks)), Internal: in.Internal, Labels: in.Labels}
	if takesOptions {
		n.Options = maps.Clone(in.Options)
	}
	if len(in.IPAM.Config) > 0 {
		n.Subnet = in.IPAM.Config[0].Subnet
	}
	e.Networks[n.Name] = n
	return 201, obj{"Id": n.ID}, nil
}

func (e *Engine) network(r *http.Request, _ []byte) (int, any, error) {
	n := e.networkCalled(r.PathValue("id"))
	if n == nil {
		return 0, nil, fail(404, "no such network")
	}
	on := obj{}
	for _, c := range e.Containers {
		if _, ok := c.Networks[n.Name]; ok && c.State == "running" {
			on[c.ID] = obj{"Name": c.Name}
		}
	}
	return 200, obj{"Id": n.ID, "Name": n.Name, "Driver": "bridge", "Internal": n.Internal, "Labels": n.Labels, "Options": n.Options,
		"IPAM": obj{"Config": []obj{{"Subnet": n.Subnet}}}, "Containers": on}, nil
}

func (e *Engine) upload(r *http.Request, body []byte) (int, any, error) {
	c, err := e.container(r)
	if err != nil {
		return 0, nil, err
	}
	i := slices.IndexFunc(c.Request.HostConfig.Mounts, func(m Mount) bool { return m.Target == r.URL.Query().Get("path") })
	if i < 0 {
		return 0, nil, fail(404, "no such directory")
	}
	m := c.Request.HostConfig.Mounts[i]
	if m.ReadOnly {
		return 0, nil, fail(400, "mounted volume is marked read-only")
	}
	for in := tar.NewReader(bytes.NewReader(body)); ; {
		h, err := in.Next()
		if errors.Is(err, io.EOF) {
			return 200, nil, nil
		}
		if err != nil {
			return 0, nil, fail(400, "%v", err)
		}
		content, _ := io.ReadAll(in)
		e.Volumes[m.Source].Files[h.Name] = fmt.Sprintf("%o %d:%d %s", h.Mode, h.Uid, h.Gid, content)
	}
}

func (e *Engine) start(c *Container) error {
	for name, ip := range c.Networks {
		n := e.Networks[name]
		if n == nil {
			return fail(404, "network %s not found", name)
		}
		if block, err := netip.ParsePrefix(n.Subnet); ip != "" && (err != nil || !block.Contains(netip.MustParseAddr(ip))) {
			return fail(400, "%s isn't on %s", ip, n.Subnet)
		}
		for _, o := range e.Containers {
			if o != c && o.State == "running" && ip != "" && o.Networks[name] == ip {
				return fail(500, "address already in use")
			}
		}
	}
	// Like the real ones, it publishes nothing of a container that only is on closed networks.
	open := slices.ContainsFunc(slices.Collect(maps.Keys(c.Networks)), func(name string) bool { return !e.Networks[name].Internal })
	c.State, c.StartedAt = "running", time.Now()
	for port := range c.Request.HostConfig.PortBindings {
		if open {
			c.servers[port] = httptest.NewServer(e.app(c))
		}
	}
	return nil
}

func (c *Container) halt() {
	for port, s := range c.servers {
		s.CloseClientConnections()
		_ = s.Listener.Close()
		delete(c.servers, port)
	}
	if c.State == "running" {
		c.State = "exited"
	}
}

// app answers like testdata/app of the container adapter.
func (e *Engine) app(c *Container) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/ready", func(w http.ResponseWriter, _ *http.Request) {
		e.Lock()
		defer e.Unlock()
		if e.Unready {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	mux.HandleFunc("/env", func(w http.ResponseWriter, r *http.Request) {
		for _, item := range c.Request.Env {
			if k, v, _ := strings.Cut(item, "="); k == r.URL.Query().Get("name") {
				_, _ = io.WriteString(w, v)
			}
		}
	})
	mux.HandleFunc("/files", func(w http.ResponseWriter, _ *http.Request) {
		e.Lock()
		defer e.Unlock()
		for _, m := range c.Request.HostConfig.Mounts {
			if m.Target != SecretsPath {
				continue
			}
			files := e.Volumes[m.Source].Files
			for _, name := range slices.Sorted(maps.Keys(files)) {
				_, _ = fmt.Fprintf(w, "%s %s\n", name, files[name])
			}
			if m.ReadOnly {
				_, _ = io.WriteString(w, "read-only")
			}
		}
	})
	mux.HandleFunc("/dial", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "no") })
	return mux
}
