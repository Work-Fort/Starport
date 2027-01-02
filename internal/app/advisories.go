// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

// AdvisoryInterval is how often the advisories of each catalog are read.
const AdvisoryInterval = 15 * time.Minute

// running is what the warnings about an installation go by: what it runs, or ran before it was
// stopped, or else what it was last asked to run.
func running(ctx context.Context, store domain.InstallationReader, i domain.Installation) (domain.Provenance, error) {
	var r domain.Revision
	var err error
	if i.ActiveRevision != "" {
		r, err = store.Revision(ctx, i.ActiveRevision)
	} else {
		r, err = store.LatestRevision(ctx, i.ID)
	}
	if errors.Is(err, domain.ErrNotFound) {
		err = nil // nothing is known
	}
	return r.Release.Provenance(), err
}

// installed is the digest of the catalog entry that an installation has reached, or empty. A
// rollout of the same one is no new install.
func installed(ctx context.Context, store domain.InstallationReader, i domain.Installation) (string, error) {
	if i.ActiveRevision == "" {
		return "", nil
	}
	p, err := running(ctx, store, i)
	return p.EntryDigest, err
}

// AdvisoryWatcher reads the security advisories of the catalogs that the Fort approves, and
// tells operators about those that are about an installation. It does so by itself, whether
// or not anyone looks at the apps. What is installed is compared here and never sent: each
// catalog is asked for the same file, whatever there is from it.
//
// It changes no installation.
type AdvisoryWatcher struct {
	approvals domain.CatalogApprovals
	feeds     domain.AdvisoryFeeds
	store     domain.AdvisoryStore
	now       func() time.Time
	log       *slog.Logger // where operators look
	tried     time.Time    // by the clock on the wall
	seen      time.Time
	failed    bool
}

// NewAdvisoryWatcher returns an AdvisoryWatcher.
func NewAdvisoryWatcher(approvals domain.CatalogApprovals, feeds domain.AdvisoryFeeds, store domain.AdvisoryStore, now func() time.Time, log *slog.Logger) *AdvisoryWatcher {
	return &AdvisoryWatcher{approvals: approvals, feeds: feeds, store: store, now: now, log: log}
}

// Run looks at the clock now and then every tick, until ctx ends.
func (w *AdvisoryWatcher) Run(ctx context.Context, tick time.Duration) {
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		w.Tick(ctx, tick)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick passes if it is time: at first, every AdvisoryInterval, and right after the machine
// slept, which shows in that more time went by than between two ticks. After a failure it
// tries again at the next one.
func (w *AdvisoryWatcher) Tick(ctx context.Context, tick time.Duration) {
	now := w.now().Round(0) // without the monotonic clock, which stands still during sleep
	slept := now.Sub(w.seen) > 2*tick || now.Before(w.seen)
	due := w.tried.IsZero() || slept || w.failed || now.Sub(w.tried) >= AdvisoryInterval
	w.seen = now
	if !due {
		return
	}
	w.tried = now
	err := w.Pass(ctx)
	if err != nil && ctx.Err() == nil && !w.failed { // once, not at every try
		w.log.Warn("the security advisories can't be read. What is known stays", "err", err)
	}
	w.failed = err != nil
	w.seen = w.now().Round(0) // the pass itself may take a while
}

// Pass reads the advisories of every catalog and warns about the new ones. One catalog that
// fails doesn't hold up the others.
func (w *AdvisoryWatcher) Pass(ctx context.Context) error {
	sources, err := w.approvals.CatalogSources(ctx)
	errs := []error{unavailable(err)}
	for _, s := range sources {
		if err := w.read(ctx, s); err != nil {
			errs = append(errs, fmt.Errorf("catalog %s: %w", s.ID, err))
		}
	}
	// Also without a new feed: something may have been installed since.
	return errors.Join(append(errs, w.warn(ctx))...)
}

func (w *AdvisoryWatcher) read(ctx context.Context, from domain.CatalogSource) error {
	known, err := w.store.KnownAdvisories(ctx, from)
	if err != nil {
		return err
	}
	feed, err := w.feeds.Advisories(ctx, from, known.ETag)
	if errors.Is(err, domain.ErrNotFound) {
		// It has no feed, which says nothing about its apps. To ask at once again is no use.
		w.log.Debug("a catalog has no security advisories", "catalog", from.ID)
		return nil
	}
	if err != nil {
		return err
	}
	return w.store.SaveAdvisories(ctx, from, feed, w.now())
}

func (w *AdvisoryWatcher) warn(ctx context.Context) error {
	known := map[string]domain.KnownAdvisories{}
	var errs []error
	for after := domain.InstallationID(""); ; {
		found, err := w.store.PresentInstallations(ctx, after, batch)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, i := range found {
			after = i.ID
			if err := w.warnAbout(ctx, i, known); err != nil {
				errs = append(errs, fmt.Errorf("installation %s: %w", i.ID, err))
			}
		}
		if len(found) < batch {
			return errors.Join(errs...)
		}
	}
}

func (w *AdvisoryWatcher) warnAbout(ctx context.Context, i domain.Installation, known map[string]domain.KnownAdvisories) error {
	p, err := running(ctx, w.store, i)
	if err != nil || p.Source == "" {
		return err
	}
	k, ok := known[p.Source]
	if !ok {
		// Those of a catalog that isn't approved any more still count.
		if k, err = w.store.KnownAdvisories(ctx, domain.CatalogSource{ID: p.Source}); err != nil {
			return err
		}
		known[p.Source] = k
	}
	for _, a := range k.Warn(p).Found {
		added, err := w.store.AddAlert(ctx, domain.Alert{Source: p.Source, Advisory: a, Installation: i.ID})
		if err != nil {
			return err
		}
		if added {
			w.log.Warn("a security problem is known in an installed app. Nothing was removed or turned off", "installation", i.ID,
				"project", i.ProjectID, "slug", i.Slug, "advisory", a.ID, "severity", a.Severity, "summary", a.Summary, "fixed_version", a.FixedVersion)
		}
	}
	return nil
}

// Warnings returns the security advisories about an installation that who may read.
func (s *Service) Warnings(ctx context.Context, who domain.Principal, project string, id domain.InstallationID) (domain.Warnings, error) {
	i, err := s.Installation(ctx, who, project, id)
	if err != nil || !i.UninstalledAt.IsZero() { // what is gone needs no warning
		return domain.Warnings{}, err
	}
	p, err := running(ctx, s.store, i)
	if err != nil || p.Source == "" {
		return domain.Warnings{}, err
	}
	known, err := s.store.Advisories(ctx, p.Source)
	return known.Warn(p), err
}
