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
	secretsPath  = "/run/nexus/secrets/"
	socket       = "/var/run/postgresql"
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

// checkNetwork refuses networks that others can reach into.
func (c *Client) checkNetwork(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("no private network: %w", domain.ErrPermissionDenied)
	}
	var n nexusv1.VirtualNetwork
	if err := c.call(ctx, http.MethodGet, path("networks", id), nil, &n); err != nil {
		return fmt.Errorf("network: %w", err)
	}
	if !private(&n) {
		return fmt.Errorf("the network is not private: %w", domain.ErrPermissionDenied)
	}
	return nil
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

// exec runs a command in the VM. What it prints isn't kept.
func (r Databases) exec(ctx context.Context, vm string, cmd ...string) (bool, error) {
	var out nexusv1.ExecVmResponse
	limit := timeout
	if cmd[0] == "pg_dump" {
		limit = checkTimeout
	}
	if err := r.c.within(limit).call(ctx, http.MethodPost, path("vms", vm, "exec"), &nexusv1.ExecVmRequest{Cmd: cmd}, &out); err != nil {
		return false, err
	}
	if out.ExitCode == nil {
		return false, fmt.Errorf("nexus gave no exit code: %w", domain.ErrUnavailable)
	}
	return out.GetExitCode() == 0, nil
}

// answers asks over TCP: while the image sets a new database up, its server only
// listens on the socket.
func (r Databases) answers(ctx context.Context, vm string, port int32) (bool, error) {
	return r.exec(ctx, vm, "pg_isready", "-q", "-h", "127.0.0.1", "-p", strconv.Itoa(int(port)))
}

// Running implements domain.DatabaseRuntime.
func (r Databases) Running(ctx context.Context, i domain.Instance) (bool, error) {
	vm, err := r.instance(ctx, i)
	if vm == nil || err != nil || vm.GetState() != "running" {
		return false, err
	}
	return r.answers(ctx, vm.GetId(), i.Spec.Port)
}

// StartInstance implements domain.DatabaseRuntime.
func (r Databases) StartInstance(ctx context.Context, i domain.Instance, password domain.Secret) error {
	if err := r.c.checkNetwork(ctx, i.Network); err != nil {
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
	if vm == nil {
		var made nexusv1.CreateVmResponse
		err := r.c.call(ctx, http.MethodPost, "/v1/keyed/vms", &nexusv1.CreateVmRequest{
			Name:            name("sp-db", i.Key),
			Labels:          map[string]string{labelKey: i.Key, labelEpoch: strconv.FormatInt(i.Epoch, 10)},
			Tags:            []string{keepTag},
			ProjectId:       i.ProjectID,
			Image:           i.Image,
			AllowRoot:       true,
			AllowRootReason: "the entrypoint of the PostgreSQL image gives the data directory to its own user and then runs as that",
			NetworkId:       i.Network,
			Cores:           i.Spec.Resources.Cores,
			MemoryMib:       i.Spec.Resources.MemoryMiB,
			StopGraceSec:    stopGraceSec,
			RestartPolicy:   "always",
			// PostgreSQL only reads the password when Starport sets it.
			SecretFilesOnRestart: "drop",
			Env: map[string]string{
				"PGDATA":                 dataMount + "/" + i.Spec.EngineVersion + "/data",
				"PGPORT":                 strconv.Itoa(int(i.Spec.Port)),
				"POSTGRES_DB":            i.Spec.Role,
				"POSTGRES_PASSWORD_FILE": secretsPath + passwordFile,
			},
			SecretFiles:    files,
			IdempotencyKey: "database:" + i.Key + ":" + strconv.FormatInt(i.Epoch, 10),
		}, &made)
		if isCode(err, commonv1.ProvisioningErrorCode_PROVISIONING_ERROR_CODE_OUTCOME_UNKNOWN) ||
			isCode(err, commonv1.ProvisioningErrorCode_PROVISIONING_ERROR_CODE_RESOURCE_CHANGED) {
			return fmt.Errorf("create: %w", errors.Join(domain.ErrStale, err)) // fence it and take the next epoch
		}
		if err != nil {
			return fmt.Errorf("create: %w", err)
		}
		vm = made.GetVm()
	}
	if vm.GetState() != "running" {
		if err := r.attach(ctx, i.Drive, vm.GetId()); err != nil {
			return err
		}
		if err := r.c.call(ctx, http.MethodPost, path("vms", vm.GetId(), "start"),
			&nexusv1.StartVmRequest{SecretFiles: files, SecretFilesOnRestart: "drop"}, nil); err != nil {
			return fmt.Errorf("start: %w", err)
		}
	}
	return r.await(ctx, vm.GetId(), i.Spec.Port)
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

func (r Databases) await(ctx context.Context, vm string, port int32) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	for {
		ready, err := r.answers(ctx, vm, port)
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the database doesn't answer: %w", errors.Join(domain.ErrUnavailable, err))
		case <-time.After(readyPoll):
		}
	}
}

// credentialSQL has the server read the password from its file, so that it is in
// no command, no log and no error. role needs no quoting: domain.DatabaseSpec
// only takes lowercase letters, digits and underscores.
func credentialSQL(role, file string) string {
	return strings.NewReplacer("{role}", role, "{file}", file).Replace(`
DO $starport$
DECLARE password text := rtrim(pg_read_file('{file}'), E'\r\n');
BEGIN
	IF password = '' THEN
		RAISE EXCEPTION 'the password is empty';
	END IF;
	PERFORM set_config('password_encryption', 'scram-sha-256', true);
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '{role}') THEN
		CREATE ROLE {role};
	END IF;
	BEGIN
		EXECUTE format('ALTER ROLE {role} LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD %L', password);
	EXCEPTION WHEN OTHERS THEN
		RAISE EXCEPTION 'the password was not accepted';
	END;
	-- The image gave this password to the superuser as well.
	EXECUTE format('ALTER ROLE %I PASSWORD NULL', current_user);
	ALTER DATABASE {role} OWNER TO {role};
END
$starport$`)
}

// disconnectSQL ends the sessions that were opened with an older password.
func disconnectSQL(role string) string {
	return `SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE usename = '` + role + `'`
}

func psql(port int32, sql ...string) []string {
	cmd := []string{"psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-h", socket, "-p", strconv.Itoa(int(port)), "-U", "postgres", "-d", "postgres"}
	for _, s := range sql {
		cmd = append(cmd, "-c", s)
	}
	return cmd
}

func (r Databases) mustExec(ctx context.Context, i domain.Instance, otherwise error, cmd ...string) error {
	vm, err := r.instance(ctx, i)
	if err != nil {
		return err
	}
	if vm == nil {
		return fmt.Errorf("instance %d is gone: %w", i.Epoch, domain.ErrUnavailable)
	}
	ok, err := r.exec(ctx, vm.GetId(), cmd...)
	if err == nil && !ok {
		err = fmt.Errorf("%s failed: %w", cmd[0], otherwise)
	}
	return err
}

// SetCredential implements domain.DatabaseRuntime.
func (r Databases) SetCredential(ctx context.Context, i domain.Instance) error {
	// An instance that restarted has no password file any more, and only a new one
	// gets it: that is ErrStale.
	return r.mustExec(ctx, i, domain.ErrStale, psql(i.Spec.Port, credentialSQL(i.Spec.Role, secretsPath+passwordFile), disconnectSQL(i.Spec.Role))...)
}

// Check implements domain.DatabaseRuntime. A dump reads every row there is.
func (r Databases) Check(ctx context.Context, i domain.Instance) error {
	return r.mustExec(ctx, i, domain.ErrUnhealthy,
		"pg_dump", "-h", socket, "-p", strconv.Itoa(int(i.Spec.Port)), "-U", "postgres", "-d", i.Spec.Role, "-f", "/dev/null")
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
		// Its name is the address of the database, which the next instance needs. All
		// data is on the drive.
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
