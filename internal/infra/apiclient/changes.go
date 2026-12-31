// SPDX-License-Identifier: Apache-2.0

package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"

	starportv1 "github.com/Work-Fort/Proto/gen/go/workfort/starport/v1"
	"github.com/Work-Fort/Proto/wire"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Change is something to ask of Starport. The answer is the operation that does it.
type Change struct {
	path []string
	body proto.Message
	// of is the installation to change, or nil to create one.
	of *Ref
	// confirm is what the caller takes for the slug of the installation, if that matters.
	confirm *string
	// enrolls is the slug that a new installation needs an enrollment for, if a refusal
	// should say so.
	enrolls string
}

// Terms are what every change says besides what it is.
type Terms struct {
	// Key makes the change happen once, however often it is sent. Nil makes a new one.
	Key *string
	// Generation is the one that the change is based on. Nil is the present one.
	Generation *int64
}

const (
	keyField        = "idempotency_key"
	generationField = "expected_generation"
)

func changing(r Ref, body proto.Message, path ...string) Change {
	return Change{path: r.path(path...), body: body, of: &r}
}

// Create makes an installation. The file has a release, or the request of the API with
// a release in it. A slug or name that isn't empty replaces that of the file.
func Create(project string, file []byte, slug, name string) (Change, error) {
	in := &starportv1.CreateInstallationRequest{}
	err := parse(file, in, "release")
	if slug != "" {
		in.Slug = slug
	}
	if name != "" {
		in.DisplayName = name
	}
	return Change{path: []string{project, "installations"}, body: in}, err
}

// Start runs a stopped installation.
func Start(r Ref) Change { return changing(r, &starportv1.StartInstallationRequest{}, "start") }

// Stop stops an installation.
func Stop(r Ref) Change { return changing(r, &starportv1.StopInstallationRequest{}, "stop") }

// Uninstall removes an installation for good, if slug is its slug.
func Uninstall(r Ref, slug string) Change {
	c := changing(r, &starportv1.UninstallInstallationRequest{}, "uninstall")
	c.confirm = &slug
	return c
}

// Rollout deploys a release. The file has it, or the request of the API with it.
func Rollout(r Ref, file []byte) (Change, error) {
	in := &starportv1.RolloutRequest{}
	err := parse(file, in, "release")
	return changing(r, in, "rollouts"), err
}

// Rollback goes back to a revision.
func Rollback(r Ref, revision string) Change {
	return changing(r, &starportv1.RollbackRequest{RevisionId: revision}, "rollbacks")
}

// RunJob runs a job once. The file has the job, or the request of the API with it. A
// purpose that isn't empty replaces that of the file.
func RunJob(r Ref, file []byte, purpose string) (Change, error) {
	in := &starportv1.RunOneShotJobRequest{}
	if err := parse(file, in, "job"); err != nil {
		return Change{}, err
	}
	if purpose != "" {
		p := starportv1.OneShotJobPurpose_value["ONE_SHOT_JOB_PURPOSE_"+strings.ToUpper(purpose)]
		if p == 0 {
			return Change{}, errors.New("--purpose: want ad_hoc_bootstrap or ad_hoc_maintenance")
		}
		in.Purpose = starportv1.OneShotJobPurpose(p)
	}
	return changing(r, in, "jobs"), nil
}

// Backup backs the database up.
func Backup(r Ref) Change {
	return changing(r, &starportv1.CreateDatabaseBackupRequest{}, "database", "backups")
}

// Restore puts a backup on a new drive and goes on with that. A size of 0 is that of
// the present drive.
func Restore(r Ref, backup, target string, storageGiB int32) Change {
	return changing(r, &starportv1.RestoreDatabaseRequest{BackupId: backup, TargetName: target, TargetStorageGib: storageGiB}, "database", "restore")
}

// RotateCredentials gives the database another version of its password.
func RotateCredentials(r Ref, version string) Change {
	return changing(r, &starportv1.RotateDatabaseCredentialsRequest{CredentialVersion: version}, "database", "rotate-credentials")
}

// parse reads a file into the request in. If the file doesn't have the member part,
// it is that member. Unlike in answers, unknown members are errors: they are typos.
func parse(file []byte, in proto.Message, part protoreflect.Name) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(file, &members); err != nil {
		return fmt.Errorf("--file: want a JSON object: %w", err)
	}
	if _, whole := members[string(part)]; !whole {
		m := in.ProtoReflect()
		in = m.Mutable(m.Descriptor().Fields().ByName(part)).Message().Interface()
	}
	if err := protojson.Unmarshal(file, in); err != nil {
		return fmt.Errorf("--file: %s", clean(err.Error()))
	}
	return nil
}

// Do asks for a change. What the terms don't say is taken from the file of the change if
// it is there.
func (c *Client) Do(ctx context.Context, change Change, terms Terms) (*Answer, error) {
	m := proto.Clone(change.body).ProtoReflect()
	fields := m.Descriptor().Fields()
	key, generation := fields.ByName(keyField), fields.ByName(generationField)
	if terms.Key != nil {
		m.Set(key, protoreflect.ValueOfString(*terms.Key))
	} else if !m.Has(key) {
		m.Set(key, protoreflect.ValueOfString(uuid.NewString()))
	}
	if change.of != nil {
		if terms.Generation != nil {
			m.Set(generation, protoreflect.ValueOfInt64(*terms.Generation))
		}
		given := terms.Generation != nil || m.Has(generation)
		if !given || change.confirm != nil {
			now, err := c.present(ctx, change)
			if err != nil {
				return nil, err
			}
			if !given {
				m.Set(generation, protoreflect.ValueOfInt64(now))
			}
		}
	}
	body, err := wire.Marshal(m.Interface())
	if err != nil {
		return nil, err
	}
	raw, err := c.call(ctx, http.MethodPost, inProjects(change.path), nil, body, http.StatusAccepted)
	if err == nil {
		return &Answer{JSON: raw, layOut: started}, nil
	}
	// Starport may have accepted it unless it says that it didn't, or never got it.
	var invalid *idError
	var refused *Error
	var network *net.OpError
	if errors.As(err, &invalid) || errors.As(err, &refused) && refused.Status < 500 || errors.As(err, &network) && network.Op == "dial" {
		return nil, c.explain(ctx, change, err)
	}
	again := "--idempotency-key " + quote(m.Get(key).String())
	if generation != nil {
		again += fmt.Sprintf(" --expected-generation %d", m.Get(generation).Int())
	}
	return nil, fmt.Errorf("%w\nIt may have been accepted all the same. To send it again without doing it twice, add %s", err, again)
}

// present returns the generation of the installation, after checking the slug if there
// is one to confirm. Both are from the same answer.
func (c *Client) present(ctx context.Context, change Change) (int64, error) {
	var i interface{ GetGeneration() int64 }
	var err error
	if change.confirm == nil {
		s := &starportv1.InstallationStatus{}
		i, err = s, c.get(ctx, Status(*change.of), s)
	} else {
		s := &starportv1.Installation{}
		i, err = s, c.get(ctx, Installation(*change.of), s)
		if err == nil && s.GetSlug() != *change.confirm {
			return 0, fmt.Errorf("--confirm: the slug of the installation is %q, not %q. Nothing was changed", s.GetSlug(), *change.confirm)
		}
	}
	if err != nil {
		return 0, err
	}
	return i.GetGeneration(), nil
}

func (c *Client) get(ctx context.Context, r Resource, into proto.Message) error {
	a, err := c.Read(ctx, r)
	if err != nil {
		return err
	}
	if err := wire.Unmarshal(a.JSON, into); err != nil {
		return fmt.Errorf("the answer can't be read: %s", clean(err.Error()))
	}
	return nil
}

// started shows the operation of a change, and how to follow it.
func started(raw []byte) (*Text, error) {
	o := &starportv1.Operation{}
	if err := wire.Unmarshal(raw, o); err != nil {
		return nil, err
	}
	t := operation(o)
	ids := []string{o.GetProjectId(), o.GetInstallationId(), o.GetOperationId()}
	if !slices.Contains(ids, "") {
		t.Notes = append(t.Notes, fmt.Sprintf("Accepted. To see how it goes: starport operations get --project %s %s %s", quote(ids[0]), quote(ids[1]), quote(ids[2])))
	}
	return t, nil
}

// quote makes a value one word for a shell.
func quote(s string) string {
	s = clean(s)
	if s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("-_.:/@", r)
	}) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
