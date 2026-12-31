// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	// importGrace is how long a pass of the reconciler waits for an import. A longer one
	// goes on by itself, so that it doesn't hold up the other installations.
	importGrace = 2 * time.Second
	// maxTransfers is how many imports run at once: each needs disk space for what it copies.
	maxTransfers = 2
)

// Importer copies images from catalogs to Factory, but only those that a request asks for
// with a domain.ArtifactImport. It keeps nothing that matters in memory: one that was cut
// off starts again, and leaves out what Factory has by then.
type Importer struct {
	approvals domain.CatalogApprovals
	catalogs  domain.Catalogs
	images    domain.ImageStore
	slots     chan struct{}

	mu      sync.Mutex
	running map[domain.InstallationID]*transfer
	all     sync.WaitGroup
}

// transfer has the imports of one operation done.
type transfer struct {
	op   domain.OperationID
	stop context.CancelFunc
	done chan struct{}
	err  error // once done is closed
}

// NewImporter returns an Importer.
func NewImporter(approvals domain.CatalogApprovals, catalogs domain.Catalogs, images domain.ImageStore) *Importer {
	return &Importer{approvals: approvals, catalogs: catalogs, images: images, slots: make(chan struct{}, maxTransfers),
		running: map[domain.InstallationID]*transfer{}}
}

// Wait returns once no import runs any more. They end with the context they were started in.
func (m *Importer) Wait() {
	if m != nil {
		m.all.Wait()
	}
}

func refusedImport(n int, member, problem string) error {
	return &domain.FieldError{Field: domain.ImportField(n, member), Problem: problem, Kind: domain.ErrPermissionDenied}
}

func (m *Importer) sources(ctx context.Context) (map[string]domain.CatalogSource, error) {
	list, err := m.approvals.CatalogSources(ctx)
	if err != nil {
		return nil, unavailable(err)
	}
	out := map[string]domain.CatalogSource{}
	for _, s := range list {
		out[s.ID] = s
	}
	return out, nil
}

// approved checks that the Fort approves the catalog of each import.
func (m *Importer) approved(ctx context.Context, imports []domain.ArtifactImport) error {
	if m == nil {
		return fmt.Errorf("this Starport doesn't import: %w", domain.ErrUnavailable)
	}
	sources, err := m.sources(ctx)
	if err != nil {
		return err
	}
	for n, a := range imports {
		if _, ok := sources[a.Catalog]; !ok && a.NamesCatalog() {
			return refusedImport(n, "catalog_id", "the Fort doesn't approve this catalog")
		}
	}
	return nil
}

// writable checks that images may be written where each import wants to.
func (m *Importer) writable(ctx context.Context, e domain.Enrollment, imports []domain.ArtifactImport) error {
	var checked []string
	for n, a := range imports {
		if !a.NamesRepository() || slices.Contains(checked, a.Image.Repository) {
			continue
		}
		err := m.images.CheckWritable(ctx, e, a.Image.Repository)
		if errors.Is(err, domain.ErrPermissionDenied) {
			// Whether there is such a repository isn't said.
			return refusedImport(n, "target_image_repo_id", "images can't be imported to this repository")
		}
		if err != nil {
			return unavailable(err)
		}
		checked = append(checked, a.Image.Repository)
	}
	return nil
}

// ensure has the imports of op done. It fails with ErrNotReady while they go on.
func (m *Importer) ensure(ctx context.Context, op domain.Operation, e domain.Enrollment, fence func(context.Context) error) error {
	if m == nil {
		return fmt.Errorf("this Starport doesn't import: %w", domain.ErrUnavailable)
	}
	m.mu.Lock()
	t := m.running[op.InstallationID]
	if t == nil || t.op != op.ID {
		if t != nil {
			t.stop() // of an operation that was superseded
		}
		inner, stop := context.WithCancel(ctx)
		t = &transfer{op: op.ID, stop: stop, done: make(chan struct{})}
		m.running[op.InstallationID] = t
		m.all.Go(func() {
			defer close(t.done)
			defer stop()
			select {
			case m.slots <- struct{}{}:
				defer func() { <-m.slots }()
				t.err = m.transfer(inner, op.Imports, e, fence)
			case <-inner.Done():
				t.err = inner.Err()
			}
		})
	}
	m.mu.Unlock()
	timer := time.NewTimer(importGrace)
	defer timer.Stop()
	select {
	case <-t.done:
	case <-timer.C:
		return domain.ErrNotReady
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running[op.InstallationID] == t {
		delete(m.running, op.InstallationID)
	}
	return t.err
}

// misfit is the error of an import whose image isn't there or isn't what was asked for.
// Other errors stay as they are.
func misfit(n int, err error) error {
	var known *domain.FieldError
	switch {
	case err == nil || errors.As(err, &known) || errors.Is(err, domain.ErrUnavailable):
		return err
	case errors.Is(err, domain.ErrPermissionDenied):
		return refusedImport(n, "target_image_repo_id", "images can't be imported to this repository")
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrInvalid):
		return &domain.FieldError{Field: domain.ImportField(n, "platform_manifest_digest"), Problem: err.Error(), Kind: domain.ErrInvalid}
	}
	return err
}

// push is an image that was checked, and what Factory lacks of it.
type push struct {
	n        int // of the import
	image    domain.ImageRef
	manifest domain.ImageManifest
	raw      []byte
	missing  []domain.Descriptor
}

// fetched are the objects that were downloaded, by digest.
type fetched map[string]struct {
	domain.Fetched
	size int64
}

// transfer checks the images of all imports before it uploads anything of the first one.
func (m *Importer) transfer(ctx context.Context, imports []domain.ArtifactImport, e domain.Enrollment, fence func(context.Context) error) (err error) {
	sources, err := m.sources(ctx)
	if err != nil {
		return err
	}
	have := fetched{}
	defer func() {
		for _, f := range have {
			err = errors.Join(err, f.Remove())
		}
	}()
	releases := map[[2]string]domain.CatalogRelease{}
	var pushes []push
	for n, a := range imports {
		source, ok := sources[a.Catalog]
		if !ok {
			return refusedImport(n, "catalog_id", "the Fort doesn't approve this catalog any more")
		}
		key := [2]string{a.Catalog, a.Entry}
		release, known := releases[key]
		if !known {
			if release, err = m.catalogs.Release(ctx, source, a.Entry); err != nil {
				return misfit(n, fmt.Errorf("find the app: %w", err))
			}
			releases[key] = release
		}
		image, err := release.Find(n, a)
		if err != nil {
			return err
		}
		p, err := m.prepare(ctx, n, a, image, release.BaseURL, e, have)
		if err != nil {
			return misfit(n, err)
		}
		if p != nil {
			pushes = append(pushes, *p)
		}
	}
	for _, p := range pushes {
		for _, d := range p.missing {
			if err := fence(ctx); err != nil {
				return err
			}
			if err := m.upload(ctx, e, p.image.Repository, d, have); err != nil {
				return misfit(p.n, fmt.Errorf("upload a blob: %w", err))
			}
		}
		if err := fence(ctx); err != nil {
			return err
		}
		if err := m.images.PushManifest(ctx, e, p.image, p.manifest.MediaType, p.raw); err != nil {
			return misfit(p.n, fmt.Errorf("upload the manifest: %w", err))
		}
	}
	return nil
}

// prepare downloads and checks what Factory lacks of an image. It returns nil if that is
// nothing.
func (m *Importer) prepare(ctx context.Context, n int, a domain.ArtifactImport, image domain.CatalogImage, base string, e domain.Enrollment, have fetched) (*push, error) {
	repo := a.Image.Repository
	raw, err := m.images.Manifest(ctx, e, a.Image)
	there := err == nil
	if errors.Is(err, domain.ErrNotFound) {
		raw, err = m.document(ctx, base, image.Manifest, false, have)
	}
	if err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	manifest, err := image.ReadManifest(n, raw)
	if err != nil {
		return nil, err
	}
	var missing []domain.Descriptor
	for i, d := range manifest.Blobs() {
		found := there
		if !there {
			if found, err = m.images.HasBlob(ctx, e, repo, d); err != nil {
				return nil, fmt.Errorf("look for a blob: %w", err)
			}
		}
		if !found {
			missing = append(missing, d)
			if err := m.fetch(ctx, base, d, true, have); err != nil {
				return nil, fmt.Errorf("blob: %w", err)
			}
		}
		if i > 0 {
			continue
		}
		// The config is first, so an image for another platform isn't downloaded.
		var config []byte
		if found {
			config, err = m.images.Blob(ctx, e, repo, d)
		} else {
			config, err = m.document(ctx, base, d, true, have)
		}
		if err != nil {
			return nil, fmt.Errorf("config: %w", err)
		}
		if err := a.CheckConfig(n, config); err != nil {
			return nil, err
		}
	}
	if there {
		return nil, nil
	}
	return &push{n: n, image: a.Image, manifest: manifest, raw: raw, missing: missing}, nil
}

// fetch downloads an object, unless it is there already.
func (m *Importer) fetch(ctx context.Context, base string, d domain.Descriptor, blob bool, have fetched) error {
	if f, ok := have[d.Digest]; ok {
		if f.size != d.Size {
			return fmt.Errorf("two manifests disagree about a size: %w", domain.ErrInvalid)
		}
		return nil
	}
	f, err := m.catalogs.Fetch(ctx, base, d, blob)
	if err != nil {
		return err
	}
	have[d.Digest] = struct {
		domain.Fetched
		size int64
	}{f, d.Size}
	return nil
}

// document fetches a small object and returns its content.
func (m *Importer) document(ctx context.Context, base string, d domain.Descriptor, blob bool, have fetched) (content []byte, err error) {
	if err := m.fetch(ctx, base, d, blob, have); err != nil {
		return nil, err
	}
	r, err := have[d.Digest].Open()
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	return io.ReadAll(io.LimitReader(r, domain.MaxDocument))
}

func (m *Importer) upload(ctx context.Context, e domain.Enrollment, repo string, d domain.Descriptor, have fetched) (err error) {
	r, err := have[d.Digest].Open()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	return m.images.PushBlob(ctx, e, repo, d, r)
}
