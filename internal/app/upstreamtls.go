// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	// signTimeout bounds the wait for the CA. It is shorter than the time that the API
	// has for an answer.
	signTimeout = 20 * time.Second
	// enrollTimeout is how long a node may take to get a certificate.
	enrollTimeout = 10 * time.Minute
	finishTries   = 3
)

// UpstreamTLS gets the front components of installations the certificates by which Pylon
// knows them. The keys are made and stay on the nodes, and Starport only signs for the
// enrollments that it made itself.
type UpstreamTLS struct {
	store  domain.UpstreamTLSStore
	drives domain.CredentialDrives
	// signer is nil if there is no CA. Then nothing is enrolled or signed, but what was
	// made before is still retired.
	signer domain.UpstreamSigner
	suffix string
	now    func() time.Time
}

// NewUpstreamTLS returns an UpstreamTLS that enrolls names one label below suffix.
// signer may be nil.
func NewUpstreamTLS(store domain.UpstreamTLSStore, drives domain.CredentialDrives, signer domain.UpstreamSigner, suffix string, now func() time.Time) *UpstreamTLS {
	return &UpstreamTLS{store: store, drives: drives, signer: signer, suffix: suffix, now: now}
}

// allowed refuses a slot that Starport can't enroll an app for.
func (u *UpstreamTLS) allowed(slot domain.IngressSlot) error {
	if !slot.Enrolls() {
		return nil
	}
	if u == nil || u.signer == nil {
		return fmt.Errorf("slot %s needs a CA for apps, and there is none: %w", slot.Name, domain.ErrUnavailable)
	}
	return domain.CheckServerNameBelow(slot.ServerName, u.suffix)
}

// prepare gets the VM of a unit, which hasn't started, a drive with a certificate for
// slot. It fails with ErrNotReady until it has one.
func (u *UpstreamTLS) prepare(ctx context.Context, op domain.OperationID, unit domain.Unit, seen domain.Resource, slot domain.IngressSlot, fence func() error) error {
	if seen.Node == "" {
		return fmt.Errorf("the node of %s isn't known: %w", unit.Name, domain.ErrUnavailable)
	}
	want := domain.UpstreamEnrollment{InstallationID: unit.InstallationID, Slot: slot.Name, Generation: unit.Generation, Component: unit.Component,
		Node: seen.Node, WorkloadID: seen.ID, ServerName: slot.ServerName, Profile: slot.IssuerProfile}
	e, err := u.store.EnsureUpstreamEnrollment(ctx, op, want)
	if err != nil {
		return err
	}
	switch {
	case e.Status == domain.UpstreamRetired:
		return fmt.Errorf("the enrollment was retired: %w", domain.ErrPermissionDenied)
	case e.Component != want.Component || e.Node != want.Node || e.WorkloadID != want.WorkloadID || e.ServerName != want.ServerName || e.Profile != want.Profile:
		return fmt.Errorf("the enrollment is for something else, roll out again: %w", domain.ErrInvalid)
	}
	state := domain.CredentialState("")
	if e.DriveID != "" {
		if state, err = u.drives.Credential(ctx, e); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
	}
	if state == "" {
		if state, err = u.enroll(ctx, e, fence); err != nil {
			return err
		}
	}
	switch state {
	case domain.CredentialFailed, domain.CredentialRetired:
		return fmt.Errorf("the node has given up on the credential: %w", domain.ErrPermissionDenied)
	case domain.CredentialEnrolled:
		if err := u.ready(ctx, unit, slot); err != nil {
			return err
		}
		if err := fence(); err != nil {
			return err
		}
		if e, err = u.of(ctx, unit, slot.Name); err != nil {
			return err
		}
		return u.drives.AttachCredential(ctx, e)
	}
	if e, err = u.of(ctx, unit, slot.Name); err != nil {
		return err
	}
	if u.now().After(e.CreatedAt.Add(enrollTimeout)) {
		return domain.ErrStartupTimeout // another rollout gets another enrollment
	}
	if e.Status == domain.UpstreamUnknown {
		return fmt.Errorf("it isn't known whether the CA issued a certificate: %w", domain.ErrUnavailable)
	}
	return domain.ErrNotReady
}

// enroll sends the node a new token. The one before, if any, was never received or used.
func (u *UpstreamTLS) enroll(ctx context.Context, e domain.UpstreamEnrollment, fence func() error) (domain.CredentialState, error) {
	// A node that doesn't know the profile would ask its default issuer. So the token
	// isn't even made before the node says that it has it.
	profiles, err := u.drives.IssuerProfiles(ctx, e.Node)
	if err != nil {
		return "", err
	}
	if !slices.Contains(profiles, e.Profile) {
		return "", fmt.Errorf("node %s doesn't have the issuer profile %q: %w", e.Node, e.Profile, domain.ErrUnavailable)
	}
	if err := fence(); err != nil {
		return "", err
	}
	if e.DriveID == "" {
		if e.DriveID, err = u.drives.CreateCredentialDrive(ctx, e); err != nil {
			return "", fmt.Errorf("drive for the key: %w", err)
		}
		if err := u.store.SetUpstreamDrive(ctx, e.ID, e.DriveID); err != nil {
			return "", err
		}
	}
	token := domain.NewSecret([]byte(rand.Text() + rand.Text()))
	defer token.Wipe()
	if err := u.store.SetUpstreamToken(ctx, e.ID, domain.HashToken(token)); err != nil {
		return "", err
	}
	if err := fence(); err != nil {
		return "", err
	}
	state, err := u.drives.EnrollCredential(ctx, e, token)
	if err != nil {
		return "", fmt.Errorf("enroll the node: %w", err)
	}
	return state, nil
}

func (u *UpstreamTLS) of(ctx context.Context, unit domain.Unit, slot string) (domain.UpstreamEnrollment, error) {
	list, err := u.store.UpstreamEnrollments(ctx, unit.InstallationID)
	if err != nil {
		return domain.UpstreamEnrollment{}, err
	}
	for _, e := range list {
		if e.Slot == slot && e.Generation == unit.Generation && e.Component == unit.Component {
			return e, nil
		}
	}
	return domain.UpstreamEnrollment{}, fmt.Errorf("%s has no certificate for slot %s, roll out again: %w", unit.Name, slot, domain.ErrPermissionDenied)
}

// ready fails unless the unit was issued a certificate for what the slot says now, and
// may still have it.
func (u *UpstreamTLS) ready(ctx context.Context, unit domain.Unit, slot domain.IngressSlot) error {
	if err := u.allowed(slot); err != nil || !slot.Enrolls() {
		return err
	}
	e, err := u.of(ctx, unit, slot.Name)
	if err == nil && (e.Status != domain.UpstreamIssued || e.ServerName != slot.ServerName || e.Profile != slot.IssuerProfile) {
		err = fmt.Errorf("%s has no valid enrollment for slot %s: %w", unit.Name, slot.Name, domain.ErrPermissionDenied)
	}
	return err
}

// retire ends the enrollments that which picks, for good. It needs nobody else for that.
func (u *UpstreamTLS) retire(ctx context.Context, id domain.InstallationID, which func(domain.UpstreamEnrollment) bool) error {
	if u == nil {
		return nil
	}
	list, err := u.store.UpstreamEnrollments(ctx, id)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range list {
		if e.Status != domain.UpstreamRetired && which(e) {
			errs = append(errs, u.store.RetireUpstreamEnrollment(ctx, e.ID))
		}
	}
	return errors.Join(errs...)
}

func forUnit(u domain.Unit) func(domain.UpstreamEnrollment) bool {
	return func(e domain.UpstreamEnrollment) bool {
		return e.Generation == u.Generation && e.Component == u.Component
	}
}

// discard removes the drives of a unit whose VM has stopped or is gone.
func (u *UpstreamTLS) discard(ctx context.Context, unit domain.Unit) error {
	if u == nil {
		return nil
	}
	list, err := u.store.UpstreamEnrollments(ctx, unit.InstallationID)
	if err != nil {
		return err
	}
	for _, e := range list {
		if e.Discarded || !forUnit(unit)(e) {
			continue
		}
		if err := u.drives.DiscardCredential(ctx, e); err != nil {
			return fmt.Errorf("discard the key for slot %s: %w", e.Slot, err)
		}
		if err := u.store.DiscardUpstreamEnrollment(ctx, e.ID); err != nil {
			return err
		}
	}
	return nil
}

// Issue answers a node that asks for a first certificate or for the next one. node is
// the one that its client certificate is for.
//
// The answer has a certificate only with UpstreamIssued. With UpstreamUnknown nothing else
// is signed, and with UpstreamRetired nothing ever again.
func (u *UpstreamTLS) Issue(ctx context.Context, node string, r domain.UpstreamRequest) (domain.UpstreamIssue, string, error) {
	none := domain.UpstreamIssue{}
	if u == nil || u.signer == nil {
		return none, "", fmt.Errorf("there is no CA for apps: %w", domain.ErrUnavailable)
	}
	if node == "" || r.Node != node {
		return none, "", fmt.Errorf("a request in the name of another node: %w", domain.ErrPermissionDenied)
	}
	name, err := domain.CheckCSR(r.CSR, r.CSRFingerprint)
	if err != nil {
		return none, "", err
	}
	issue, fresh, err := u.store.BeginUpstreamIssue(ctx, r, name)
	if err != nil {
		return none, "", err
	}
	if !fresh {
		if issue.Status == domain.UpstreamUnknown && u.now().Before(issue.StartedAt.Add(signTimeout+shortly)) {
			// Another call is still waiting for the CA. The node asks again.
			return none, "", fmt.Errorf("the CA hasn't answered yet: %w", domain.ErrUnavailable)
		}
		return issue, name, nil
	}
	// A node that hangs up changes nothing about what the CA does.
	ctx = context.WithoutCancel(ctx)
	asking, cancel := context.WithTimeout(ctx, signTimeout)
	defer cancel()
	c, err := u.signer.SignUpstream(asking, r.CSR, name)
	if errors.Is(err, domain.ErrRefused) {
		slog.Warn("a certificate for an app was refused", "enrollment", r.EnrollmentID, "err", err)
		return none, "", errors.Join(fmt.Errorf("nothing was signed: %w", domain.ErrUnavailable), u.store.AbandonUpstreamIssue(ctx, issue.OperationID))
	}
	if err != nil {
		slog.Error("it isn't known whether a certificate for an app was issued", "enrollment", r.EnrollmentID, "operation", issue.OperationID, "err", err)
		return issue, name, nil
	}
	// Whatever was retired while the CA worked gets nothing.
	for try := 1; ; try++ {
		done, err := u.store.FinishUpstreamIssue(ctx, issue.OperationID, c)
		if err == nil {
			return done, name, nil
		}
		if try == finishTries {
			return none, "", fmt.Errorf("record the certificate: %w: %w", domain.ErrUnavailable, err)
		}
		time.Sleep(shortly / 10)
	}
}

const shortly = 5 * time.Second
