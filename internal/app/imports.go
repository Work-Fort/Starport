// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	// importGrace is how long a pass of the reconciler waits for an import. A longer one
	// goes on by itself, so that it doesn't hold up the other installations.
	importGrace = 2 * time.Second
	// maxTransfers is how many imports run at once: each needs memory and bandwidth.
	maxTransfers = 2
	// maxHeld is how much of the layers an import has in memory at once. Those that fit are
	// checked before anything is uploaded. Larger ones go straight from the catalog to Factory.
	maxHeld = 8 << 20
	// pauseTimeout is how long a request waits for a catalog to say whether installs are paused.
	pauseTimeout = 10 * time.Second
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

// unpaused fails with ErrInstallsPaused if the catalog of an app in c pauses its new installs.
// The entry with the digest have is installed already, and may be rolled out again.
//
// If the catalog can't say, c goes on. The images of an import aren't copied before the worker
// has asked it again and got an answer. A release that only names its catalog
// gets nothing from there, and could leave the name out.
func (m *Importer) unpaused(ctx context.Context, c domain.Change, have string) error {
	type app struct{ catalog, entry, digest, field string }
	var apps []app
	for n, a := range c.Imports {
		apps = append(apps, app{a.Catalog, a.Entry, a.EntryDigest, domain.ImportField(n, "entry_digest")})
	}
	if from := c.Release.Catalog; from != nil && len(apps) == 0 && from.ID != "" && from.Entry != "" {
		apps = append(apps, app{from.ID, from.Entry, from.Digest, "release.catalog_source.entry_digest"})
	}
	apps = slices.DeleteFunc(apps, func(a app) bool { return have != "" && a.digest == have })
	if len(apps) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, pauseTimeout)
	defer cancel()
	sources, err := m.sources(ctx)
	if err != nil {
		slog.Warn("whether installs are paused isn't known", "err", err)
		return nil
	}
	asked := map[[2]string]bool{}
	for _, a := range apps {
		source, ok := sources[a.catalog]
		if key := [2]string{a.catalog, a.entry}; !ok || asked[key] {
			continue
		} else {
			asked[key] = true
		}
		paused, err := m.catalogs.Paused(ctx, source, a.entry)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			slog.Warn("whether installs are paused isn't known", "catalog", a.catalog, "err", err)
		}
		if paused {
			return domain.InstallsPaused(a.field)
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

// ensure has the imports of op done. The entry with the digest have is installed already, so
// it doesn't matter whether new installs of it are paused. It fails with ErrNotReady while they go on.
func (m *Importer) ensure(ctx context.Context, op domain.Operation, have string, e domain.Enrollment, fence func(context.Context) error) error {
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
				t.err = m.transfer(inner, op.Imports, have, e, fence)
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
	base     string // where the missing blobs are
	missing  []domain.Descriptor
}

// objects are those that an import needs from catalogs.
type objects struct {
	sizes map[string]int64  // by digest
	held  map[string][]byte // the content of those that are in memory, all checked
	room  int64             // for more layers
}

// add records an object that is needed.
func (o *objects) add(d domain.Descriptor) error {
	if size, ok := o.sizes[d.Digest]; ok && size != d.Size {
		return fmt.Errorf("two manifests disagree about a size: %w", domain.ErrInvalid)
	}
	o.sizes[d.Digest] = d.Size
	return nil
}

// transfer checks the images of all imports before it uploads anything of the first one, but
// for the content of large layers: that is checked on its way. Until every blob of every image
// was, no manifest is uploaded, so Factory gets none of the images.
func (m *Importer) transfer(ctx context.Context, imports []domain.ArtifactImport, have string, e domain.Enrollment, fence func(context.Context) error) error {
	sources, err := m.sources(ctx)
	if err != nil {
		return err
	}
	needed := &objects{sizes: map[string]int64{}, held: map[string][]byte{}, room: maxHeld}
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
			if a.EntryDigest != have {
				// The catalog may be an old copy, so the Armory is asked too.
				paused, err := m.catalogs.Paused(ctx, source, a.Entry)
				if err != nil {
					return misfit(n, fmt.Errorf("look whether installs are paused: %w", err))
				}
				release.Paused = release.Paused || paused
			}
			releases[key] = release
		}
		if release.Paused && a.EntryDigest != have {
			return domain.InstallsPaused(domain.ImportField(n, "entry_digest"))
		}
		image, err := release.Find(n, a)
		if err != nil {
			return err
		}
		p, err := m.prepare(ctx, n, a, image, release.BaseURL, e, needed)
		if err != nil {
			return misfit(n, err)
		}
		if p != nil {
			pushes = append(pushes, *p)
		}
	}
	uploaded := map[[2]string]bool{}
	for _, p := range pushes {
		for _, d := range p.missing {
			key := [2]string{p.image.Repository, d.Digest}
			if uploaded[key] {
				continue
			}
			if err := fence(ctx); err != nil {
				return err
			}
			if err := m.upload(ctx, e, p, d, needed); err != nil {
				return misfit(p.n, fmt.Errorf("upload a blob: %w", err))
			}
			uploaded[key] = true
		}
	}
	for _, p := range pushes {
		if err := fence(ctx); err != nil {
			return err
		}
		if err := m.images.PushManifest(ctx, e, p.image, p.manifest.MediaType, p.raw); err != nil {
			return misfit(p.n, fmt.Errorf("upload the manifest: %w", err))
		}
	}
	return nil
}

// prepare finds out what Factory lacks of an image, and downloads and checks all of that but
// large layers. It returns nil if that is nothing.
func (m *Importer) prepare(ctx context.Context, n int, a domain.ArtifactImport, image domain.CatalogImage, base string, e domain.Enrollment, needed *objects) (*push, error) {
	repo := a.Image.Repository
	raw, err := m.images.Manifest(ctx, e, a.Image)
	there := err == nil
	if errors.Is(err, domain.ErrNotFound) {
		raw, err = m.document(ctx, base, image.Manifest, false, needed)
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
			if err := needed.add(d); err != nil {
				return nil, fmt.Errorf("blob: %w", err)
			}
		}
		if i > 0 {
			if _, held := needed.held[d.Digest]; !found && !held && d.Size <= needed.room {
				if _, err := m.document(ctx, base, d, true, needed); err != nil {
					return nil, fmt.Errorf("blob: %w", err)
				}
				needed.room -= d.Size
			}
			continue
		}
		// The config is first, so an image for another platform isn't downloaded.
		var config []byte
		if found {
			config, err = m.images.Blob(ctx, e, repo, d)
		} else {
			config, err = m.document(ctx, base, d, true, needed)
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
	return &push{n: n, image: a.Image, manifest: manifest, raw: raw, base: base, missing: missing}, nil
}

// document returns the content of a small object, which stays in memory.
func (m *Importer) document(ctx context.Context, base string, d domain.Descriptor, blob bool, needed *objects) ([]byte, error) {
	if err := needed.add(d); err != nil {
		return nil, err
	}
	if content, ok := needed.held[d.Digest]; ok {
		return content, nil
	}
	in, err := m.catalogs.Fetch(ctx, base, d, blob)
	if err != nil {
		return nil, err
	}
	defer in.Close() //nolint:errcheck // only read from
	content, err := io.ReadAll(in)
	if err != nil {
		return nil, err
	}
	needed.held[d.Digest] = content
	return content, nil
}

// upload brings a blob to Factory, from memory or straight from the catalog.
func (m *Importer) upload(ctx context.Context, e domain.Enrollment, p push, d domain.Descriptor, needed *objects) error {
	if content, ok := needed.held[d.Digest]; ok {
		return m.images.PushBlob(ctx, e, p.image.Repository, d, bytes.NewReader(content))
	}
	in, err := m.catalogs.Fetch(ctx, p.base, d, true)
	if err != nil {
		return err
	}
	defer in.Close() //nolint:errcheck // only read from
	content := &watched{in: in}
	err = m.images.PushBlob(ctx, e, p.image.Repository, d, content)
	switch end := content.ended(); {
	case end != nil && !errors.Is(end, io.EOF):
		return end // why the upload failed: Factory only knows that it was cut off
	case err == nil && end == nil:
		return fmt.Errorf("factory took a blob before it was checked: %w", domain.ErrUnavailable)
	}
	return err
}

// watched remembers how its content ended. An upload can fail while it is still being read.
type watched struct {
	in  io.Reader
	mu  sync.Mutex
	end error
}

func (w *watched) Read(p []byte) (int, error) {
	n, err := w.in.Read(p)
	if err != nil {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.end == nil {
			w.end = err
		}
	}
	return n, err
}

func (w *watched) ended() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.end
}
