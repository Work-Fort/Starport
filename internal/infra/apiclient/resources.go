// SPDX-License-Identifier: Apache-2.0

package apiclient

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	starportv1 "github.com/Work-Fort/Proto/gen/go/workfort/starport/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"
)

// Resource is something to read, and how to show it.
type Resource struct {
	path   []string // below /api/v1/projects
	query  url.Values
	layOut func([]byte) (*Text, error)
}

// Page is the part of a list to read. Starport chooses for what is nil or empty.
type Page struct {
	Size  *int
	Token string
}

func (p Page) query() url.Values {
	q := url.Values{}
	if p.Size != nil { // also one that Starport refuses
		q.Set("page_size", strconv.Itoa(*p.Size))
	}
	if p.Token != "" {
		q.Set("page_token", p.Token)
	}
	return q
}

// Ref names an installation.
type Ref struct{ Project, Installation string }

func (r Ref) path(more ...string) []string {
	return append([]string{r.Project, "installations", r.Installation}, more...)
}

// as reads the answer into a new message, and shows it.
func as[M any, P interface {
	*M
	proto.Message
}](show func(*Text, P)) func([]byte) (*Text, error) {
	return func(raw []byte) (*Text, error) {
		m, t := P(new(M)), &Text{}
		if err := wire.Unmarshal(raw, m); err != nil {
			return nil, err
		}
		show(t, m)
		return t, nil
	}
}

// Projects are those in which the caller may read something.
func Projects() Resource {
	return Resource{layOut: func(raw []byte) (*Text, error) {
		// Not in Proto.
		var in struct {
			Principal string `json:"principal"`
			Projects  []struct {
				ID          string              `json:"project_id"`
				Permissions []string            `json:"permissions"`
				Grants      map[string][]string `json:"installation_grants"`
			} `json:"projects"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		t := &Text{}
		if in.Principal != "" {
			t.Notes = append(t.Notes, "Signed in as "+clean(in.Principal)+".")
		}
		var found [][]string
		for _, p := range in.Projects {
			var grants []string
			for _, id := range slices.Sorted(maps.Keys(p.Grants)) {
				grants = append(grants, id+"="+strings.Join(p.Grants[id], ","))
			}
			found = append(found, []string{p.ID, strings.Join(p.Permissions, ","), strings.Join(grants, " ")})
		}
		t.list("projects", "", []string{"PROJECT", "PERMISSIONS", "INSTALLATION GRANTS"}, found)
		return t, nil
	}}
}

// Installations are those of a project.
func Installations(project string, uninstalled bool, p Page) Resource {
	q := p.query()
	if uninstalled {
		q.Set("include_uninstalled", "true")
	}
	return Resource{path: []string{project, "installations"}, query: q, layOut: as(func(t *Text, m *starportv1.ListInstallationsResponse) {
		t.list("installations", m.GetNextPageToken(), []string{"ID", "SLUG", "NAME", "STATE", "GENERATION", "DATABASE", "UPDATED"},
			rows(m.GetInstallations(), func(i *starportv1.Installation) []string {
				db := "none"
				if d := i.GetManagedDatabase(); d != nil {
					db = word(d.GetState())
				}
				return []string{i.GetInstallationId(), i.GetSlug(), i.GetDisplayName(), word(i.GetLifecycleState()), number(i.GetGeneration()), db, moment(i.GetUpdatedAt())}
			}))
	})}
}

// Installation is one installation.
func Installation(r Ref) Resource {
	return Resource{path: r.path(), layOut: as(func(t *Text, i *starportv1.Installation) {
		t.details("ID", i.GetInstallationId(), "Project", i.GetProjectId(), "Slug", i.GetSlug(), "Name", i.GetDisplayName(),
			"State", word(i.GetLifecycleState()), "Desired state", word(i.GetDesiredState()), "Generation", number(i.GetGeneration()),
			"Active revision", i.GetActiveRevisionId(), "Last healthy revision", i.GetLastHealthyRevisionId(), "Pending revision", i.GetPendingRevisionId(),
			"Network", i.GetNetworkRef(), "Uninstall requested", yes(i.GetUninstallRequested()), "Uninstalled", moment(i.GetUninstalledAt()),
			"Created", moment(i.GetCreatedAt()), "Created by", actor(i.GetCreatedBy()),
			"Updated", moment(i.GetUpdatedAt()), "Updated by", actor(i.GetUpdatedBy()))
		t.database(i.GetManagedDatabase())
		t.ingress(i.GetIngress())
	})}
}

// Status is what an installation does now.
func Status(r Ref) Resource {
	return Resource{path: r.path("status"), layOut: as(func(t *Text, s *starportv1.InstallationStatus) {
		t.details("ID", s.GetInstallationId(), "Project", s.GetProjectId(), "State", word(s.GetLifecycleState()), "Desired state", word(s.GetDesiredState()),
			"Generation", number(s.GetGeneration()), "Observed generation", number(s.GetObservedGeneration()),
			"Current operation", s.GetCurrentOperationId(), "Observed", moment(s.GetObservedAt()))
		t.section("Components", []string{"NAME", "HEALTH", "REVISION", "RESTARTS", "SECRETS"}, rows(s.GetComponents(), func(c *starportv1.ComponentStatus) []string {
			secrets := "ok"
			if c.GetSecretsMissing() {
				secrets = "missing"
			}
			return []string{c.GetName(), word(c.GetHealth()), c.GetRevisionId(), number(c.GetRestarts()), secrets}
		}))
		t.database(s.GetDatabase())
		t.ingress(s.GetIngress())
		t.section("Image pins", []string{"NAME", "TYPE", "PURPOSE", "STATE", "IMAGE", "PIN", "KEPT UNTIL"}, rows(s.GetPins(), func(p *starportv1.PinStatus) []string {
			return []string{p.GetName(), word(p.GetSubject()), word(p.GetPurpose()), word(p.GetState()), image(p.GetImage()), p.GetPinName(), moment(p.GetKeepUntil())}
		}))
	})}
}

func (t *Text) database(d *starportv1.ManagedDatabase) {
	if d == nil {
		return
	}
	drives := strings.Join(d.GetRetainedDriveRefs(), ",")
	if drives == "" {
		drives = "none"
	}
	t.section("Database", []string{"ID", "STATE", "VERSION", "STORAGE", "DRIVE", "RETAINED DRIVES", "CREDENTIAL VERSION", "LAST BACKUP"}, [][]string{{
		d.GetDatabaseId(), word(d.GetState()), d.GetEngineVersion(), fmt.Sprintf("%d GiB", d.GetStorageGib()), d.GetDriveRef(), drives,
		d.GetCredentialVersion(), moment(d.GetLastBackupAt())}})
}

func (t *Text) ingress(bindings []*starportv1.IngressBinding) {
	t.section("Ingress", []string{"SLOT", "HOST", "COMPONENT", "VISIBILITY", "STATE", "UPSTREAM TLS", "CHECKED"}, rows(bindings, func(b *starportv1.IngressBinding) []string {
		hop := "off"
		if b.GetProtectedHopVerified() {
			hop = "verified"
		} else if b.GetUpstreamTlsServerName() != "" {
			hop = "not verified"
		}
		if name := b.GetUpstreamTlsServerName(); name != "" {
			hop += " " + name
			if b.GetUpstreamTlsInternalCaConfigured() {
				hop += " (internal CA)"
			}
		}
		return []string{b.GetIngressSlot(), b.GetHost(), b.GetFrontComponent() + ":" + b.GetFrontPort(), word(b.GetVisibility()), word(b.GetState()), hop, moment(b.GetVerifiedAt())}
	}))
}

// Revisions are those of an installation, the newest first.
func Revisions(r Ref, p Page) Resource {
	return Resource{path: r.path("revisions"), query: p.query(), layOut: as(func(t *Text, m *starportv1.ListReleaseRevisionsResponse) {
		t.list("revisions", m.GetNextPageToken(), []string{"REVISION", "ID", "COMPONENTS", "CREATED", "CREATED BY"},
			rows(m.GetRevisions(), func(r *starportv1.ReleaseRevision) []string {
				var names []string
				for _, c := range r.GetComponents() {
					names = append(names, c.GetName())
				}
				return []string{number(r.GetSequence()), r.GetRevisionId(), strings.Join(names, ","), moment(r.GetCreatedAt()), actor(r.GetCreatedBy())}
			}))
	})}
}

// Revision is one revision. Its environment, secret references and probes are only in the JSON.
func Revision(r Ref, id string) Resource {
	return Resource{path: r.path("revisions", id), layOut: as(func(t *Text, r *starportv1.ReleaseRevision) {
		t.details("ID", r.GetRevisionId(), "Project", r.GetProjectId(), "Installation", r.GetInstallationId(), "Revision", number(r.GetSequence()),
			"Schema version", r.GetSchemaVersion(), "Created", moment(r.GetCreatedAt()), "Created by", actor(r.GetCreatedBy()))
		t.section("Components", []string{"NAME", "ROLE", "IMAGE", "CORES", "MEMORY", "PORTS"}, rows(r.GetComponents(), func(c *starportv1.ComponentSpec) []string {
			var ports []string
			for _, p := range c.GetPorts() {
				ports = append(ports, fmt.Sprintf("%s:%d", p.GetName(), p.GetPort()))
			}
			return []string{c.GetName(), word(c.GetRole()), image(c.GetImage()), number(c.GetResources().GetCores()),
				fmt.Sprintf("%d MiB", c.GetResources().GetMemoryMib()), strings.Join(ports, ",")}
		}))
		if d := r.GetDatabase(); d != nil {
			t.section("Database", []string{"VERSION", "IMAGE", "STORAGE", "CREDENTIAL VERSION"},
				[][]string{{d.GetEngineVersion(), image(d.GetImage()), fmt.Sprintf("%d GiB", d.GetStorageGib()), d.GetCredentialVersion()}})
		}
		t.section("Ingress", []string{"SLOT", "COMPONENT", "VISIBILITY"}, rows(r.GetIngress(), func(i *starportv1.IngressIntent) []string {
			return []string{i.GetIngressSlot(), i.GetFrontComponent() + ":" + i.GetFrontPort(), word(i.GetVisibility())}
		}))
		if j := r.GetPreSwitchJob(); j != nil {
			t.section("Migration", []string{"NAME", "IMAGE"}, [][]string{{j.GetName(), image(j.GetImage())}})
		}
	})}
}

// Operations are those of an installation, the newest first.
func Operations(r Ref, p Page) Resource {
	return Resource{path: r.path("operations"), query: p.query(), layOut: as(func(t *Text, m *starportv1.ListOperationsResponse) {
		t.list("operations", m.GetNextPageToken(), []string{"ID", "OPERATION", "STATE", "GENERATION", "STARTED", "FINISHED", "ERROR"},
			rows(m.GetOperations(), func(o *starportv1.Operation) []string {
				return []string{o.GetOperationId(), word(o.GetKind()), word(o.GetState()), number(o.GetGeneration()), moment(o.GetCreatedAt()), moment(o.GetFinishedAt()), o.GetError().GetMessage()}
			}))
	})}
}

// Operation is one operation.
func Operation(r Ref, id string) Resource {
	return Resource{path: r.path("operations", id), layOut: as(func(t *Text, o *starportv1.Operation) { *t = *operation(o) })}
}

func operation(o *starportv1.Operation) *Text {
	t := &Text{}
	t.details(append([]string{"ID", o.GetOperationId(), "Project", o.GetProjectId(), "Installation", o.GetInstallationId(), "Operation", word(o.GetKind()),
		"State", word(o.GetState()), "Generation", number(o.GetGeneration()), "Target revision", o.GetTargetRevisionId(), "Backup", o.GetBackupId(),
		"Job run", o.GetJobRunId(), "Started", moment(o.GetCreatedAt()), "Updated", moment(o.GetUpdatedAt()), "Finished", moment(o.GetFinishedAt()),
		"Created by", actor(o.GetCreatedBy())}, failure(o.GetError())...)...)
	return t
}

// Backups are those of the installation's database, the newest first.
func Backups(r Ref, p Page) Resource {
	return Resource{path: r.path("database", "backups"), query: p.query(), layOut: as(func(t *Text, m *starportv1.ListDatabaseBackupsResponse) {
		t.list("backups", m.GetNextPageToken(), []string{"ID", "STATE", "VERSION", "SIZE", "CREATED", "COMPLETED"},
			rows(m.GetBackups(), func(b *starportv1.DatabaseBackup) []string {
				much := unknown
				if b.GetState() == starportv1.DatabaseBackupState_DATABASE_BACKUP_STATE_COMPLETED {
					much = size(b.GetSizeBytes())
				}
				return []string{b.GetBackupId(), word(b.GetState()), b.GetEngineVersion(), much, moment(b.GetCreatedAt()), moment(b.GetCompletedAt())}
			}))
	})}
}

// Jobs are the job runs of an installation, the newest first.
func Jobs(r Ref, p Page) Resource {
	return Resource{path: r.path("jobs"), query: p.query(), layOut: as(func(t *Text, m *starportv1.ListOneShotJobRunsResponse) {
		t.list("jobs", m.GetNextPageToken(), []string{"ID", "JOB", "PURPOSE", "STATE", "EXIT CODE", "STARTED", "FINISHED", "ERROR"},
			rows(m.GetJobRuns(), func(j *starportv1.OneShotJobRun) []string {
				return []string{j.GetJobRunId(), j.GetSpec().GetName(), word(j.GetPurpose()), word(j.GetState()), exitCode(j), moment(j.GetStartedAt()), moment(j.GetFinishedAt()), j.GetError().GetMessage()}
			}))
	})}
}

// Job is one job run.
func Job(r Ref, id string) Resource {
	return Resource{path: r.path("jobs", id), layOut: as(func(t *Text, j *starportv1.OneShotJobRun) {
		t.details(append([]string{"ID", j.GetJobRunId(), "Project", j.GetProjectId(), "Installation", j.GetInstallationId(), "Job", j.GetSpec().GetName(),
			"Purpose", word(j.GetPurpose()), "State", word(j.GetState()), "Exit code", exitCode(j), "Generation", number(j.GetGeneration()),
			"Operation", j.GetOperationId(), "Image", image(j.GetSpec().GetImage()), "Created", moment(j.GetCreatedAt()), "Created by", actor(j.GetCreatedBy()),
			"Started", moment(j.GetStartedAt()), "Finished", moment(j.GetFinishedAt())}, failure(j.GetError())...)...)
	})}
}

func failure(e *starportv1.StarportError) []string {
	if e == nil {
		return nil
	}
	return []string{"Error", suffix(e.GetCode()) + ": " + e.GetMessage()}
}

func exitCode(j *starportv1.OneShotJobRun) string {
	if j.ExitCode == nil {
		return unknown
	}
	return number(j.GetExitCode())
}

func number[N int32 | int64](n N) string { return strconv.FormatInt(int64(n), 10) }
