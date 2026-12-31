// SPDX-License-Identifier: Apache-2.0

// Package factory finds images in Factory and keeps them with pins, and brings there those
// that are imported. It never fetches one to run it: Nexus pulls it from the registry by
// its digest.
package factory

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	timeout = 30 * time.Second
	maxBody = 8 << 20
	// maxPages bounds the search for a pin.
	maxPages = 100
)

// Client implements domain.Registry.
type Client struct {
	settings    domain.SettingsReader
	credentials domain.CredentialSource
	http        *http.Client
	transfers   *http.Client // without a limit for the whole request
}

var _ domain.Registry = (*Client)(nil)

// New returns a Client. It reads the settings and credentials for each call, so
// that new ones are used at once.
func New(settings domain.SettingsReader, credentials domain.CredentialSource) *Client {
	// A redirect could take the credential elsewhere.
	stay := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{settings: settings, credentials: credentials, http: &http.Client{Timeout: timeout, CheckRedirect: stay},
		transfers: &http.Client{CheckRedirect: stay}}
}

// refusal is an answer of Factory other than success. It leaves out the message,
// which isn't Starport's to pass on.
type refusal struct {
	status int
	code   factoryv1.FactoryErrorCode
}

func (e *refusal) Error() string { return fmt.Sprintf("factory answered %d %s", e.status, e.code) }

func (e *refusal) Unwrap() error {
	switch e.status {
	case http.StatusBadRequest:
		return domain.ErrInvalid
	case http.StatusForbidden:
		return domain.ErrPermissionDenied
	case http.StatusNotFound:
		return domain.ErrNotFound
	}
	// Also 401: Starport's credential isn't valid, which says nothing about the
	// installation. And 409: a pin or the garbage collection changed meanwhile.
	return domain.ErrUnavailable
}

func isCode(err error, code factoryv1.FactoryErrorCode) bool {
	var r *refusal
	return errors.As(err, &r) && r.code == code
}

// call sends in with a credential and reads the answer into out.
func (c *Client) call(ctx context.Context, credential, method, path string, in, out proto.Message) error {
	settings, err := c.settings.Settings(ctx)
	if err != nil {
		return err
	}
	secret, err := c.credentials.Credential(ctx, credential)
	if err != nil {
		return err
	}
	var body io.Reader
	if in != nil {
		raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(settings.FactoryURL, "/")+"/api/v1"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+string(secret.Bytes()))
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("factory: %w: %w", domain.ErrUnavailable, err)
	}
	defer res.Body.Close() //nolint:errcheck // only read from
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	if err != nil {
		return fmt.Errorf("factory: %w: %w", domain.ErrUnavailable, err)
	}
	read := protojson.UnmarshalOptions{DiscardUnknown: true}
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusCreated {
		var e factoryv1.FactoryError
		_ = read.Unmarshal(raw, &e) // a proxy may have answered; the status says enough
		return &refusal{res.StatusCode, e.GetCode()}
	}
	if err := read.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("factory: %w: the answer can't be read", domain.ErrUnavailable)
	}
	return nil
}

func repository(id string) string { return "/repositories/" + url.PathEscape(id) }

// PullRef implements domain.Registry. It uses the credential that can only read.
func (c *Client) PullRef(ctx context.Context, e domain.Enrollment, image domain.ImageRef) (string, error) {
	if err := image.Check("image"); err != nil {
		return "", err
	}
	settings, err := c.settings.Settings(ctx)
	if err != nil {
		return "", err
	}
	var found factoryv1.ImageManifest
	if err := c.call(ctx, e.PullCredential, http.MethodGet, repository(image.Repository)+"/images/"+image.Digest, nil, &found); err != nil {
		return "", err
	}
	// The digest is ours, not the answer's: it is what the runtime checks.
	if found.GetDigest() != image.Digest || found.GetImageRepoId() != image.Repository || found.GetFullName() == "" ||
		strings.ContainsAny(found.GetFullName(), "@: ") {
		return "", fmt.Errorf("factory answered with another image: %w", domain.ErrConflict)
	}
	return settings.RegistryHost + "/" + found.GetFullName() + "@" + image.Digest, nil
}

func kind(p domain.Pin) factoryv1.ImagePinKind {
	if p.Purpose == domain.PinRollback {
		return factoryv1.ImagePinKind_IMAGE_PIN_KIND_ROLLBACK
	}
	return factoryv1.ImagePinKind_IMAGE_PIN_KIND_DEPLOYED
}

// find returns the pin with a name, or nil.
func (c *Client) find(ctx context.Context, e domain.Enrollment, repo, name string) (*factoryv1.ImagePin, error) {
	token := ""
	for range maxPages {
		var page factoryv1.ListPinsResponse
		query := url.Values{"page_size": {"200"}}
		if token != "" {
			query.Set("page_token", token)
		}
		if err := c.call(ctx, e.PinCredential, http.MethodGet, repository(repo)+"/pins?"+query.Encode(), nil, &page); err != nil {
			return nil, err
		}
		for _, p := range page.GetPins() {
			if p.GetPinName() == name {
				return p, nil
			}
		}
		if token = page.GetNextPageToken(); token == "" {
			return nil, nil
		}
	}
	return nil, fmt.Errorf("factory has too many pins: %w", domain.ErrUnavailable)
}

// EnsurePin implements domain.Registry. It looks at what is there first, so it
// doesn't matter if the answer to an earlier call was lost.
func (c *Client) EnsurePin(ctx context.Context, e domain.Enrollment, p domain.Pin) (int64, error) {
	name := p.PinName(e.PinPrefix)
	before, err := c.find(ctx, e, p.Image.Repository, name)
	if err != nil {
		return 0, err
	}
	var after factoryv1.ImagePin
	pins := repository(p.Image.Repository) + "/pins"
	switch {
	case before == nil:
		// A key is only good for one attempt: repeated after the pin was deleted it
		// would give the old answer, and no pin.
		err = c.call(ctx, e.PinCredential, http.MethodPost, pins, &factoryv1.CreatePinRequest{
			IdempotencyKey: "starport-" + rand.Text(), PinName: name, Digest: p.Image.Digest, Kind: kind(p)}, &after)
	case before.GetDigest() == p.Image.Digest && before.GetKind() == kind(p):
		return before.GetRevision(), nil
	default:
		err = c.call(ctx, e.PinCredential, http.MethodPut, pins+"/"+name, &factoryv1.UpdatePinRequest{
			Digest: p.Image.Digest, Kind: kind(p), ExpectedRevision: before.GetRevision()}, &after)
	}
	if err != nil {
		return 0, err
	}
	if after.GetPinName() != name || after.GetDigest() != p.Image.Digest || after.GetRevision() < 1 {
		return 0, fmt.Errorf("factory answered with another pin: %w", domain.ErrUnavailable)
	}
	return after.GetRevision(), nil
}

// RemovePin implements domain.Registry.
func (c *Client) RemovePin(ctx context.Context, e domain.Enrollment, p domain.Pin) error {
	name := p.PinName(e.PinPrefix)
	before, err := c.find(ctx, e, p.Image.Repository, name)
	if err != nil || before == nil {
		return err
	}
	err = c.call(ctx, e.PinCredential, http.MethodPost, repository(p.Image.Repository)+"/pins/"+name+"/delete",
		&factoryv1.DeletePinRequest{ExpectedRevision: before.GetRevision()}, &factoryv1.DeletePinResponse{})
	if isCode(err, factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_PIN_NOT_FOUND) {
		return nil
	}
	return err
}
