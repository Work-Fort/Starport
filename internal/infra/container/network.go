// SPDX-License-Identifier: Apache-2.0

package container

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"

	"github.com/Work-Fort/Starport/internal/domain"
)

// What keeps the members of an edge from going out, on Docker and on Podman.
const (
	optionMasquerade = "com.docker.network.bridge.enable_ip_masquerade"
	optionNoRoute    = "no_default_route"
)

// edgeName is the network by which this host reaches the published ports of front
// components: engines publish none of a container that only is on a closed network.
func edgeName(private string) string { return private + "-edge" }

// closed reports whether nothing gets into the network or out of it.
func closed(n network, cidr string) bool {
	return n.Internal && plain(n) && len(n.IPAM.Config) == 1 && n.IPAM.Config[0].Subnet == cidr
}

// plain reports whether n is a bridge of this host alone.
func plain(n network) bool {
	return n.Driver == "bridge" && !n.Attachable && !n.Ingress && !n.EnableIPv6
}

// EnsureNetwork implements domain.Compute.
func (c *Client) EnsureNetwork(ctx context.Context, n domain.Network) (domain.Network, error) {
	c.changes.Lock()
	defer c.changes.Unlock()
	found, err := c.engine.network(ctx, n.Name)
	if errors.Is(err, domain.ErrNotFound) {
		found, err = c.makeNetwork(ctx, n.Name, "/networks/create", map[string]any{"Name": n.Name, "Driver": "bridge", "CheckDuplicate": true,
			"Internal": true, "Labels": networkLabels(n.Name), "IPAM": map[string]any{"Driver": "default", "Config": []any{map[string]string{"Subnet": n.CIDR}}}})
	}
	if err != nil {
		return domain.Network{}, err
	}
	n.ID = found.ID
	return n, c.checkFound(ctx, n, found)
}

func networkLabels(private string) map[string]string {
	return map[string]string{labelManaged: "true", labelNetwork: private}
}

func (c *Client) makeNetwork(ctx context.Context, name, path string, with map[string]any) (network, error) {
	err := c.engine.call(ctx, http.MethodPost, path, nil, with, nil)
	if err != nil && !errors.Is(err, domain.ErrConflict) { // else another got there first
		return network{}, fmt.Errorf("make network %s: %w", name, err)
	}
	return c.engine.network(ctx, name)
}

// CheckNetwork implements domain.Compute.
func (c *Client) CheckNetwork(ctx context.Context, n domain.Network) error {
	if n.ID == "" {
		return fmt.Errorf("no private network: %w", domain.ErrPermissionDenied)
	}
	found, err := c.engine.network(ctx, n.ID)
	if err != nil {
		return fmt.Errorf("network: %w", err)
	}
	return c.checkFound(ctx, n, found)
}

// checkFound checks what the engine says about n, and then who is on it or on its edge.
func (c *Client) checkFound(ctx context.Context, n domain.Network, found network) error {
	if found.ID != n.ID || found.Name != n.Name || found.Labels[labelNetwork] != n.Name || !closed(found, n.CIDR) {
		return fmt.Errorf("network %s isn't as closed as it has to be, or is another one: %w", n.Name, domain.ErrPermissionDenied)
	}
	both := []network{found}
	edge, err := c.engine.network(ctx, edgeName(n.Name))
	if err == nil {
		if err := checkEdge(edge, n.Name); err != nil {
			return err
		}
		both = append(both, edge)
	} else if !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("network: %w", err)
	}
	list, err := c.engine.containers(ctx)
	if err != nil {
		return err
	}
	ours := map[string]bool{}
	for _, m := range list {
		ours[m.ID] = m.Labels[labelManaged] != "" && m.Labels[labelNetwork] == n.Name && (n.Only == "" || m.Labels[labelKey] == n.Only)
		for _, on := range both {
			if m.on(on) && !ours[m.ID] {
				return fmt.Errorf("container %.12s doesn't belong on network %s: %w", m.ID, on.Name, domain.ErrPermissionDenied)
			}
		}
	}
	for _, on := range both { // one that has joined since, or that the list doesn't tell of
		for id := range on.Containers {
			if !ours[id] {
				return fmt.Errorf("container %.12s doesn't belong on network %s: %w", id, on.Name, domain.ErrPermissionDenied)
			}
		}
	}
	return nil
}

func (m listed) on(n network) bool {
	for name, at := range m.NetworkSettings.Networks {
		if name == n.Name || at.NetworkID == n.ID {
			return true
		}
	}
	return false
}

func checkEdge(edge network, private string) error {
	if edge.Labels[labelNetwork] != private || !plain(edge) || edge.Options[optionMasquerade] != "false" && edge.Options[optionNoRoute] != "true" {
		return fmt.Errorf("network %s has a way out, or isn't one that Starport made: %w", edge.Name, domain.ErrPermissionDenied)
	}
	return nil
}

// ensureEdge makes the network for published ports. It has no way out: no address is
// translated on Docker, and there is no default route on Podman.
func (c *Client) ensureEdge(ctx context.Context, private string, podman bool) (network, error) {
	name := edgeName(private)
	path, with := "/networks/create", map[string]any{"Name": name, "Driver": "bridge", "CheckDuplicate": true, "Labels": networkLabels(private),
		"Options": map[string]string{"com.docker.network.bridge.enable_icc": "false", optionMasquerade: "false"}}
	if podman { // through the API of Docker it would ignore the options
		path, with = "/v4.0.0/libpod/networks/create", map[string]any{"name": name, "driver": "bridge", "labels": networkLabels(private),
			"options": map[string]string{"isolate": "true", optionNoRoute: "true"}}
	}
	edge, err := c.engine.network(ctx, name)
	if errors.Is(err, domain.ErrNotFound) {
		edge, err = c.makeNetwork(ctx, name, path, with)
	}
	if err != nil {
		return edge, err
	}
	return edge, checkEdge(edge, private)
}

// tidy removes the networks of private once no container of Starport is left on them. One
// that can't go now is used again, or goes with the next container.
func (c *Client) tidy(ctx context.Context, private string) {
	list, err := c.engine.containers(ctx)
	for _, m := range list {
		if m.Labels[labelNetwork] == private {
			return
		}
	}
	for _, name := range []string{edgeName(private), private} {
		var n network
		if err == nil {
			n, err = c.engine.network(ctx, name)
		}
		if err == nil && n.Labels[labelManaged] != "" && n.Labels[labelNetwork] == private {
			err = c.engine.call(ctx, http.MethodDelete, "/networks/"+n.ID, nil, nil, nil)
		}
		if err = gone(err); err != nil {
			slog.Warn("an unused network is left", "network", private, "err", err)
			return
		}
	}
}

// freeIP returns an address on n that no container of Starport has, running or not. The
// first of the block is the engine's own.
func (c *Client) freeIP(ctx context.Context, n domain.Network) (string, error) {
	block, err := netip.ParsePrefix(n.CIDR)
	if err != nil || !block.Addr().Is4() {
		return "", fmt.Errorf("network %s has no IPv4 block: %w", n.Name, domain.ErrInvalid)
	}
	list, err := c.engine.containers(ctx)
	if err != nil {
		return "", err
	}
	taken := map[string]bool{}
	for _, m := range list {
		if s, ok := specOf(m.Labels); ok && s.Network == n.Name {
			taken[s.IP] = true
		}
	}
	for ip := block.Masked().Addr().Next().Next(); block.Contains(ip.Next()); ip = ip.Next() { // the last is for broadcasts
		if !taken[ip.String()] {
			return ip.String(), nil
		}
	}
	return "", fmt.Errorf("network %s has no free address: %w", n.Name, domain.ErrUnavailable)
}
