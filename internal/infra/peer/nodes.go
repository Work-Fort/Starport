// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"context"
	"fmt"
	"net/http"

	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"

	"github.com/Work-Fort/Starport/internal/domain"
)

// Nodes implements domain.Nodes. Nexus never forwards this call, so each node
// needs a client of its own.
type Nodes struct{ clients map[string]*Client }

var _ domain.Nodes = (*Nodes)(nil)

// NewNodes returns the nodes that clients calls, by their names.
func NewNodes(clients map[string]*Client) *Nodes { return &Nodes{clients: clients} }

// Publishing implements domain.Nodes.
func (n *Nodes) Publishing(ctx context.Context, node string) (domain.NodePublishing, error) {
	c := n.clients[node]
	if c == nil {
		return domain.NodePublishing{}, fmt.Errorf("its address: %w", domain.ErrNotFound)
	}
	var out nexusv1.NodePublishStatus
	status, _, err := c.call(ctx, http.MethodGet, nil, &out, "v1", "node", "publish")
	if err != nil {
		return domain.NodePublishing{}, err
	}
	if status != http.StatusOK {
		return domain.NodePublishing{}, fmt.Errorf("nexus answered %d: %w", status, domain.ErrUnavailable)
	}
	p := domain.NodePublishing{AllowedSources: out.GetSettings().GetAllowedSources(), Failed: out.GetError() != ""}
	for _, port := range out.GetPorts() {
		p.Ports = append(p.Ports, domain.PublishedPort{WorkloadID: port.GetVmId(), Endpoint: port.GetEndpoint(), Address: port.GetAddress()})
	}
	return p, nil
}
