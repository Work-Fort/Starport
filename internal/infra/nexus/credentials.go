// SPDX-License-Identifier: Apache-2.0

package nexus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"

	"github.com/Work-Fort/Starport/internal/domain"
)

// credentialDriveSize is more than enough for a key and two certificates.
const credentialDriveSize = "1Gi"

// CredentialDrives implements domain.CredentialDrives. Nexus passes calls about VMs on
// to the node that has them, but none about drives. So these go to the node itself, with
// the same credential as all others.
//
// Nexus marks the drive before it makes the key: it never leaves the node, can't be
// copied, and is only mounted read-only in the first VM that gets it.
type CredentialDrives struct {
	c *Client
	// peers returns the client that trusts the nodes.
	peers func(context.Context) (*http.Client, error)
}

var _ domain.CredentialDrives = CredentialDrives{}

// NewCredentialDrives returns CredentialDrives on c. peers returns an HTTP client that
// trusts the certificates of the nodes.
func NewCredentialDrives(c *Client, peers func(context.Context) (*http.Client, error)) CredentialDrives {
	return CredentialDrives{c, peers}
}

// at is the SettingsReader of a client for one node.
type at struct {
	domain.SettingsReader
	node string
}

func (a at) Settings(ctx context.Context) (domain.Settings, error) {
	s, err := a.SettingsReader.Settings(ctx)
	if err != nil {
		return s, err
	}
	if s.NexusURL = s.Nodes[a.node]; s.NexusURL == "" {
		return s, fmt.Errorf("the settings have no URL for node %s: %w", a.node, domain.ErrUnavailable)
	}
	return s, nil
}

func (d CredentialDrives) on(ctx context.Context, node string) (*Client, error) {
	peers, err := d.peers(ctx)
	if err != nil {
		return nil, err
	}
	h := *peers
	h.Timeout, h.CheckRedirect = timeout, d.c.http.CheckRedirect
	return &Client{settings: at{d.c.settings, node}, credentials: d.c.credentials, http: &h}, nil
}

// IssuerProfiles implements domain.CredentialDrives.
func (d CredentialDrives) IssuerProfiles(ctx context.Context, node string) ([]string, error) {
	c, err := d.on(ctx, node)
	if err != nil {
		return nil, err
	}
	answer, err := c.send(ctx, http.MethodGet, "/v1/node/status", nil)
	if err != nil {
		return nil, fmt.Errorf("status of node %s: %w", node, err)
	}
	var status struct { // the rest of the status is no concern of ours
		Issuer json.RawMessage `json:"csr_issuer"`
	}
	var can nexusv1.CsrIssuerCapability
	if json.Unmarshal(answer, &status) != nil || len(status.Issuer) == 0 {
		return nil, fmt.Errorf("node %s can't enroll credentials: %w", node, domain.ErrUnavailable)
	}
	if err := decode(status.Issuer, &can); err != nil {
		return nil, err
	}
	if !can.GetAvailable() || can.GetNodeId() != node {
		return nil, fmt.Errorf("node %s can't enroll credentials now: %w", node, domain.ErrUnavailable)
	}
	return can.GetIssuerProfiles(), nil
}

func credentialDrive(e domain.UpstreamEnrollment) string { return name("sp-tls", e.ID) }

// CreateCredentialDrive implements domain.CredentialDrives.
func (d CredentialDrives) CreateCredentialDrive(ctx context.Context, e domain.UpstreamEnrollment) (string, error) {
	c, err := d.on(ctx, e.Node)
	if err != nil {
		return "", err
	}
	var made nexusv1.CreateDriveResponse
	if err := c.call(ctx, http.MethodPost, "/v1/keyed/drives", &nexusv1.CreateDriveRequest{Name: credentialDrive(e), Size: credentialDriveSize,
		MountPath: domain.UpstreamTLSPath(e.Slot), IdempotencyKey: "drive:" + e.ID}, &made); err != nil {
		return "", err
	}
	id := made.GetDrive().GetId()
	if id == "" {
		return "", fmt.Errorf("nexus named no drive: %w", domain.ErrUnavailable)
	}
	found, err := Databases{c}.drive(ctx, id)
	if err != nil {
		return "", err
	}
	if found.GetNodeId() != e.Node || len(attached(found)) > 0 {
		return "", fmt.Errorf("the drive isn't a fresh one on node %s: %w", e.Node, domain.ErrConflict)
	}
	return id, nil
}

// attached returns how each VM has the drive: true for read-only.
func attached(d *nexusv1.Drive) map[string]bool {
	out := map[string]bool{}
	for _, a := range d.GetAttachments() {
		out[a.GetVmId()] = a.GetReadOnly()
	}
	if len(out) == 0 && d.GetVmId() != "" {
		out[d.GetVmId()] = d.GetReadOnly()
	}
	return out
}

func stateOf(c *nexusv1.DriveCredential, e domain.UpstreamEnrollment) (domain.CredentialState, error) {
	if c.GetDriveId() != e.DriveID || c.GetEnrollmentId() != e.ID || c.GetNodeId() != e.Node || c.GetIssuerProfile() != e.Profile {
		return "", fmt.Errorf("nexus answered for another credential: %w", domain.ErrConflict)
	}
	return domain.CredentialState(strings.ToLower(strings.TrimPrefix(c.GetStatus().String(), "DRIVE_CREDENTIAL_STATUS_"))), nil
}

// EnrollCredential implements domain.CredentialDrives.
func (d CredentialDrives) EnrollCredential(ctx context.Context, e domain.UpstreamEnrollment, token domain.Secret) (domain.CredentialState, error) {
	c, err := d.on(ctx, e.Node)
	if err != nil {
		return "", err
	}
	var out nexusv1.EnrollDriveCredentialResponse
	if err := c.call(ctx, http.MethodPost, path("drives", e.DriveID, "credential"), &nexusv1.EnrollDriveCredentialRequest{
		IdempotencyKey: "enroll:" + e.ID, DriveId: e.DriveID, EnrollmentId: e.ID, NodeId: e.Node, PrincipalId: e.PrincipalID,
		SubjectCommonName: e.ServerName, DnsSans: []string{e.ServerName}, EnrollmentToken: string(token.Bytes()), IssuerProfile: e.Profile,
	}, &out); err != nil {
		return "", err
	}
	return stateOf(out.GetCredential(), e)
}

// Credential implements domain.CredentialDrives.
func (d CredentialDrives) Credential(ctx context.Context, e domain.UpstreamEnrollment) (domain.CredentialState, error) {
	c, err := d.on(ctx, e.Node)
	if err != nil {
		return "", err
	}
	var out nexusv1.GetDriveCredentialStatusResponse
	if err := c.call(ctx, http.MethodGet, path("drives", e.DriveID, "credential")+"?enrollment_id="+url.QueryEscape(e.ID), nil, &out); err != nil {
		return "", err
	}
	return stateOf(out.GetCredential(), e)
}

// AttachCredential implements domain.CredentialDrives.
func (d CredentialDrives) AttachCredential(ctx context.Context, e domain.UpstreamEnrollment) error {
	c, err := d.on(ctx, e.Node)
	if err != nil {
		return err
	}
	for try := range 2 {
		found, err := Databases{c}.drive(ctx, e.DriveID)
		if err != nil {
			return fmt.Errorf("drive: %w", err)
		}
		have := attached(found)
		if readOnly, ok := have[e.WorkloadID]; ok && readOnly && len(have) == 1 && found.GetNodeId() == e.Node {
			return nil
		}
		if len(have) > 0 || found.GetNodeId() != e.Node || try > 0 {
			break
		}
		if err := c.call(ctx, http.MethodPost, path("drives", e.DriveID, "attach"),
			&nexusv1.AttachDriveRequest{VmId: e.WorkloadID, ReadOnly: true}, nil); err != nil {
			return fmt.Errorf("attach the drive: %w", err)
		}
	}
	return fmt.Errorf("the drive with the key isn't read-only in its own VM alone: %w", domain.ErrConflict)
}

// DiscardCredential implements domain.CredentialDrives.
func (d CredentialDrives) DiscardCredential(ctx context.Context, e domain.UpstreamEnrollment) error {
	c, err := d.on(ctx, e.Node)
	if err != nil {
		return err
	}
	ref := e.DriveID
	if ref == "" {
		ref = credentialDrive(e) // it may have been made without an answer
	}
	found, err := Databases{c}.drive(ctx, ref)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("drive: %w", err)
	}
	if found.GetName() != credentialDrive(e) {
		return fmt.Errorf("drive %s isn't that of the enrollment: %w", found.GetId(), domain.ErrConflict)
	}
	err = c.call(ctx, http.MethodPost, path("drives", found.GetId(), "credential", "retire"),
		&nexusv1.RetireDriveCredentialRequest{IdempotencyKey: "retire:" + e.ID, DriveId: found.GetId(), EnrollmentId: e.ID}, nil)
	if err != nil && !errors.Is(err, domain.ErrNotFound) { // it may never have had one
		return fmt.Errorf("retire the credential: %w", err)
	}
	for vm := range attached(found) {
		if err := c.call(ctx, http.MethodPost, path("drives", found.GetId(), "detach")+"?vm_id="+url.QueryEscape(vm), nil, nil); err != nil {
			return again(fmt.Errorf("detach the drive: %w", err))
		}
	}
	if err := c.call(ctx, http.MethodDelete, path("drives", found.GetId()), nil, nil); err != nil && !errors.Is(err, domain.ErrNotFound) {
		return again(fmt.Errorf("remove the drive: %w", err))
	}
	return nil
}
