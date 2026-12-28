// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"cmp"
	"slices"
	"time"
)

// PinSubject says what a pinned image is for.
type PinSubject string

// The subjects.
const (
	SubjectComponent PinSubject = "component"
	SubjectDatabase  PinSubject = "database"
	SubjectJob       PinSubject = "job" // of a release
	// SubjectAdHocJob is apart, since a job that a person asks for can have the name
	// of one that is in the release.
	SubjectAdHocJob PinSubject = "adhoc"
)

// PinPurpose says why an image is kept.
type PinPurpose string

// The purposes.
const (
	PinDeployed PinPurpose = "deployed"
	PinRollback PinPurpose = "rollback"
)

// Pin keeps one image of an installation in Factory. There can be two with the
// same name in different repositories while a component moves between them.
type Pin struct {
	InstallationID InstallationID
	Subject        PinSubject
	Name           string // of the component or job; empty for the database
	Purpose        PinPurpose
	Image          ImageRef
	// Revision is Factory's. 0 means that it isn't known whether the pin is there.
	Revision int64
	// KeepUntil ends the rollback window of what a revision removed.
	KeepUntil time.Time
}

// PinName returns the name of the pin below prefix. It stays the same from
// revision to revision.
func (p Pin) PinName(prefix string) string {
	name := prefix + string(p.Subject) + "."
	if p.Name != "" {
		name += p.Name + "."
	}
	return name + string(p.Purpose)
}

// key is what a pin is for.
func (p Pin) key() [3]string { return [3]string{string(p.Subject), p.Name, string(p.Purpose)} }

// Same reports whether both are the pin of the same name and repository.
func (p Pin) Same(o Pin) bool { return p.key() == o.key() && p.Image.Repository == o.Image.Repository }

// stays reports whether only another pin of the same name takes the place of p:
// the database outlives the releases, and ad hoc jobs are in none.
func (p Pin) stays() bool {
	return p.Purpose == PinDeployed && (p.Subject == SubjectDatabase || p.Subject == SubjectAdHocJob)
}

// images returns a pin of purpose for each image of the release.
func (r Release) images(purpose PinPurpose) []Pin {
	var pins []Pin
	for _, c := range r.Components {
		pins = append(pins, Pin{Subject: SubjectComponent, Name: c.Name, Purpose: purpose, Image: c.Image})
	}
	if r.Database != nil {
		pins = append(pins, Pin{Subject: SubjectDatabase, Purpose: purpose, Image: r.Database.Image})
	}
	if r.Migration != nil {
		pins = append(pins, Pin{Subject: SubjectJob, Name: r.Migration.Name, Purpose: purpose, Image: r.Migration.Image})
	}
	slices.SortStableFunc(pins, func(a, b Pin) int {
		return cmp.Or(cmp.Compare(a.Subject, b.Subject), cmp.Compare(a.Name, b.Name))
	})
	return pins
}

// Held reports whether held keeps every image of the release, for any purpose.
func (r Release) Held(held []Pin) bool {
	return !slices.ContainsFunc(r.images(PinDeployed), func(p Pin) bool {
		return !slices.ContainsFunc(held, func(h Pin) bool { return h.Image == p.Image })
	})
}

// PinPlan is what has to change in Factory, in this order: keep everything, and
// only then remove.
type PinPlan struct{ Keep, Remove []Pin }

// PlanPins plans the move from the active release to target. The images that run
// now are kept to go back to before any deployed pin moves. held is what the
// installation has. What target no longer has is kept until the window ends.
func PlanPins(active *Release, target Release, held []Pin, windowEnds time.Time) PinPlan {
	var plan PinPlan
	deployed := target.images(PinDeployed)
	if active != nil {
		for _, p := range active.images(PinRollback) {
			d := p
			d.Purpose = PinDeployed
			i := slices.IndexFunc(deployed, func(o Pin) bool { return o.key() == d.key() })
			if i >= 0 && deployed[i].Image == p.Image {
				continue // it isn't replaced, so the image before it stays the one to go back to
			}
			if i < 0 {
				p.KeepUntil = windowEnds
			}
			plan.Keep = append(plan.Keep, p)
		}
	}
	plan.Keep = append(plan.Keep, deployed...)
	plan.Remove = replaced(held, plan.Keep)
	return plan
}

// SettlePins plans what an installation should hold when no operation is under
// way: its active images, and what it can go back to until the window ends.
func SettlePins(active *Release, held []Pin, now time.Time) PinPlan {
	var plan PinPlan
	if active != nil {
		for _, p := range active.images(PinDeployed) {
			if !slices.ContainsFunc(held, func(h Pin) bool { return h.Same(p) && h.Image == p.Image && h.Revision > 0 }) {
				plan.Keep = append(plan.Keep, p)
			}
		}
	}
	for _, h := range held {
		switch {
		case h.Purpose == PinRollback:
			if active == nil || (!h.KeepUntil.IsZero() && now.After(h.KeepUntil)) {
				plan.Remove = append(plan.Remove, h)
			}
		case h.stays() && (active == nil || !slices.ContainsFunc(active.images(PinDeployed), func(p Pin) bool { return p.key() == h.key() })):
		case active == nil || !slices.ContainsFunc(active.images(PinDeployed), h.Same):
			plan.Remove = append(plan.Remove, h)
		}
	}
	return plan
}

// replaced returns the held pins that keep takes the place of: deployed ones that
// it hasn't, and those of the same name in another repository.
func replaced(held, keep []Pin) []Pin {
	var out []Pin
	for _, h := range held {
		if slices.ContainsFunc(keep, h.Same) {
			continue
		}
		if h.Purpose == PinDeployed && !h.stays() || slices.ContainsFunc(keep, func(k Pin) bool { return k.key() == h.key() }) {
			out = append(out, h)
		}
	}
	return out
}
