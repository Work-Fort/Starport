// SPDX-License-Identifier: Apache-2.0

package container

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	callTimeout = time.Minute
	maxBody     = 32 << 20
	maxMessage  = 500
)

// engine speaks the part of the Docker API that Podman has as well. Only this process
// has the socket: nothing here can mount a path of the host into a container.
type engine struct{ http *http.Client }

// socketOf returns the path of the socket that endpoint names. Without one it is that of
// DOCKER_HOST, or else the first that is there.
func socketOf(endpoint string) (string, error) {
	if endpoint == "" {
		endpoint = os.Getenv("DOCKER_HOST")
	}
	if endpoint != "" {
		path, ok := strings.CutPrefix(endpoint, "unix://")
		if !ok || !filepath.IsAbs(path) {
			return "", errors.New("container engine: want unix:// and the absolute path of a local socket")
		}
		return path, nil
	}
	places := []string{"/var/run/docker.sock", "/run/podman/podman.sock"}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		places = []string{places[0], filepath.Join(dir, "docker.sock"), filepath.Join(dir, "podman", "podman.sock"), places[1]}
	}
	for _, path := range places {
		// One that this user may not open is of no use.
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			return path, c.Close()
		}
	}
	return "", errors.New("found no socket of Docker or Podman that answers: start one, or name it with container-engine")
}

func newEngine(socket string) *engine {
	var dialer net.Dialer
	return &engine{&http.Client{
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// refusal is an answer of the engine other than success.
type refusal struct {
	status  int
	message string
}

func (e *refusal) Error() string {
	return strings.TrimSpace(fmt.Sprintf("the container engine answered %d %s", e.status, e.message))
}

func (e *refusal) Unwrap() error {
	switch e.status {
	case http.StatusBadRequest:
		return domain.ErrInvalid
	case http.StatusForbidden:
		return domain.ErrPermissionDenied
	case http.StatusNotFound:
		return domain.ErrNotFound
	case http.StatusConflict:
		return domain.ErrConflict
	}
	return domain.ErrUnavailable
}

// open sends a request and returns the body of a good answer.
func (e *engine) open(ctx context.Context, method, path string, q url.Values, header http.Header, body []byte) (io.ReadCloser, error) {
	at := url.URL{Scheme: "http", Host: "engine", Path: path, RawQuery: q.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, at.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	res, err := e.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("container engine: %w: %w", domain.ErrUnavailable, err)
	}
	if res.StatusCode/100 == 2 || res.StatusCode == http.StatusNotModified { // it is so already
		return res.Body, nil
	}
	defer res.Body.Close() //nolint:errcheck // only read from
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	var answer struct{ Message string }
	_ = json.Unmarshal(raw, &answer) // the status says enough
	return nil, &refusal{res.StatusCode, answer.Message[:min(len(answer.Message), maxMessage)]}
}

// call sends in, which may be nil, as JSON, and reads the answer into out, which may be nil.
func (e *engine) call(ctx context.Context, method, path string, q url.Values, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return e.wait(ctx, method, path, q, in, out)
}

// wait is call for what takes as long as ctx allows.
func (e *engine) wait(ctx context.Context, method, path string, q url.Values, in, out any) error {
	var raw []byte
	header := http.Header{}
	if in != nil {
		var err error
		if raw, err = json.Marshal(in); err != nil {
			return err
		}
		header.Set("Content-Type", "application/json")
	}
	body, err := e.open(ctx, method, path, q, header, raw)
	if err != nil {
		return err
	}
	defer body.Close() //nolint:errcheck // only read from
	answer, err := io.ReadAll(io.LimitReader(body, maxBody))
	if err != nil {
		return fmt.Errorf("container engine: %w: %w", domain.ErrUnavailable, err)
	}
	if out != nil && json.Unmarshal(answer, out) != nil {
		return fmt.Errorf("container engine: %w: the answer can't be read", domain.ErrUnavailable)
	}
	return nil
}

// facts is what matters of the engine.
type facts struct {
	podman bool
	// direct says that this host reaches the addresses of containers. It doesn't if they
	// are in a virtual machine, or in the network namespace of an engine without root.
	direct bool
}

func (e *engine) facts(ctx context.Context) (facts, error) {
	var version struct{ Components []struct{ Name string } }
	if err := e.call(ctx, http.MethodGet, "/version", nil, nil, &version); err != nil {
		return facts{}, err
	}
	var info struct {
		OSType, OperatingSystem string
		SecurityOptions         []string
	}
	if err := e.call(ctx, http.MethodGet, "/info", nil, nil, &info); err != nil {
		return facts{}, err
	}
	if info.OSType != "" && info.OSType != "linux" {
		return facts{}, fmt.Errorf("the engine runs %s containers, not Linux ones: %w", info.OSType, domain.ErrInvalid)
	}
	f := facts{direct: runtime.GOOS == "linux" && !strings.Contains(info.OperatingSystem, "Docker Desktop") &&
		!slices.ContainsFunc(info.SecurityOptions, func(o string) bool { return strings.Contains(o, "rootless") })}
	for _, c := range version.Components {
		f.podman = f.podman || strings.Contains(strings.ToLower(c.Name), "podman")
	}
	return f, nil
}

// inspected is what the engine says about one container.
type inspected struct {
	ID, Name     string
	RestartCount int
	State        struct {
		Status              string
		Running, Restarting bool
		StartedAt           time.Time
	}
	Config struct {
		Env    []string
		Labels map[string]string
	}
	NetworkSettings struct {
		Networks map[string]struct{ NetworkID, IPAddress string }
		Ports    map[string][]struct{ HostIP, HostPort string }
	}
}

func (i inspected) running() bool { return i.State.Running || i.State.Restarting }

// inspect returns the container called exactly name. Engines also take the start of an ID.
func (e *engine) inspect(ctx context.Context, name string) (inspected, error) {
	var found inspected
	if err := e.call(ctx, http.MethodGet, "/containers/"+name+"/json", nil, nil, &found); err != nil {
		return found, err
	}
	if strings.TrimPrefix(found.Name, "/") != name || found.ID == "" {
		return found, fmt.Errorf("container %s: %w", name, domain.ErrNotFound)
	}
	return found, nil
}

// listed is a container in a list.
type listed struct {
	ID              string
	Names           []string
	Labels          map[string]string
	NetworkSettings struct {
		Networks map[string]struct{ NetworkID string }
	}
}

// containers returns all of the engine, whoever they belong to, also those that don't run.
func (e *engine) containers(ctx context.Context) ([]listed, error) {
	var list []listed
	if err := e.call(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"true"}}, nil, &list); err != nil {
		return nil, fmt.Errorf("list the containers: %w", err)
	}
	if list == nil {
		return nil, fmt.Errorf("the container engine gave no list: %w", domain.ErrUnavailable)
	}
	return list, nil
}

// network is what the engine says about a network.
type network struct {
	ID, Name, Driver                          string
	Internal, Attachable, Ingress, EnableIPv6 bool
	IPAM                                      struct{ Config []struct{ Subnet string } }
	Labels, Options                           map[string]string
	Containers                                map[string]struct{ Name string }
}

func (e *engine) network(ctx context.Context, ref string) (network, error) {
	var found network
	err := e.call(ctx, http.MethodGet, "/networks/"+ref, nil, nil, &found)
	if err == nil && found.Name != ref && found.ID != ref {
		err = fmt.Errorf("network %s: %w", ref, domain.ErrNotFound)
	}
	return found, err
}

type mount struct {
	Type, Source, Target string
	ReadOnly             bool
	VolumeOptions        struct{ NoCopy bool }
}

type binding struct{ HostIP, HostPort string }

type endpoint struct {
	IPAMConfig *struct{ IPv4Address string } `json:",omitempty"`
}

type hostConfig struct {
	NetworkMode   string
	Mounts        []mount              `json:",omitempty"`
	PortBindings  map[string][]binding `json:",omitempty"`
	RestartPolicy struct{ Name string }
	SecurityOpt   []string
	NanoCPUs      int64 `json:"NanoCpus,omitempty"`
	Memory        int64 `json:",omitempty"`
}

type createContainer struct {
	Image            string
	Env              []string `json:",omitempty"`
	Labels           map[string]string
	ExposedPorts     map[string]struct{} `json:",omitempty"`
	HostConfig       hostConfig
	NetworkingConfig struct{ EndpointsConfig map[string]endpoint }
}

func (e *engine) create(ctx context.Context, name string, c createContainer) (string, error) {
	var made struct{ ID string }
	err := e.call(ctx, http.MethodPost, "/containers/create", url.Values{"name": {name}}, c, &made)
	if errors.Is(err, domain.ErrNotFound) {
		return "", fmt.Errorf("%w: its image or network is gone: %s", domain.ErrUnavailable, err)
	}
	if err == nil && made.ID == "" {
		err = fmt.Errorf("the container engine named no container: %w", domain.ErrUnavailable)
	}
	return made.ID, err
}

// remove removes a container that doesn't run, and the volumes that only its image asked for.
func (e *engine) remove(ctx context.Context, id string) error {
	return gone(e.call(ctx, http.MethodDelete, "/containers/"+id, url.Values{"v": {"true"}}, nil, nil))
}

// gone takes it as success that something isn't there.
func gone(err error) error {
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	return err
}
