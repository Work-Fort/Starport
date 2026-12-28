// SPDX-License-Identifier: Apache-2.0

package nexus

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	// overtimeSec is how much later than Starport Nexus ends a job. Nexus removes
	// it then, and with it what it did.
	overtimeSec = 900
	// keepSec is how long Nexus keeps a job that has ended, to be asked about it.
	keepSec         = 7 * 24 * 3600
	jobStopGraceSec = 10
)

// Jobs implements domain.JobRuntime.
type Jobs struct{ c *Client }

var _ domain.JobRuntime = Jobs{}

// NewJobs returns Jobs on c.
func NewJobs(c *Client) Jobs { return Jobs{c} }

// Observe implements domain.JobRuntime.
func (j Jobs) Observe(ctx context.Context, id domain.JobRunID) (domain.JobObservation, error) {
	vm, err := j.c.vm(ctx, name("sp-job", string(id)), string(id))
	if err != nil {
		return domain.JobObservation{}, err
	}
	switch {
	case vm == nil:
		return domain.JobObservation{Phase: domain.JobAbsent}, nil
	case vm.GetState() == "stopped":
		seen := domain.JobObservation{Phase: domain.JobExited, ExitCode: vm.LastExitCode}
		switch vm.GetExitReason() {
		case "exited", "crashed":
		case "stopped", "oom_killed":
			seen.Killed = true
		default: // such as runtime_lost
			seen.ExitCode = nil
		}
		return seen, nil
	case vm.GetState() == "created" && vm.GetStartedAt() == "":
		return domain.JobObservation{Phase: domain.JobNeverStarted}, nil
	}
	return domain.JobObservation{Phase: domain.JobActive}, nil
}

// Start implements domain.JobRuntime.
func (j Jobs) Start(ctx context.Context, r domain.JobRun, with domain.JobStart) error {
	if err := j.c.CheckNetwork(ctx, with.Network); err != nil {
		return err
	}
	secrets := secretFiles(with.Files)
	id := string(r.ID)
	var made nexusv1.CreateVmResponse
	err := j.c.call(ctx, http.MethodPost, "/v1/keyed/vms", &nexusv1.CreateVmRequest{
		Name:                 name("sp-job", id),
		Labels:               map[string]string{labelKey: id, labelNetwork: with.Network.Name},
		ProjectId:            r.ProjectID,
		Image:                with.Image,
		NetworkId:            with.Network.ID,
		Cores:                r.Spec.Resources.Cores,
		MemoryMib:            r.Spec.Resources.MemoryMiB,
		MaxDurationSec:       r.Spec.MaxDurationSec + overtimeSec,
		StoppedTtlSec:        keepSec,
		StopGraceSec:         jobStopGraceSec,
		RestartPolicy:        "none",
		SecretFilesOnRestart: "drop",
		Env:                  r.Spec.Env,
		SecretFiles:          secrets,
		IdempotencyKey:       "job:" + id,
	}, &made)
	if isCode(err, commonv1.ProvisioningErrorCode_PROVISIONING_ERROR_CODE_OUTCOME_UNKNOWN) ||
		isCode(err, commonv1.ProvisioningErrorCode_PROVISIONING_ERROR_CODE_RESOURCE_CHANGED) { // it was there, and is gone
		return errors.Join(domain.ErrOutcomeUnknown, err)
	}
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	// A replay gives the VM as it is now. Starting it again would run it twice.
	seen, err := j.Observe(ctx, r.ID)
	if err != nil {
		return err
	}
	if seen.Phase != domain.JobNeverStarted {
		return nil
	}
	if err := checkPlace(made.GetVm(), with.Network); err != nil {
		return err
	}
	// Not part of the create: when that is repeated the database may be elsewhere.
	if err := j.c.SetEnv(ctx, made.GetVm().GetId(), with.Env); err != nil {
		return fmt.Errorf("tell it the addresses: %w", err)
	}
	if err := j.c.call(ctx, http.MethodPost, path("vms", made.GetVm().GetId(), "start"),
		&nexusv1.StartVmRequest{SecretFiles: secrets, SecretFilesOnRestart: "drop"}, nil); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	return nil
}

// Stop implements domain.JobRuntime.
func (j Jobs) Stop(ctx context.Context, id domain.JobRunID) error {
	return j.c.call(ctx, http.MethodPost, path("vms", name("sp-job", string(id)), "stop"), &nexusv1.StopVmRequest{GraceSec: proto.Int32(jobStopGraceSec)}, nil)
}
