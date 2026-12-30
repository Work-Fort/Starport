// SPDX-License-Identifier: Apache-2.0

// Package container runs components as containers of a local Docker or Podman, for
// hosts without Nexus. It only ever changes what has Starport's labels.
//
// A container can't be changed once it is made, and has no address before it starts. So
// Starport gives each a fixed address, and makes it anew, under the same name, when its
// variables change. The name is the ID of the resource for that reason.
package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	labelManaged      = "starport.managed"
	labelInstallation = "starport.installation"
	labelGeneration   = "starport.generation"
	labelComponent    = "starport.component"
	labelNetwork      = "starport.network"
	labelKey          = "starport.key"
	// labelSpec has what the container is made from, but for its variables.
	labelSpec = "starport.spec"

	// Containers that are only there during a change have the name of their unit with one
	// of these. No unit has such a name.
	nextSuffix  = ".next"
	filesSuffix = ".files"

	// node is where all of them run.
	node = "local"
	// loopback is the only address of the host that ports are published on.
	loopback = "127.0.0.1"
)

// Options says which engine to use.
type Options struct {
	// Engine is unix:// and the path of its socket. Without it one is looked for.
	Engine string
	// RegistryCredential names the credential that the engine pulls with:
	// <user>:<password>. Without it the engine pulls as nobody.
	RegistryCredential string
}

// Client implements domain.Compute.
type Client struct {
	engine      *engine
	credentials domain.CredentialSource
	registry    string
	probes      *http.Client
	jobs        jobs
	// changes is held while containers or networks are changed.
	changes sync.Mutex
}

var _ domain.Compute = (*Client)(nil)

// New returns a Client. It fails if there is no engine to be found.
func New(o Options, credentials domain.CredentialSource) (*Client, error) {
	socket, err := socketOf(o.Engine)
	if err != nil {
		return nil, err
	}
	return &Client{engine: newEngine(socket), credentials: credentials, registry: o.RegistryCredential, probes: newProbes(), jobs: jobs{patience: patience}}, nil
}

// spec is what a container is made from. It is kept in a label.
type spec struct {
	Name         string                `json:"name"`
	Key          string                `json:"key"`
	Installation domain.InstallationID `json:"installation"`
	Generation   int64                 `json:"generation"`
	Component    string                `json:"component"`
	Image        string                `json:"image"`
	Network      string                `json:"network"`
	NetworkID    string                `json:"network_id"`
	IP           string                `json:"ip"`
	// Published are the ports that this host reaches, on its loopback address.
	Published []domain.Port     `json:"published,omitempty"`
	Endpoints []string          `json:"endpoints,omitempty"` // the names of those that apps publish
	Readiness *domain.Readiness `json:"readiness,omitempty"`
	ProbePort int32             `json:"probe_port,omitempty"`
	Cores     int32             `json:"cores"`
	MemoryMiB int32             `json:"memory_mib"`
	Files     []string          `json:"files,omitempty"`
}

// specOf returns the spec in labels, or false if they aren't Starport's.
func specOf(labels map[string]string) (spec, bool) {
	var s spec
	ok := labels[labelManaged] != "" && json.Unmarshal([]byte(labels[labelSpec]), &s) == nil && s.Name != ""
	return s, ok
}

func (s spec) labels() (map[string]string, error) {
	document, err := json.Marshal(s)
	return map[string]string{labelManaged: "true", labelInstallation: string(s.Installation), labelGeneration: strconv.FormatInt(s.Generation, 10),
		labelComponent: s.Component, labelNetwork: s.Network, labelKey: s.Key, labelSpec: string(document)}, err
}

func newSpec(w domain.Workload, f facts) spec {
	c := w.Component
	s := spec{Name: w.Name, Key: w.Key, Installation: w.InstallationID, Generation: w.Generation, Component: c.Name, Image: w.Image,
		Network: w.Network.Name, NetworkID: w.Network.ID, Readiness: c.Readiness, Cores: c.Cores, MemoryMiB: c.MemoryMiB}
	for _, p := range c.Ports {
		publish := c.Role == domain.RoleFront && p.Publishable
		if publish {
			s.Endpoints = append(s.Endpoints, p.Name)
		}
		if c.Readiness != nil && c.Readiness.Port == p.Name {
			s.ProbePort = p.Port
			publish = publish || !f.direct // there is no other way to ask it
		}
		if publish {
			s.Published = append(s.Published, p)
		}
	}
	for _, file := range c.SecretFiles {
		s.Files = append(s.Files, file.Filename)
	}
	return s
}

// find returns the container of a unit called name, with its spec. One that a cut-off
// change left under its temporary name gets its own back. If there is none, it removes
// what is left of it, which may be secrets.
func (c *Client) find(ctx context.Context, name string) (inspected, spec, error) {
	found, s, err := c.owned(ctx, name)
	if !errors.Is(err, domain.ErrNotFound) {
		return found, s, err
	}
	next, s, nextErr := c.owned(ctx, name+nextSuffix)
	if errors.Is(nextErr, domain.ErrNotFound) {
		return found, s, errors.Join(err, c.sweep(ctx, name))
	}
	if nextErr != nil {
		return found, s, nextErr
	}
	if err := c.rename(ctx, next.ID, name); err != nil {
		return found, s, err
	}
	return c.owned(ctx, name)
}

// errForeign is that of a container which isn't Starport's.
var errForeign = fmt.Errorf("it isn't Starport's: %w", domain.ErrConflict)

// owned returns the container called name. It fails with errForeign if something else
// has that name.
func (c *Client) owned(ctx context.Context, name string) (inspected, spec, error) {
	found, err := c.engine.inspect(ctx, name)
	if err != nil {
		return found, spec{}, err
	}
	s, ok := specOf(found.Config.Labels)
	unit := strings.TrimSuffix(strings.TrimSuffix(name, nextSuffix), filesSuffix)
	if !ok || s.Name != unit {
		return found, s, fmt.Errorf("container %s: %w", name, errForeign)
	}
	return found, s, nil
}

func (c *Client) rename(ctx context.Context, id, name string) error {
	return c.engine.call(ctx, http.MethodPost, "/containers/"+id+"/rename", url.Values{"name": {name}}, nil, nil)
}

// discard removes the container called name, if it is there and Starport's.
func (c *Client) discard(ctx context.Context, name string) error {
	found, _, err := c.owned(ctx, name)
	if err != nil {
		return gone(err)
	}
	return c.engine.remove(ctx, found.ID)
}

// sweep removes what belongs to the container called name, apart from itself.
func (c *Client) sweep(ctx context.Context, name string) error {
	return errors.Join(c.discard(ctx, name+nextSuffix), c.discard(ctx, name+filesSuffix), c.removeVolume(ctx, name))
}

// Create implements domain.Compute.
func (c *Client) Create(ctx context.Context, w domain.Workload) (domain.Resource, error) {
	if !strings.Contains(w.Image, "sha256:") {
		return domain.Resource{}, fmt.Errorf("the image has no digest: %w", domain.ErrInvalid)
	}
	if err := c.pull(ctx, w.Image); err != nil {
		return domain.Resource{}, err
	}
	c.changes.Lock()
	defer c.changes.Unlock()
	found, s, err := c.owned(ctx, w.Name)
	switch {
	case err == nil && s.Key != w.Key:
		return domain.Resource{}, fmt.Errorf("container %s: %w", w.Name, domain.ErrIdempotencyMismatch)
	case err == nil:
		return c.resource(ctx, found, s), nil
	case !errors.Is(err, domain.ErrNotFound):
		return domain.Resource{}, err
	}
	if err := c.sweep(ctx, w.Name); err != nil { // of a create that was cut off
		return domain.Resource{}, err
	}
	f, err := c.engine.facts(ctx)
	if err != nil {
		return domain.Resource{}, err
	}
	s = newSpec(w, f)
	if s.IP, err = c.freeIP(ctx, w.Network); err != nil {
		return domain.Resource{}, err
	}
	if len(s.Files) > 0 {
		if err := c.makeVolume(ctx, s); err != nil {
			return domain.Resource{}, err
		}
	}
	env := map[string]string{}
	maps.Copy(env, w.Component.Env)
	maps.Copy(env, w.Env)
	if err := c.make(ctx, s, env, f, ""); err != nil {
		return domain.Resource{}, err
	}
	if found, s, err = c.owned(ctx, w.Name); err != nil {
		return domain.Resource{}, again(err)
	}
	return c.resource(ctx, found, s), nil
}

// make makes the container of s, in place of the one with the ID old if there is one. It
// is complete before old goes, so find can finish what was cut off.
func (c *Client) make(ctx context.Context, s spec, env map[string]string, f facts, old string) error {
	labels, err := s.labels()
	if err != nil {
		return err
	}
	in := createContainer{Image: s.Image, Labels: labels, HostConfig: hostConfig{NetworkMode: s.Network, SecurityOpt: []string{"no-new-privileges"},
		NanoCPUs: int64(s.Cores) * 1e9, Memory: int64(s.MemoryMiB) << 20}}
	in.HostConfig.RestartPolicy.Name = "unless-stopped"
	in.NetworkingConfig.EndpointsConfig = map[string]endpoint{s.Network: {IPAMConfig: &struct{ IPv4Address string }{s.IP}}}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		in.Env = append(in.Env, k+"="+env[k])
	}
	if len(s.Files) > 0 {
		in.HostConfig.Mounts = []mount{secretMount(s.Name, true)}
	}
	for _, p := range s.Published {
		if in.ExposedPorts == nil {
			in.ExposedPorts, in.HostConfig.PortBindings = map[string]struct{}{}, map[string][]binding{}
		}
		in.ExposedPorts[portKey(p.Port)] = struct{}{}
		in.HostConfig.PortBindings[portKey(p.Port)] = []binding{{HostIP: loopback}} // the engine picks the port
	}
	if err := c.discard(ctx, s.Name+nextSuffix); err != nil {
		return err
	}
	id, err := c.engine.create(ctx, s.Name+nextSuffix, in)
	if err != nil {
		return err
	}
	if len(s.Published) > 0 {
		edge, err := c.ensureEdge(ctx, s.Network, f.podman)
		if err != nil {
			return err
		}
		if err := c.engine.call(ctx, http.MethodPost, "/networks/"+edge.ID+"/connect", nil, map[string]any{"Container": id}, nil); err != nil {
			return fmt.Errorf("publish the ports: %w", again(err))
		}
	}
	if old != "" {
		if err := c.engine.remove(ctx, old); err != nil {
			return again(err)
		}
	}
	return c.rename(ctx, id, s.Name)
}

func portKey(port int32) string { return strconv.Itoa(int(port)) + "/tcp" }

// again turns a refusal because of the container's state into something to try again: it
// changed since it was looked at.
func again(err error) error {
	if errors.Is(err, domain.ErrConflict) && !errors.Is(err, errForeign) {
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, err)
	}
	return err
}

// Find implements domain.Compute.
func (c *Client) Find(ctx context.Context, u domain.Unit) (domain.Resource, error) {
	if u.ResourceID != "" && u.ResourceID != u.Name {
		return domain.Resource{}, fmt.Errorf("%s was made by another runtime: %w", u.Name, domain.ErrNotFound)
	}
	c.changes.Lock()
	found, s, err := c.find(ctx, u.Name)
	c.changes.Unlock()
	if errors.Is(err, errForeign) || err == nil && (s.Installation != u.InstallationID || s.Generation != u.Generation || s.Component != u.Component) {
		return domain.Resource{}, fmt.Errorf("the container %s is of something else: %w", u.Name, domain.ErrNotFound)
	}
	if err != nil {
		return domain.Resource{}, err
	}
	return c.resource(ctx, found, s), nil
}

func environment(list []string) map[string]string {
	env := map[string]string{}
	for _, item := range list {
		k, v, _ := strings.Cut(item, "=")
		env[k] = v
	}
	return env
}

// resource says how a container is. It asks one that runs whether it is ready.
func (c *Client) resource(ctx context.Context, i inspected, s spec) domain.Resource {
	r := domain.Resource{ID: s.Name, Image: s.Image, NetworkID: s.NetworkID, IP: s.IP, Env: environment(i.Config.Env), Running: i.running(),
		Draining: i.running() && c.jobs.underWay(stopJob(s.Name)), Restarts: i.RestartCount, Node: node}
	if at, ok := i.NetworkSettings.Networks[s.Network]; !ok {
		r.NetworkID, r.IP = "", "" // it was taken off
	} else if i.State.Running {
		r.IP = at.IPAddress
		if at.NetworkID != "" && at.NetworkID != s.Network { // Podman has the name there
			r.NetworkID = at.NetworkID
		}
	}
	for _, p := range s.Published {
		if port, ok := i.published(p.Port); ok && slices.Contains(s.Endpoints, p.Name) {
			if r.Endpoints == nil {
				r.Endpoints = map[string]domain.Address{}
			}
			r.Endpoints[p.Name] = domain.Address{Protocol: p.Protocol, Host: loopback, Port: port}
		}
	}
	switch {
	case r.Draining:
		r.Health = domain.UnitDraining
	case i.State.Restarting:
		r.Health = domain.UnitUnhealthy
	case r.Running:
		r.Health = c.health(ctx, i, s)
	case i.State.Status == "created" || i.State.Status == "configured" || i.State.Status == "initialized":
		r.Health = domain.UnitStarting
	default:
		r.Health = domain.UnitStopped
	}
	return r
}

// published returns the port of the host that leads to one of a container.
func (i inspected) published(port int32) (int, bool) {
	for _, b := range i.NetworkSettings.Ports[portKey(port)] {
		if n, err := strconv.Atoi(b.HostPort); err == nil && n > 0 && b.HostIP == loopback {
			return n, true
		}
	}
	return 0, false
}

// health asks a container that runs whether it is ready.
func (c *Client) health(ctx context.Context, i inspected, s spec) domain.UnitHealth {
	r := s.Readiness
	if r == nil {
		return domain.UnitHealthy
	}
	at := net.JoinHostPort(s.IP, strconv.Itoa(int(s.ProbePort)))
	if slices.ContainsFunc(s.Published, func(p domain.Port) bool { return p.Port == s.ProbePort }) {
		port, _ := i.published(s.ProbePort)
		at = net.JoinHostPort(loopback, strconv.Itoa(port))
	}
	switch {
	case ready(ctx, c.probes, "http://"+at+r.Path, time.Duration(r.TimeoutSec)*time.Second):
		return domain.UnitHealthy
	case time.Since(i.State.StartedAt) < time.Duration(r.StartupTimeoutSec)*time.Second:
		return domain.UnitStarting
	}
	return domain.UnitUnhealthy
}

// change returns the container with an ID to be changed. It fails with ErrNotFound if it
// isn't Starport's, so that nothing else is ever touched.
func (c *Client) change(ctx context.Context, id string) (inspected, spec, error) {
	found, s, err := c.find(ctx, id)
	if errors.Is(err, errForeign) {
		return found, s, fmt.Errorf("container %s isn't Starport's: %w", id, domain.ErrNotFound)
	}
	return found, s, err
}

func running(name string) error {
	return fmt.Errorf("container %s still runs: %w", name, domain.ErrUnavailable)
}

// SetEnv implements domain.Compute. What the container wrote to its own file system goes
// with the old one, as it does with each rollout.
func (c *Client) SetEnv(ctx context.Context, id string, env map[string]string) error {
	c.changes.Lock()
	defer c.changes.Unlock()
	found, s, err := c.change(ctx, id)
	if err != nil {
		return err
	}
	all := environment(found.Config.Env)
	before := maps.Clone(all)
	maps.Copy(all, env)
	if maps.Equal(all, before) {
		return nil
	}
	if found.running() {
		return running(id)
	}
	f, err := c.engine.facts(ctx)
	if err != nil {
		return err
	}
	return c.make(ctx, s, all, f, found.ID)
}

// Start implements domain.Compute.
func (c *Client) Start(ctx context.Context, id string, files []domain.ResolvedFile) error {
	c.changes.Lock()
	defer c.changes.Unlock()
	found, s, err := c.change(ctx, id)
	if err != nil {
		return err
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Filename)
	}
	if slices.Sort(names); !slices.Equal(names, slices.Sorted(slices.Values(s.Files))) {
		return fmt.Errorf("container %s was made for other secret files: %w", id, domain.ErrInvalid)
	}
	if c.jobs.underWay(stopJob(id)) {
		return running(id)
	}
	if found.running() {
		return nil // a unit always gets the same files
	}
	if len(files) > 0 {
		if err := c.deliver(ctx, s, files); err != nil {
			return fmt.Errorf("secret files: %w", err)
		}
	}
	return again(c.engine.call(ctx, http.MethodPost, "/containers/"+found.ID+"/start", nil, nil, nil))
}

func stopJob(name string) string { return "stop " + name }

// Stop implements domain.Compute. It doesn't wait for the end.
func (c *Client) Stop(ctx context.Context, id string, graceSec int32) error {
	c.changes.Lock()
	found, _, err := c.change(ctx, id)
	c.changes.Unlock()
	if err != nil {
		return err
	}
	grace := max(graceSec, 1)
	err = c.jobs.do(ctx, stopJob(id), time.Duration(grace)*time.Second+callTimeout, func(ctx context.Context) error {
		return c.engine.wait(ctx, http.MethodPost, "/containers/"+found.ID+"/stop", url.Values{"t": {strconv.Itoa(int(grace))}}, nil, nil)
	})
	if errors.Is(err, domain.ErrNotReady) {
		return nil
	}
	return again(err)
}

// Delete implements domain.Compute. It never ends a container that runs. The networks go
// with the last one.
func (c *Client) Delete(ctx context.Context, id string) error {
	c.changes.Lock()
	defer c.changes.Unlock()
	found, s, err := c.change(ctx, id)
	if err != nil {
		return gone(err)
	}
	if found.running() {
		return running(id)
	}
	// The volume can't go before the container. If this is cut off in between, find removes it.
	if err := errors.Join(c.discard(ctx, id+nextSuffix), c.discard(ctx, id+filesSuffix)); err != nil {
		return again(err)
	}
	if err := c.engine.remove(ctx, found.ID); err != nil {
		return again(err)
	}
	if err := c.removeVolume(ctx, id); err != nil {
		return again(err)
	}
	c.tidy(ctx, s.Network)
	return nil
}
