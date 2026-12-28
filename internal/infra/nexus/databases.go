// SPDX-License-Identifier: Apache-2.0

package nexus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	nexusv1 "github.com/Work-Fort/Proto/gen/go/workfort/nexus/v1"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	labelKey   = "starport.key"
	labelEpoch = "starport.epoch"

	// dataMount is where the drive goes. PGDATA is below it, by major version.
	dataMount    = "/var/lib/postgresql"
	passwordFile = "database-password"
	stopGraceSec = 120
	keepTag      = "do-not-reap"
	// postgresUID is the user of the official Debian image.
	postgresUID = 999

	readyTimeout = 2 * time.Minute
	readyPoll    = time.Second
	// stopTimeout is longer than Nexus takes to stop an instance.
	stopTimeout = (stopGraceSec + 60) * time.Second
	// checkTimeout bounds reading all of a restored database.
	checkTimeout = 30 * time.Minute
)

// Databases implements domain.DatabaseRuntime.
//
// Its VMs and drives, and those of Jobs, get names that follow from Starport's own
// IDs, and labels that say whose they are. So whatever answer was lost, they can be
// found again.
type Databases struct{ c *Client }

var _ domain.DatabaseRuntime = Databases{}

// NewDatabases returns Databases on c.
func NewDatabases(c *Client) Databases { return Databases{c} }

// name returns a name of at most 24 characters, as Nexus wants them, for key.
func name(kind, key string) string {
	sum := sha256.Sum256([]byte(key))
	return kind + "-" + hex.EncodeToString(sum[:8])
}

func path(parts ...string) string {
	var b strings.Builder
	b.WriteString("/v1")
	for _, p := range parts {
		b.WriteString("/" + url.PathEscape(p))
	}
	return b.String()
}

// vm returns the VM with this name, or nil. One that belongs to another key is
// ErrConflict.
func (c *Client) vm(ctx context.Context, name, key string) (*nexusv1.Vm, error) {
	var vm nexusv1.Vm
	err := c.call(ctx, http.MethodGet, path("vms", name), nil, &vm)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if vm.GetLabels()[labelKey] != key {
		return nil, fmt.Errorf("VM %s is not Starport's: %w", name, domain.ErrConflict)
	}
	return &vm, nil
}

func epochOf(vm *nexusv1.Vm) int64 {
	n, _ := strconv.ParseInt(vm.GetLabels()[labelEpoch], 10, 64) // 0 is no epoch
	return n
}

func (r Databases) drive(ctx context.Context, ref string) (*nexusv1.Drive, error) {
	var d nexusv1.Drive
	return &d, r.c.call(ctx, http.MethodGet, path("drives", ref), nil, &d)
}

// writers returns the VMs that may write to d.
func writers(d *nexusv1.Drive) (ids []string) {
	for _, a := range d.GetAttachments() {
		if !a.GetReadOnly() {
			ids = append(ids, a.GetVmId())
		}
	}
	if len(ids) == 0 && d.GetVmId() != "" && !d.GetReadOnly() {
		ids = append(ids, d.GetVmId())
	}
	return ids
}

// CreateDrive implements domain.DatabaseRuntime.
func (r Databases) CreateDrive(ctx context.Context, d domain.Drive) (string, error) {
	var made nexusv1.CreateDriveResponse
	err := r.c.call(ctx, http.MethodPost, "/v1/keyed/drives", &nexusv1.CreateDriveRequest{
		Name: name("sp-data", d.Key), Size: strconv.Itoa(int(d.SizeGiB)) + "Gi", MountPath: dataMount, IdempotencyKey: "drive:" + d.Key,
	}, &made)
	if err != nil {
		return "", err
	}
	if made.GetDrive().GetId() == "" {
		return "", fmt.Errorf("nexus named no drive: %w", domain.ErrUnavailable)
	}
	return made.GetDrive().GetId(), nil
}

// instance returns the VM of i, or nil. One of a newer epoch is ErrStale, and one
// of an older epoch may still write.
func (r Databases) instance(ctx context.Context, i domain.Instance) (*nexusv1.Vm, error) {
	vm, err := r.c.vm(ctx, name("sp-db", i.Key), i.Key)
	if vm == nil || err != nil {
		return nil, err
	}
	switch epoch := epochOf(vm); {
	case epoch > i.Epoch:
		return nil, fmt.Errorf("instance %d runs: %w", epoch, domain.ErrStale)
	case epoch < i.Epoch:
		return nil, fmt.Errorf("instance %d is still there: %w", epoch, domain.ErrSingleWriter)
	}
	return vm, nil
}

// ready reports whether the instance in vm says that it has its password and answers.
func ready(vm *nexusv1.Vm) bool {
	return vm.GetState() == "running" && vm.GetHealth().GetState() == "healthy"
}

// Running implements domain.DatabaseRuntime.
func (r Databases) Running(ctx context.Context, i domain.Instance) (bool, error) {
	vm, err := r.instance(ctx, i)
	return err == nil && ready(vm), err
}

// readyPath is where i says that it is ready. No other instance, and none with another
// password, answers there.
func readyPath(i domain.Instance) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %d %q", i.Key, i.Epoch, i.Version))
	return "/readyz/" + hex.EncodeToString(sum[:16])
}

// healthCheck has Nexus report on i, and do nothing else: a VM that Nexus starts again
// by itself has no password.
func healthCheck(i domain.Instance) *nexusv1.VmHealthCheck {
	if i.Verify {
		return nil
	}
	return &nexusv1.VmHealthCheck{Http: &nexusv1.VmHttpHealthCheck{Port: i.Spec.ReadyPort(), Path: readyPath(i)},
		IntervalSec: 5, TimeoutSec: 10, StartPeriodSec: int32(readyTimeout / time.Second), ObserveOnly: true}
}

// environment is what starport-pg reads.
func environment(i domain.Instance) map[string]string {
	mode := "serve"
	if i.Verify {
		mode = "verify"
	}
	return map[string]string{
		"PGDATA":                         dataMount + "/" + i.Spec.EngineVersion + "/data",
		"PGPORT":                         strconv.Itoa(int(i.Spec.Port)),
		"STARPORT_DB_MODE":               mode,
		"STARPORT_DB_ROLE":               i.Spec.Role,
		"STARPORT_DB_EPOCH":              strconv.FormatInt(i.Epoch, 10),
		"STARPORT_DB_CREDENTIAL_VERSION": i.Version,
		"STARPORT_DB_READY_PORT":         strconv.Itoa(int(i.Spec.ReadyPort())),
		"STARPORT_DB_READY_PATH":         readyPath(i),
	}
}

// checkRestarts refuses a VM that Nexus may start again by itself. A Nexus that doesn't
// know observe_only leaves it out, so only what it says of the VM counts.
func checkRestarts(vm *nexusv1.Vm, i domain.Instance) error {
	if vm.GetRestartPolicy() != "none" {
		return fmt.Errorf("nexus may restart VM %s after it ends: %w", vm.GetId(), domain.ErrInvalid)
	}
	have, want := vm.GetHealthCheck(), healthCheck(i)
	if want == nil {
		if have != nil {
			return fmt.Errorf("VM %s has a health check: %w", vm.GetId(), domain.ErrInvalid)
		}
		return nil
	}
	if !have.GetObserveOnly() || have.GetMaxRestarts() != 0 {
		return fmt.Errorf("nexus may restart VM %s for its health, as it doesn't support observe_only: %w", vm.GetId(), domain.ErrInvalid)
	}
	if !proto.Equal(have.GetHttp(), want.GetHttp()) {
		return fmt.Errorf("VM %s was made for another password: %w", vm.GetId(), domain.ErrStale)
	}
	return nil
}

// Host implements domain.DatabaseRuntime.
func (r Databases) Host(ctx context.Context, i domain.Instance) (string, error) {
	vm, err := r.instance(ctx, i)
	if err != nil {
		return "", err
	}
	if vm == nil {
		return "", fmt.Errorf("instance %d is gone: %w", i.Epoch, domain.ErrUnavailable)
	}
	if err := checkPlace(vm, i.Network); err != nil {
		return "", err
	}
	return i.Network.Host(vm.GetIp())
}

// StartInstance implements domain.DatabaseRuntime.
func (r Databases) StartInstance(ctx context.Context, i domain.Instance, password domain.Secret) error {
	if err := r.c.CheckNetwork(ctx, i.Network); err != nil {
		return err
	}
	files := secretFiles([]domain.ResolvedFile{{SecretFile: domain.SecretFile{Filename: passwordFile, UID: postgresUID, GID: postgresUID}, Content: password}})
	// One from an earlier epoch started late: that epoch was given up, or i would
	// not be the writer now.
	late, err := r.c.vm(ctx, name("sp-db", i.Key), i.Key)
	if err != nil {
		return err
	}
	if late != nil && epochOf(late) < i.Epoch {
		if err := r.Fence(ctx, i.Key, epochOf(late), i.Drive); err != nil {
			return fmt.Errorf("fence instance %d: %w", epochOf(late), err)
		}
	}
	vm, err := r.instance(ctx, i)
	if err != nil {
		return err
	}
	found := vm != nil
	if !found {
		var made nexusv1.CreateVmResponse
		err := r.c.call(ctx, http.MethodPost, "/v1/keyed/vms", &nexusv1.CreateVmRequest{
			Name:            name("sp-db", i.Key),
			Labels:          map[string]string{labelKey: i.Key, labelEpoch: strconv.FormatInt(i.Epoch, 10), labelNetwork: i.Network.Name},
			Tags:            []string{keepTag},
			ProjectId:       i.ProjectID,
			Image:           i.Image,
			User:            "0:0", // Nexus takes no names, and an image may have one
			AllowRoot:       true,
			AllowRootReason: "the entrypoint makes the data directory for the user of PostgreSQL and then runs as that for good",
			NetworkId:       i.Network.ID,
			Cores:           i.Spec.Resources.Cores,
			MemoryMib:       i.Spec.Resources.MemoryMiB,
			StopGraceSec:    stopGraceSec,
			RestartPolicy:   "none",
			// Each start needs the password, and only Starport has it.
			SecretFilesOnRestart: "drop",
			Env:                  environment(i),
			HealthCheck:          healthCheck(i),
			IdempotencyKey:       "database:" + i.Key + ":" + strconv.FormatInt(i.Epoch, 10),
		}, &made)
		if isCode(err, commonv1.ProvisioningErrorCode_PROVISIONING_ERROR_CODE_OUTCOME_UNKNOWN) ||
			isCode(err, commonv1.ProvisioningErrorCode_PROVISIONING_ERROR_CODE_RESOURCE_CHANGED) {
			return fmt.Errorf("create: %w", errors.Join(domain.ErrStale, err)) // fence it and take the next epoch
		}
		if err != nil {
			return fmt.Errorf("create: %w", err)
		}
		// What counts is what Nexus keeps, not what it answers to the request.
		if vm, err = r.instance(ctx, i); err != nil {
			return err
		}
		if vm == nil {
			return fmt.Errorf("instance %d is gone: %w", i.Epoch, domain.ErrStale)
		}
	}
	if err := checkPlace(vm, i.Network); err != nil {
		return err
	}
	if err := checkRestarts(vm, i); err != nil {
		if found {
			// An earlier Starport or Nexus made it. Another one may do.
			return errors.Join(domain.ErrStale, err)
		}
		return err
	}
	if vm.GetState() == "stopped" {
		return fmt.Errorf("%s: %w", ending(vm), domain.ErrStale)
	}
	if vm.GetState() == "created" {
		if err := r.attach(ctx, i.Drive, vm.GetId()); err != nil {
			return err
		}
		if err := r.c.call(ctx, http.MethodPost, path("vms", vm.GetId(), "start"),
			&nexusv1.StartVmRequest{SecretFiles: files, SecretFilesOnRestart: "drop"}, nil); err != nil {
			return fmt.Errorf("start: %w", err)
		}
	}
	if i.Verify {
		return nil
	}
	_, err = r.await(ctx, i, vm.GetId(), readyTimeout, func(vm *nexusv1.Vm) (bool, error) {
		if vm.GetState() == "stopped" {
			return false, fmt.Errorf("%s: %w", ending(vm), domain.ErrStale)
		}
		return ready(vm), nil
	})
	return err
}

// ending says how the instance in vm ended.
func ending(vm *nexusv1.Vm) string {
	code := "no exit code"
	if vm.LastExitCode != nil {
		code = fmt.Sprint("exit code ", vm.GetLastExitCode())
	}
	return fmt.Sprintf("instance %d has ended: %q, %s", epochOf(vm), vm.GetExitReason(), code)
}

func (r Databases) attach(ctx context.Context, drive, vm string) error {
	d, err := r.drive(ctx, drive)
	if err != nil {
		return fmt.Errorf("drive: %w", err)
	}
	switch have := writers(d); {
	case len(have) == 1 && have[0] == vm:
		return nil
	case len(have) > 0:
		return fmt.Errorf("another VM has the drive: %w", domain.ErrSingleWriter)
	}
	err = r.c.call(ctx, http.MethodPost, path("drives", drive, "attach"), &nexusv1.AttachDriveRequest{VmId: vm}, nil)
	if errors.Is(err, domain.ErrConflict) {
		err = errors.Join(domain.ErrSingleWriter, err)
	}
	if err != nil {
		return fmt.Errorf("attach the drive: %w", err)
	}
	return nil
}

// await looks at the VM id of i until done says so or fails. Only a Nexus that can't be
// reached now is asked again: whatever else it answers won't change by waiting.
func (r Databases) await(ctx context.Context, i domain.Instance, id string, limit time.Duration, done func(*nexusv1.Vm) (bool, error)) (*nexusv1.Vm, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		vm, err := r.instance(ctx, i)
		switch {
		case err != nil && !errors.Is(err, domain.ErrUnavailable):
			return nil, err
		case err == nil && (vm == nil || vm.GetId() != id):
			return nil, fmt.Errorf("instance %d is gone: %w", i.Epoch, domain.ErrStale)
		case err == nil:
			if ok, err := done(vm); ok || err != nil {
				return vm, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("instance %d isn't done in time: %w", i.Epoch, errors.Join(domain.ErrUnavailable, err))
		case <-time.After(readyPoll):
		}
	}
}

// Check implements domain.DatabaseRuntime. Only a normal end with exit code 0 says that
// all was read.
func (r Databases) Check(ctx context.Context, i domain.Instance) error {
	vm, err := r.instance(ctx, i)
	if err != nil {
		return err
	}
	if vm == nil {
		return fmt.Errorf("instance %d is gone: %w", i.Epoch, domain.ErrUnavailable)
	}
	vm, err = r.await(ctx, i, vm.GetId(), checkTimeout, func(vm *nexusv1.Vm) (bool, error) { return vm.GetState() == "stopped", nil })
	if err != nil {
		return err
	}
	if vm.LastExitCode == nil || vm.GetLastExitCode() != 0 || vm.GetExitReason() != "exited" {
		return fmt.Errorf("%s: %w", ending(vm), domain.ErrUnhealthy)
	}
	return nil
}

// Fence implements domain.DatabaseRuntime. Whatever isn't certain is
// domain.ErrSingleWriter.
func (r Databases) Fence(ctx context.Context, key string, epoch int64, drive string) error {
	if err := r.fence(ctx, key, epoch, drive); err != nil {
		if errors.Is(err, domain.ErrStale) {
			return err
		}
		return errors.Join(domain.ErrSingleWriter, err)
	}
	return nil
}

func (r Databases) fence(ctx context.Context, key string, epoch int64, drive string) error {
	find := func() (*nexusv1.Vm, error) {
		vm, err := r.c.vm(ctx, name("sp-db", key), key)
		if vm != nil && epochOf(vm) != epoch {
			return nil, fmt.Errorf("instance %d is there, not %d: %w", epochOf(vm), epoch, domain.ErrStale)
		}
		return vm, err
	}
	vm, err := find()
	if err != nil {
		return err
	}
	if vm != nil {
		if vm.GetState() != "stopped" && vm.GetState() != "created" {
			if err := r.c.within(stopTimeout).call(ctx, http.MethodPost, path("vms", vm.GetId(), "stop"), &nexusv1.StopVmRequest{GraceSec: proto.Int32(stopGraceSec)}, nil); err != nil {
				return fmt.Errorf("stop: %w", err)
			}
			if vm, err = find(); err != nil {
				return err
			}
		}
	}
	if vm != nil {
		if vm.GetState() != "stopped" && vm.GetState() != "created" {
			return fmt.Errorf("instance %d is %q", epoch, vm.GetState())
		}
		d, err := r.drive(ctx, drive)
		if err != nil {
			return fmt.Errorf("drive: %w", err)
		}
		for _, id := range writers(d) {
			if id != vm.GetId() {
				continue
			}
			if err := r.c.call(ctx, http.MethodPost, path("drives", drive, "detach")+"?vm_id="+url.QueryEscape(id), nil, nil); err != nil {
				return fmt.Errorf("detach the drive: %w", err)
			}
		}
		// The next instance needs its name. All data is on the drive.
		if err := r.c.call(ctx, http.MethodDelete, path("vms", vm.GetId()), nil, nil); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("remove the instance: %w", err)
		}
	}
	d, err := r.drive(ctx, drive)
	if err != nil {
		return fmt.Errorf("drive: %w", err)
	}
	if len(writers(d)) > 0 {
		return errors.New("something has the drive")
	}
	return nil
}

// DeleteSnapshot implements domain.DatabaseRuntime.
func (r Databases) DeleteSnapshot(ctx context.Context, id string) error {
	err := r.c.call(ctx, http.MethodDelete, path("drive-snapshots", id), nil, nil)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	return err
}

// Snapshot implements domain.DatabaseRuntime.
func (r Databases) Snapshot(ctx context.Context, drive, key string) (domain.Snapshot, error) {
	want := name("sp-bak", key)
	find := func() (domain.Snapshot, error) {
		b, err := r.c.send(ctx, http.MethodGet, "/v1/drive-snapshots?drive="+url.QueryEscape(drive), nil)
		if err != nil {
			return domain.Snapshot{}, err
		}
		var list []json.RawMessage
		if err := json.Unmarshal(b, &list); err != nil {
			return domain.Snapshot{}, fmt.Errorf("nexus gave no list of snapshots: %w", domain.ErrUnavailable)
		}
		for _, raw := range list {
			var s nexusv1.DriveSnapshot
			if err := decode(raw, &s); err != nil {
				return domain.Snapshot{}, err
			}
			if s.GetName() == want && s.GetDriveId() == drive && s.GetDeletedAt() == "" {
				return domain.Snapshot{ID: s.GetId(), SizeBytes: s.GetSizeBytes()}, nil
			}
		}
		return domain.Snapshot{}, nil
	}
	if s, err := find(); err != nil || s.ID != "" {
		return s, err
	}
	var made nexusv1.DriveSnapshot
	err := r.c.call(ctx, http.MethodPost, "/v1/drive-snapshots", &nexusv1.CreateDriveSnapshotRequest{Drive: drive, Name: want}, &made)
	if err != nil {
		return domain.Snapshot{}, err
	}
	if made.GetId() == "" || made.GetDriveId() != drive {
		return domain.Snapshot{}, fmt.Errorf("nexus named another snapshot: %w", domain.ErrUnavailable)
	}
	return domain.Snapshot{ID: made.GetId(), SizeBytes: made.GetSizeBytes()}, nil
}

// Restore implements domain.DatabaseRuntime.
func (r Databases) Restore(ctx context.Context, snapshot, source string, d domain.Drive) (string, error) {
	want := name("sp-data", d.Key)
	fresh, err := r.drive(ctx, want)
	if errors.Is(err, domain.ErrNotFound) {
		var s nexusv1.DriveSnapshot
		if err := r.c.call(ctx, http.MethodGet, path("drive-snapshots", snapshot), nil, &s); err != nil {
			return "", fmt.Errorf("snapshot: %w", err)
		}
		if s.GetId() != snapshot || s.GetDriveId() != source || s.GetDeletedAt() != "" {
			return "", fmt.Errorf("the snapshot is not that of the backup: %w", domain.ErrInvalid)
		}
		fresh = &nexusv1.Drive{}
		err = r.c.call(ctx, http.MethodPost, path("drive-snapshots", snapshot, "restore"), &nexusv1.RestoreDriveSnapshotRequest{Name: want, MountPath: dataMount}, fresh)
	}
	if err != nil {
		return "", err
	}
	if fresh.GetId() == "" || fresh.GetId() == source || fresh.GetName() != want {
		return "", fmt.Errorf("nexus named another drive: %w", domain.ErrUnavailable)
	}
	return fresh.GetId(), nil
}
