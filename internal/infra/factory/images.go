// SPDX-License-Identifier: Apache-2.0

package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	// stall is how long an upload may make no progress.
	stall = time.Minute
	// noUpload names an upload that doesn't exist, to ask whether the repository takes any.
	noUpload = "starport-may-write"
	// unknownUpload is what Factory calls it if so.
	unknownUpload = "BLOB_UPLOAD_UNKNOWN"
	// unknownBlob refuses a manifest without one of its blobs.
	unknownBlob = "MANIFEST_BLOB_UNKNOWN"
)

var _ domain.ImageStore = (*Client)(nil)

// target is a repository in the registry, with a token for it that is good for minutes.
type target struct {
	*Client
	base  *url.URL // of the registry
	name  string
	token string
}

// images returns the repository for the enrollment's push credential.
func (c *Client) images(ctx context.Context, e domain.Enrollment, repo string) (*target, error) {
	if e.PushCredential == "" {
		return nil, fmt.Errorf("the enrollment has no credential to push with: %w", domain.ErrPermissionDenied)
	}
	var found factoryv1.ImageRepository
	err := c.call(ctx, e.PushCredential, http.MethodGet, repository(repo), nil, &found)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, fmt.Errorf("no such repository: %w", domain.ErrPermissionDenied)
	}
	if err != nil {
		return nil, err
	}
	if found.GetImageRepoId() != repo || found.GetFullName() == "" || strings.ContainsAny(found.GetFullName(), "@:?#% ") {
		return nil, fmt.Errorf("factory answered with another repository: %w", domain.ErrUnavailable)
	}
	settings, err := c.settings.Settings(ctx)
	if err != nil {
		return nil, err
	}
	base, err := url.Parse(strings.TrimSuffix(settings.FactoryURL, "/") + "/v2/")
	if err != nil {
		return nil, fmt.Errorf("factory_url is %w", domain.ErrInvalid)
	}
	secret, err := c.credentials.Credential(ctx, e.PushCredential)
	if err != nil {
		return nil, err
	}
	t := &target{Client: c, base: base, name: found.GetFullName(), token: string(secret.Bytes())}
	// Factory puts only what is granted into the token.
	res, err := t.send(ctx, http.MethodGet, "token?"+url.Values{"scope": {"repository:" + t.name + ":pull,push"}}.Encode(), nil, 0, "")
	if err != nil {
		return nil, err
	}
	var token struct {
		Token string `json:"token"`
	}
	raw, err := read(res)
	if err == nil && res.StatusCode == http.StatusOK {
		err = json.Unmarshal(raw, &token)
	}
	if err != nil || token.Token == "" {
		// Also 401: Starport's credential isn't valid, which says nothing about the repository.
		return nil, fmt.Errorf("factory gave no token, but %d: %w", res.StatusCode, domain.ErrUnavailable)
	}
	t.token = token.Token
	return t, nil
}

func read(res *http.Response) ([]byte, error) {
	defer res.Body.Close() //nolint:errcheck // only read from
	raw, err := io.ReadAll(io.LimitReader(res.Body, domain.MaxDocument+1))
	if err != nil || len(raw) > domain.MaxDocument {
		return nil, fmt.Errorf("factory's answer was cut off: %w", domain.ErrUnavailable)
	}
	return raw, nil
}

// progress ends a request whose body isn't read any more.
type progress struct {
	io.Reader
	timer *time.Timer
}

func (p progress) Read(b []byte) (int, error) {
	p.timer.Reset(stall)
	return p.Reader.Read(b)
}

// closing ends the context of a request with its answer.
type closing struct {
	io.ReadCloser
	end func()
}

func (c closing) Close() error {
	defer c.end()
	return c.ReadCloser.Close()
}

// send calls the registry at ref, which is relative to /v2/ unless Factory gave it.
func (t *target) send(ctx context.Context, method, ref string, body io.Reader, size int64, mediaType string) (*http.Response, error) {
	to, err := t.base.Parse(ref)
	if err != nil || to.Host != t.base.Host || to.Scheme != t.base.Scheme {
		return nil, fmt.Errorf("factory leads elsewhere: %w", domain.ErrUnavailable)
	}
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(stall, cancel)
	end := func() { timer.Stop(); cancel() }
	if body != nil {
		body = progress{body, timer}
	}
	req, err := http.NewRequestWithContext(ctx, method, to.String(), body)
	if err != nil {
		end()
		return nil, err
	}
	req.ContentLength = size
	if t.token != "" {
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	if mediaType != "" {
		req.Header.Set("Content-Type", mediaType)
	}
	res, err := t.transfers.Do(req)
	if err != nil {
		end()
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err // without the address, which may be a link that gives access
		}
		return nil, fmt.Errorf("factory: %w: %w", domain.ErrUnavailable, err)
	}
	res.Body = closing{res.Body, end}
	return res, nil
}

// refused is the error of an answer that isn't the one that was wanted.
func refused(res *http.Response) error {
	raw, _ := read(res)
	var out struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	_ = json.Unmarshal(raw, &out) // the status says enough
	code := ""
	if len(out.Errors) > 0 {
		code = out.Errors[0].Code
	}
	kind := domain.ErrUnavailable
	switch {
	case code == unknownBlob: // it was removed meanwhile, so it is uploaded next time
	case res.StatusCode == http.StatusUnauthorized, res.StatusCode == http.StatusForbidden: // the token is new, so it lacks the grant
		kind = domain.ErrPermissionDenied
	case res.StatusCode == http.StatusNotFound:
		kind = domain.ErrNotFound
	case res.StatusCode == http.StatusBadRequest, res.StatusCode == http.StatusRequestEntityTooLarge:
		kind = domain.ErrInvalid
	}
	return &registryRefusal{res.StatusCode, code, kind}
}

type registryRefusal struct {
	status int
	code   string
	kind   error
}

func (e *registryRefusal) Error() string {
	return fmt.Sprintf("the registry answered %d %.40q", e.status, e.code)
}

func (e *registryRefusal) Unwrap() error { return e.kind }

// CheckWritable implements domain.ImageStore. It asks for the state of an upload, which
// needs the same permission as to start one.
func (c *Client) CheckWritable(ctx context.Context, e domain.Enrollment, repo string) error {
	t, err := c.images(ctx, e, repo)
	if err != nil {
		return err
	}
	res, err := t.send(ctx, http.MethodGet, t.name+"/blobs/uploads/"+noUpload, nil, 0, "")
	if err != nil {
		return err
	}
	err = refused(res)
	var answer *registryRefusal
	switch {
	case errors.As(err, &answer) && answer.code == unknownUpload:
		return nil
	case errors.Is(err, domain.ErrPermissionDenied):
		return err
	}
	return fmt.Errorf("factory doesn't say whether the repository takes uploads: %w", domain.ErrUnavailable)
}

// HasBlob implements domain.ImageStore.
func (c *Client) HasBlob(ctx context.Context, e domain.Enrollment, repo string, d domain.Descriptor) (bool, error) {
	t, err := c.images(ctx, e, repo)
	if err != nil {
		return false, err
	}
	return t.has(ctx, d)
}

func (t *target) has(ctx context.Context, d domain.Descriptor) (bool, error) {
	res, err := t.send(ctx, http.MethodHead, t.name+"/blobs/"+d.Digest, nil, 0, "")
	if err != nil {
		return false, err
	}
	switch {
	case res.StatusCode == http.StatusNotFound:
		return false, res.Body.Close()
	case res.StatusCode != http.StatusOK:
		return false, refused(res)
	case res.ContentLength >= 0 && res.ContentLength != d.Size:
		_ = res.Body.Close()
		return false, fmt.Errorf("blob %s has another size: %w", d.Digest, domain.ErrInvalid)
	}
	return true, res.Body.Close()
}

// document reads a small object, and checks its digest.
func (c *Client) document(ctx context.Context, e domain.Enrollment, repo, path, digest string) ([]byte, error) {
	t, err := c.images(ctx, e, repo)
	if err != nil {
		return nil, err
	}
	res, err := t.send(ctx, http.MethodGet, t.name+path+digest, nil, 0, "")
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusTemporaryRedirect {
		_ = res.Body.Close()
		if res, err = t.follow(ctx, res.Header.Get("Location")); err != nil {
			return nil, err
		}
	}
	if res.StatusCode != http.StatusOK {
		return nil, refused(res)
	}
	raw, err := read(res)
	if err != nil {
		return nil, err
	}
	if domain.DigestOf(raw) != digest {
		return nil, fmt.Errorf("factory answered with another object: %w", domain.ErrUnavailable)
	}
	return raw, nil
}

// follow gets a blob from the storage where Factory keeps it. The link is all that takes:
// nobody but Factory gets the token.
func (t *target) follow(ctx context.Context, link string) (*http.Response, error) {
	to, err := url.Parse(link)
	if err != nil || to.Host == "" || to.Scheme != "https" && to.Scheme != t.base.Scheme {
		return nil, fmt.Errorf("factory leads nowhere: %w", domain.ErrUnavailable)
	}
	storage := &target{Client: t.Client, base: to}
	res, err := storage.send(ctx, http.MethodGet, link, nil, 0, "")
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		return nil, fmt.Errorf("factory's storage answered %d: %w", res.StatusCode, domain.ErrUnavailable)
	}
	return res, nil
}

// Manifest implements domain.ImageStore.
func (c *Client) Manifest(ctx context.Context, e domain.Enrollment, image domain.ImageRef) ([]byte, error) {
	return c.document(ctx, e, image.Repository, "/manifests/", image.Digest)
}

// Blob implements domain.ImageStore.
func (c *Client) Blob(ctx context.Context, e domain.Enrollment, repo string, d domain.Descriptor) ([]byte, error) {
	return c.document(ctx, e, repo, "/blobs/", d.Digest)
}

// PushBlob implements domain.ImageStore. Factory checks the digest again.
func (c *Client) PushBlob(ctx context.Context, e domain.Enrollment, repo string, d domain.Descriptor, content io.Reader) error {
	t, err := c.images(ctx, e, repo)
	if err != nil {
		return err
	}
	res, err := t.send(ctx, http.MethodPost, t.name+"/blobs/uploads/", nil, 0, "")
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusAccepted {
		return refused(res)
	}
	_ = res.Body.Close()
	to, err := url.Parse(res.Header.Get("Location"))
	if err != nil || to.Path == "" {
		return fmt.Errorf("factory doesn't say where to upload: %w", domain.ErrUnavailable)
	}
	query := to.Query()
	query.Set("digest", d.Digest)
	to.RawQuery = query.Encode()
	if d.Size == 0 {
		content = nil // else the length would be unknown
	}
	return t.put(ctx, to.String(), content, d.Size, "application/octet-stream")
}

// PushManifest implements domain.ImageStore.
func (c *Client) PushManifest(ctx context.Context, e domain.Enrollment, image domain.ImageRef, mediaType string, raw []byte) error {
	t, err := c.images(ctx, e, image.Repository)
	if err != nil {
		return err
	}
	return t.put(ctx, t.name+"/manifests/"+image.Digest, bytes.NewReader(raw), int64(len(raw)), mediaType)
}

func (t *target) put(ctx context.Context, ref string, body io.Reader, size int64, mediaType string) error {
	res, err := t.send(ctx, http.MethodPut, ref, body, size, mediaType)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusCreated {
		return refused(res)
	}
	return res.Body.Close()
}
