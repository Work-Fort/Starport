// SPDX-License-Identifier: Apache-2.0

// Package armory reads app catalogs, and downloads the public objects of the images that
// they deliver. It sends no credentials anywhere.
package armory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	armoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/armory/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	maxCatalog = 64 << 20
	// stall is how long a server may send nothing.
	stall = time.Minute
)

// Client implements domain.Catalogs and domain.AdvisoryFeeds.
type Client struct {
	http *http.Client
	dir  string
}

var (
	_ domain.Catalogs      = (*Client)(nil)
	_ domain.AdvisoryFeeds = (*Client)(nil)
)

// New returns a Client that connects with transport, or as usual if that is nil. Objects
// are in dir until they are removed, or where temporary files are if that is empty.
func New(transport http.RoundTripper, dir string) *Client {
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.ResponseHeaderTimeout = stall
		transport = t
	}
	// The place of an object follows from its digest, so nothing leads elsewhere.
	return &Client{dir: dir, http: &http.Client{Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// get returns the body at address, which ends with an error if nothing arrives for a while.
func (c *Client) get(ctx context.Context, address string) (io.ReadCloser, error) {
	in, _, err := c.ask(ctx, address, http.Header{})
	return in, err
}

// errUnchanged is that the body is still the one that the request named.
var errUnchanged = errors.New("it hasn't changed")

// ask is get with headers, and also returns those of the answer.
func (c *Client) ask(ctx context.Context, address string, header http.Header) (io.ReadCloser, http.Header, error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("the address of the catalog is %w", domain.ErrInvalid)
	}
	req.Header = header
	res, err := c.http.Do(req)
	if err != nil {
		cancel()
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err // without the address
		}
		return nil, nil, fmt.Errorf("%w: %w", domain.ErrUnavailable, err)
	}
	if res.StatusCode != http.StatusOK {
		cancel()
		_ = res.Body.Close()
		if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone {
			return nil, nil, domain.ErrNotFound
		}
		if res.StatusCode == http.StatusNotModified && header.Get("If-None-Match") != "" {
			return nil, nil, errUnchanged
		}
		return nil, nil, fmt.Errorf("%w: it answered %d", domain.ErrUnavailable, res.StatusCode)
	}
	return &body{res.Body, cancel, time.AfterFunc(stall, cancel)}, res.Header, nil
}

type body struct {
	io.ReadCloser
	cancel context.CancelFunc
	timer  *time.Timer
}

func (b *body) Read(p []byte) (int, error) {
	b.timer.Reset(stall)
	return b.ReadCloser.Read(p)
}

func (b *body) Close() error {
	b.timer.Stop()
	b.cancel()
	return b.ReadCloser.Close()
}

// Catalog is all that a catalog says.
type Catalog = armoryv1.Catalog

// Catalog reads the catalog at an address.
func (c *Client) Catalog(ctx context.Context, address string) (*Catalog, error) {
	// A cache on the way may have one from before new installs were paused.
	in, _, err := c.ask(ctx, address, http.Header{"Cache-Control": {"no-cache"}})
	if errors.Is(err, domain.ErrNotFound) {
		// That there is no catalog says nothing about the app.
		return nil, fmt.Errorf("the catalog isn't there: %w", domain.ErrUnavailable)
	}
	if err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	catalog := &Catalog{}
	if err := read(in, catalog); err != nil || catalog.GetSchemaVersion() != 1 {
		return nil, fmt.Errorf("the catalog can't be read: %w", domain.ErrUnavailable)
	}
	return catalog, nil
}

// read reads a message and closes in.
func read(in io.ReadCloser, m proto.Message) error {
	defer in.Close() //nolint:errcheck // only read from
	raw, err := io.ReadAll(io.LimitReader(in, maxCatalog+1))
	if err != nil {
		return err
	}
	if len(raw) > maxCatalog {
		return errors.New("it is too large")
	}
	return wire.Unmarshal(raw, m)
}

// Release implements domain.Catalogs.
func (c *Client) Release(ctx context.Context, from domain.CatalogSource, entry string) (domain.CatalogRelease, error) {
	catalog, err := c.Catalog(ctx, from.URL)
	if err != nil {
		return domain.CatalogRelease{}, err
	}
	for _, app := range catalog.GetApps() {
		if app.GetId() != entry {
			continue
		}
		binding := app.GetReleaseArtifacts()
		out := domain.CatalogRelease{EntryDigest: app.GetEntryDigest(), ID: binding.GetReleaseId(), BaseURL: binding.GetArtifactBaseUrl(),
			Paused: app.GetSecurityScan().GetInstallsPaused()}
		for _, p := range binding.GetPlatforms() {
			out.Images = append(out.Images, domain.CatalogImage{Platform: p.GetPlatform(),
				Manifest: domain.Descriptor{MediaType: p.GetManifestMediaType(), Digest: p.GetPlatformManifestDigest(), Size: p.GetManifestSizeBytes()},
				Config:   domain.Descriptor{Digest: p.GetConfigDigest(), Size: p.GetConfigSizeBytes()}})
		}
		return out, nil
	}
	return domain.CatalogRelease{}, fmt.Errorf("the catalog doesn't have the app: %w", domain.ErrNotFound)
}

// file is a checked object on disk.
type file string

func (f file) Open() (io.ReadCloser, error) { return os.Open(string(f)) }

func (f file) Remove() error { return os.Remove(string(f)) }

// Fetch implements domain.Catalogs.
func (c *Client) Fetch(ctx context.Context, base string, d domain.Descriptor, blob bool) (_ domain.Fetched, err error) {
	kind := "manifests"
	if blob {
		kind = "blobs"
	}
	in, err := c.get(ctx, base+"/"+kind+"/sha256/"+d.Hex())
	if err != nil {
		return nil, fmt.Errorf("object %s: %w", d.Digest, err)
	}
	defer in.Close() //nolint:errcheck // only read from
	out, err := os.CreateTemp(c.dir, "starport-import-")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrUnavailable, err)
	}
	defer func() {
		if err = errors.Join(err, out.Close()); err != nil {
			_ = os.Remove(out.Name())
		}
	}()
	sum := sha256.New()
	// One byte more than there may be shows that it is too long.
	size, err := io.Copy(io.MultiWriter(out, sum), io.LimitReader(in, d.Size+1))
	if err != nil {
		return nil, fmt.Errorf("object %s: %w: %w", d.Digest, domain.ErrUnavailable, err)
	}
	if size != d.Size || "sha256:"+hex.EncodeToString(sum.Sum(nil)) != d.Digest {
		return nil, fmt.Errorf("object %s has other bytes: %w", d.Digest, domain.ErrInvalid)
	}
	return file(out.Name()), nil
}
