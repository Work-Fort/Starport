// SPDX-License-Identifier: Apache-2.0

// Package nexus runs components, databases and one-shot jobs as VMs on Nexus, which
// decides where. It asks for no hardware of their own.
package nexus

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	timeout = time.Minute
	maxBody = 8 << 20

	labelInstallation = "starport.installation"
	labelGeneration   = "starport.generation"
	labelComponent    = "starport.component"
	// labelNetwork has the name of the network that Starport made a VM for.
	labelNetwork = "starport.network"
	// Nexus sets this one.
	labelSecrets = "nexus.secrets"

	// healthTimeout is how long Nexus waits for a silent component before it
	// restarts it.
	healthTimeout = 600
)

// Client implements domain.Compute.
type Client struct {
	settings    domain.SettingsReader
	credentials domain.CredentialSource
	http        *http.Client
}

var _ domain.Compute = (*Client)(nil)

// New returns a Client. It reads the settings and credential for each call.
func New(settings domain.SettingsReader, credentials domain.CredentialSource) *Client {
	return &Client{settings: settings, credentials: credentials, http: &http.Client{
		Timeout: timeout,
		// A redirect could take secrets elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// refusal is an answer of Nexus other than success. It leaves out the text, since
// Nexus may repeat parts of a request there, and a request can have secrets.
type refusal struct {
	status int
	code   commonv1.ProvisioningErrorCode
}

func (e *refusal) Error() string { return fmt.Sprintf("nexus answered %d %s", e.status, e.code) }

func (e *refusal) Unwrap() error {
	switch e.status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return domain.ErrInvalid
	case http.StatusForbidden:
		return domain.ErrPermissionDenied
	case http.StatusNotFound:
		return domain.ErrNotFound
	case http.StatusConflict:
		if e.code == commonv1.ProvisioningErrorCode_PROVISIONING_ERROR_CODE_OUTCOME_UNKNOWN ||
			e.code == commonv1.ProvisioningErrorCode_PROVISIONING_ERROR_CODE_OPERATION_IN_PROGRESS {
			return domain.ErrUnavailable
		}
		return domain.ErrConflict
	}
	// Also 401: Starport's credential isn't valid, which says nothing about the
	// installation.
	return domain.ErrUnavailable
}

func isCode(err error, code commonv1.ProvisioningErrorCode) bool {
	var r *refusal
	return errors.As(err, &r) && r.code == code
}

// within returns a client that waits as long as limit for an answer.
func (c *Client) within(limit time.Duration) *Client {
	h := *c.http
	h.Timeout = limit
	return &Client{settings: c.settings, credentials: c.credentials, http: &h}
}

// call sends in, which may be nil, and reads the answer into out, which may be nil.
func (c *Client) call(ctx context.Context, method, path string, in, out proto.Message) error {
	answer, err := c.send(ctx, method, path, in)
	if err != nil || out == nil {
		return err
	}
	return decode(answer, out)
}

func decode(answer []byte, out proto.Message) error {
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(answer, out); err != nil {
		return fmt.Errorf("nexus: %w: the answer can't be read", domain.ErrUnavailable)
	}
	return nil
}

// send sends in, which may be nil, and returns the body of the answer.
func (c *Client) send(ctx context.Context, method, path string, in proto.Message) ([]byte, error) {
	settings, err := c.settings.Settings(ctx)
	if err != nil {
		return nil, err
	}
	if settings.NexusURL == "" {
		return nil, fmt.Errorf("the settings have no nexus_url: %w", domain.ErrUnavailable)
	}
	secret, err := c.credentials.Credential(ctx, settings.NexusCredential)
	if err != nil {
		return nil, err
	}
	var raw []byte
	defer func() { clear(raw) }() // it may have secrets
	if in != nil {
		if raw, err = (protojson.MarshalOptions{UseProtoNames: true}).Marshal(in); err != nil {
			return nil, errors.New("nexus: the request can't be written") // the cause may quote it
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(settings.NexusURL, "/")+path, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+string(secret.Bytes()))
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("nexus: %w: %w", domain.ErrUnavailable, err)
	}
	defer res.Body.Close() //nolint:errcheck // only read from
	answer, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("nexus: %w: %w", domain.ErrUnavailable, err)
	}
	if res.StatusCode/100 != 2 {
		var e struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(answer, &e) // the status says enough
		return nil, &refusal{res.StatusCode, commonv1.ProvisioningErrorCode(commonv1.ProvisioningErrorCode_value[e.Code])}
	}
	return answer, nil
}

// strict is the only isolation that also keeps the members of a network from the
// host, its other networks and everything beyond.
const strict = "strict"

// closed reports whether nothing gets into the network or out of it. A rule could only
// open it.
func closed(n *nexusv1.VirtualNetwork) bool {
	return !n.GetVpnExpose() && n.GetIsolation() == strict && len(n.GetFirewallRules()) == 0
}

// CheckNetwork implements domain.Compute.
func (c *Client) CheckNetwork(ctx context.Context, n domain.Network) error {
	if n.ID == "" {
		return fmt.Errorf("no private network: %w", domain.ErrPermissionDenied)
	}
	var found nexusv1.VirtualNetwork
	if err := c.call(ctx, http.MethodGet, path("networks", n.ID), nil, &found); err != nil {
		return fmt.Errorf("network: %w", err)
	}
	return c.checkFound(ctx, n, &found)
}

// checkFound checks what Nexus says about n, and then who is on it.
func (c *Client) checkFound(ctx context.Context, n domain.Network, found *nexusv1.VirtualNetwork) error {
	if n.ID == "" || found.GetId() != n.ID || found.GetName() != n.Name || found.GetCidr() != n.CIDR || !closed(found) {
		return fmt.Errorf("network %s isn't as closed as it has to be, or is another one: %w", n.Name, domain.ErrPermissionDenied)
	}
	// Nexus can't list by network. The list has all VMs of the node that the network
	// is on, whoever they belong to.
	b, err := c.send(ctx, http.MethodGet, "/v1/vms", nil)
	if err != nil {
		return fmt.Errorf("members of the network: %w", err)
	}
	var list []json.RawMessage
	if err := json.Unmarshal(b, &list); err != nil || list == nil {
		return fmt.Errorf("nexus gave no list of VMs: %w", domain.ErrUnavailable)
	}
	for _, raw := range list {
		var vm nexusv1.Vm
		if err := decode(raw, &vm); err != nil {
			return err
		}
		if on := vm.GetNetworkId(); on != n.ID && on != n.Name {
			continue
		}
		if labels := vm.GetLabels(); labels[labelNetwork] != n.Name || n.Only != "" && labels[labelKey] != n.Only {
			return fmt.Errorf("VM %s doesn't belong on network %s: %w", vm.GetId(), n.Name, domain.ErrPermissionDenied)
		}
	}
	return nil
}

// checkPlace refuses a VM that is elsewhere than on n, or that has ports on the host.
func checkPlace(vm *nexusv1.Vm, n domain.Network) error {
	if vm.GetNetworkId() != n.ID || len(vm.GetEndpoints()) > 0 {
		return fmt.Errorf("VM %s isn't on network %s alone: %w", vm.GetId(), n.Name, domain.ErrPermissionDenied)
	}
	return nil
}

// EnsureNetwork implements domain.Compute.
func (c *Client) EnsureNetwork(ctx context.Context, n domain.Network) (domain.Network, error) {
	path := "/v1/networks/" + url.PathEscape(n.Name)
	var found nexusv1.VirtualNetwork
	err := c.call(ctx, http.MethodGet, path, nil, &found)
	if errors.Is(err, domain.ErrNotFound) {
		err = c.call(ctx, http.MethodPost, "/v1/networks",
			&nexusv1.CreateVirtualNetworkRequest{Name: n.Name, Cidr: n.CIDR, Isolation: strict}, &found)
		if errors.Is(err, domain.ErrConflict) { // another got there first
			err = c.call(ctx, http.MethodGet, path, nil, &found)
		}
	}
	if err != nil {
		return domain.Network{}, err
	}
	n.ID = found.GetId()
	return n, c.checkFound(ctx, n, &found)
}

// request returns what Nexus is asked to create. It names the secret files
// nowhere: only a start has them, so repeating the create can't lose any.
func request(w domain.Workload) *nexusv1.CreateVmRequest {
	c := w.Component
	env := c.Env
	if len(w.Env) > 0 {
		env = map[string]string{}
		maps.Copy(env, c.Env)
		maps.Copy(env, w.Env)
	}
	req := &nexusv1.CreateVmRequest{
		Name: w.Name, IdempotencyKey: w.Key, Image: w.Image, NetworkId: w.Network.ID, ProjectId: w.ProjectID,
		Cores: c.Cores, MemoryMib: c.MemoryMiB, StopGraceSec: c.DrainSec, Env: env, RestartPolicy: "always",
		Labels: map[string]string{labelInstallation: string(w.InstallationID),
			labelGeneration: strconv.FormatInt(w.Generation, 10), labelComponent: c.Name, labelNetwork: w.Network.Name},
		// Only Starport may delete it, also once it has stopped.
		Tags: []string{keepTag},
	}
	if c.Role == domain.RoleFront {
		// Nexus gives each endpoint a port on the host. All others have none.
		for _, p := range c.Ports {
			if p.Publishable {
				req.Endpoints = append(req.Endpoints, &nexusv1.VmEndpoint{Name: p.Name, Port: uint32(p.Port), Protocol: string(p.Protocol)})
			}
		}
	}
	if r := c.Readiness; r != nil {
		if p, ok := c.PortNamed(r.Port); ok {
			req.HealthCheck = &nexusv1.VmHealthCheck{Http: &nexusv1.VmHttpHealthCheck{Port: p.Port, Path: r.Path},
				IntervalSec: r.IntervalSec, TimeoutSec: r.TimeoutSec, StartPeriodSec: r.StartupTimeoutSec,
				TimeoutThresholdSec: max(healthTimeout, r.TimeoutSec+1)}
		}
	}
	return req
}

func resource(vm *nexusv1.Vm) domain.Resource {
	r := domain.Resource{ID: vm.GetId(), Image: vm.GetImage(), NetworkID: vm.GetNetworkId(), IP: vm.GetIp(), Env: vm.GetEnv(), Running: vm.GetState() == "running",
		Draining: vm.GetDraining(), SecretsMissing: vm.GetLabels()[labelSecrets] == "missing",
		Restarts: int(vm.GetRestartTries() + vm.GetHealth().GetRestarts()), Node: vm.GetNodeId()}
	for _, e := range vm.GetEndpoints() {
		at, err := netip.ParseAddrPort(e.GetAddress())
		speaks := domain.Protocol(e.GetProtocol())
		if err != nil || (speaks != domain.ProtocolHTTP && speaks != domain.ProtocolHTTPS) {
			continue // not published yet
		}
		if r.Endpoints == nil {
			r.Endpoints = map[string]domain.Address{}
		}
		r.Endpoints[e.GetName()] = domain.Address{Protocol: speaks, Host: at.Addr().Unmap().String(), Port: int(at.Port())}
	}
	switch {
	case r.Draining:
		r.Health = domain.UnitDraining
	case vm.GetState() == "created":
		r.Health = domain.UnitStarting
	case !r.Running:
		r.Health = domain.UnitStopped
	case r.SecretsMissing:
		r.Health = domain.UnitUnhealthy
	case vm.GetHealthCheck() == nil || vm.GetHealth().GetState() == "healthy":
		r.Health = domain.UnitHealthy
	case vm.GetHealth().GetState() == "unhealthy" || vm.GetHealth().GetGaveUp():
		r.Health = domain.UnitUnhealthy
	default:
		r.Health = domain.UnitStarting
	}
	return r
}

// Create implements domain.Compute.
func (c *Client) Create(ctx context.Context, w domain.Workload) (domain.Resource, error) {
	var made nexusv1.CreateVmResponse
	if err := c.call(ctx, http.MethodPost, "/v1/keyed/vms", request(w), &made); err != nil {
		return domain.Resource{}, err
	}
	if made.GetVm().GetId() == "" {
		return domain.Resource{}, fmt.Errorf("nexus: %w: the answer has no VM", domain.ErrUnavailable)
	}
	return resource(made.GetVm()), nil
}

// Find implements domain.Compute.
func (c *Client) Find(ctx context.Context, u domain.Unit) (domain.Resource, error) {
	ref := u.ResourceID
	if ref == "" {
		ref = u.Name
	}
	var vm nexusv1.Vm
	if err := c.call(ctx, http.MethodGet, "/v1/vms/"+url.PathEscape(ref), nil, &vm); err != nil {
		return domain.Resource{}, err
	}
	labels := vm.GetLabels()
	if vm.GetId() == "" || vm.GetName() != u.Name || labels[labelInstallation] != string(u.InstallationID) ||
		labels[labelGeneration] != strconv.FormatInt(u.Generation, 10) || labels[labelComponent] != u.Component {
		return domain.Resource{}, fmt.Errorf("the VM %s is of something else: %w", u.Name, domain.ErrNotFound)
	}
	return resource(&vm), nil
}

// again turns a refusal because of the VM's state into something to try again: it
// changed since it was looked at.
func again(err error) error {
	if errors.Is(err, domain.ErrConflict) {
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, err)
	}
	return err
}

func vmPath(id, action string) string { return "/v1/vms/" + url.PathEscape(id) + action }

// SetEnv implements domain.Compute. It checks the answer: a VM must not start with
// less than it needs, or with an address of before.
func (c *Client) SetEnv(ctx context.Context, id string, env map[string]string) error {
	var vm nexusv1.Vm
	if err := c.call(ctx, http.MethodPatch, vmPath(id, "/env"), &nexusv1.PatchVmEnvRequest{Set: env}, &vm); err != nil {
		return again(err)
	}
	for k, v := range env {
		if have, ok := vm.GetEnv()[k]; !ok || have != v {
			return fmt.Errorf("nexus didn't set %s: %w", k, domain.ErrUnavailable)
		}
	}
	return nil
}

// secretFiles returns files for one start.
func secretFiles(files []domain.ResolvedFile) []*nexusv1.VmSecretFile {
	out := make([]*nexusv1.VmSecretFile, 0, len(files))
	for _, f := range files {
		if f.Mode == 0 {
			f.Mode = 0o400
		}
		out = append(out, &nexusv1.VmSecretFile{Name: f.Filename,
			ContentB64: base64.StdEncoding.EncodeToString(f.Content.Bytes()), Mode: f.Mode, Uid: f.UID, Gid: f.GID})
	}
	return out
}

// Start implements domain.Compute.
func (c *Client) Start(ctx context.Context, id string, files []domain.ResolvedFile) error {
	req := &nexusv1.StartVmRequest{SecretFiles: secretFiles(files)}
	if len(files) > 0 {
		req.SecretFilesOnRestart = "keep" // for restarts while Nexus still has them
	}
	return again(c.call(ctx, http.MethodPost, vmPath(id, "/start"), req, nil))
}

// Stop implements domain.Compute. It doesn't wait for the end.
func (c *Client) Stop(ctx context.Context, id string, graceSec int32) error {
	req := &nexusv1.StopVmRequest{GraceSec: proto.Int32(max(graceSec, 1)), Async: true}
	return again(c.call(ctx, http.MethodPost, vmPath(id, "/stop"), req, nil))
}

// Delete implements domain.Compute.
func (c *Client) Delete(ctx context.Context, id string) error {
	return again(c.call(ctx, http.MethodDelete, vmPath(id, ""), nil, nil))
}
