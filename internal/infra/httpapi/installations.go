// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	starportv1 "github.com/Work-Fort/Proto/gen/go/workfort/starport/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Starport/internal/domain"
)

// call is a request of a known caller.
type call struct {
	*http.Request
	who     domain.Principal
	project string
	id      domain.InstallationID
}

// installations serves workfort.starport.v1 to the callers that identify knows.
func (a *API) installations(mux *http.ServeMux, identify Identify) {
	const all = "/api/v1/projects/{project}/installations"
	const one = all + "/{installation}"
	handle := func(pattern string, status int, run func(call) (proto.Message, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			who, err := identify(r)
			var out proto.Message
			if err == nil {
				out, err = run(call{r, who, r.PathValue("project"), domain.InstallationID(r.PathValue("installation"))})
			}
			if err != nil {
				refuse(w, err)
				return
			}
			writeProto(w, status, out)
		})
	}
	handle("POST "+all, http.StatusAccepted, a.create)
	handle("GET "+one, http.StatusOK, func(c call) (proto.Message, error) {
		s, err := a.Service.Status(c.Context(), c.who, c.project, c.id)
		if err != nil {
			return nil, err
		}
		return toInstallation(s), nil
	})
	handle("GET "+one+"/status", http.StatusOK, func(c call) (proto.Message, error) {
		s, err := a.Service.Status(c.Context(), c.who, c.project, c.id)
		if err != nil {
			return nil, err
		}
		return toStatus(s), nil
	})
	handle("GET "+one+"/advisories", http.StatusOK, func(c call) (proto.Message, error) {
		w, err := a.Service.Warnings(c.Context(), c.who, c.project, c.id)
		if err != nil {
			return nil, err
		}
		return toAdvisories(w), nil
	})
	handle("GET "+one+"/revisions/{revision}", http.StatusOK, func(c call) (proto.Message, error) {
		r, err := a.Service.Revision(c.Context(), c.who, c.project, c.id, domain.RevisionID(c.PathValue("revision")))
		if err != nil {
			return nil, err
		}
		return toRevision(r), nil
	})
	handle("GET "+one+"/operations/{operation}", http.StatusOK, func(c call) (proto.Message, error) {
		o, err := a.Service.Operation(c.Context(), c.who, c.project, c.id, domain.OperationID(c.PathValue("operation")))
		if err != nil {
			return nil, err
		}
		return toOperation(o), nil
	})
	a.lists(handle, all, one)
	handle("GET "+one+"/jobs/{run}", http.StatusOK, func(c call) (proto.Message, error) {
		r, err := a.Service.JobRun(c.Context(), c.who, c.project, c.id, domain.JobRunID(c.PathValue("run")))
		if err != nil {
			return nil, err
		}
		return toJobRun(r), nil
	})
	a.tasks(handle, one)
	handle("POST "+one+"/rollbacks", http.StatusAccepted, func(c call) (proto.Message, error) {
		in := &starportv1.RollbackRequest{}
		return a.change(c, domain.OperationRollback, in, func() domain.Change {
			return domain.Change{Key: in.GetIdempotencyKey(), Expected: in.GetExpectedGeneration(), Revision: domain.RevisionID(in.GetRevisionId())}
		})
	})
	handle("POST "+one+"/uninstall", http.StatusAccepted, func(c call) (proto.Message, error) {
		in := &starportv1.UninstallInstallationRequest{}
		return a.change(c, domain.OperationUninstall, in, func() domain.Change {
			return domain.Change{Key: in.GetIdempotencyKey(), Expected: in.GetExpectedGeneration()}
		})
	})
	handle("POST "+one+"/rollouts", http.StatusAccepted, func(c call) (proto.Message, error) {
		in := &starportv1.RolloutRequest{}
		return a.change(c, domain.OperationRollout, in, func() domain.Change {
			return domain.Change{Key: in.GetIdempotencyKey(), Expected: in.GetExpectedGeneration(), Release: fromRelease(in.GetRelease()),
				Imports: fromImports(in.GetArtifactImports())}
		})
	})
	handle("POST "+one+"/stop", http.StatusAccepted, func(c call) (proto.Message, error) {
		in := &starportv1.StopInstallationRequest{}
		return a.change(c, domain.OperationStop, in, func() domain.Change {
			return domain.Change{Key: in.GetIdempotencyKey(), Expected: in.GetExpectedGeneration()}
		})
	})
	handle("POST "+one+"/start", http.StatusAccepted, func(c call) (proto.Message, error) {
		in := &starportv1.StartInstallationRequest{}
		return a.change(c, domain.OperationStart, in, func() domain.Change {
			return domain.Change{Key: in.GetIdempotencyKey(), Expected: in.GetExpectedGeneration()}
		})
	})
}

func (a *API) create(c call) (proto.Message, error) {
	in := &starportv1.CreateInstallationRequest{}
	return a.change(c, domain.OperationDeploy, in, func() domain.Change {
		return domain.Change{Key: in.GetIdempotencyKey(), Slug: in.GetSlug(), DisplayName: in.GetDisplayName(), Release: fromRelease(in.GetRelease()),
			Imports: fromImports(in.GetArtifactImports())}
	})
}

// tasks serves what is done with a database, and ad hoc jobs.
func (a *API) tasks(handle func(string, int, func(call) (proto.Message, error)), one string) {
	task := func(path string, kind domain.OperationKind, read func() (proto.Message, func() domain.NewTask)) {
		handle("POST "+one+path, http.StatusAccepted, func(c call) (proto.Message, error) {
			if err := a.Tasks.MayRequest(c.Context(), c.who, c.project, c.id, kind); err != nil {
				return nil, err
			}
			in, get := read()
			if err := decode(c, in); err != nil {
				return nil, err
			}
			n := get()
			n.InstallationID, n.Kind = c.id, kind
			t, err := a.Tasks.Request(c.Context(), c.who, c.project, n)
			if err != nil {
				return nil, err
			}
			o, err := a.Tasks.Operation(c.Context(), t)
			if err != nil {
				return nil, err
			}
			return toOperation(o), nil
		})
	}
	task("/database/backups", domain.OperationBackup, func() (proto.Message, func() domain.NewTask) {
		in := &starportv1.CreateDatabaseBackupRequest{}
		return in, func() domain.NewTask {
			return domain.NewTask{IdempotencyKey: in.GetIdempotencyKey(), Expected: in.GetExpectedGeneration()}
		}
	})
	task("/database/restore", domain.OperationRestore, func() (proto.Message, func() domain.NewTask) {
		in := &starportv1.RestoreDatabaseRequest{}
		return in, func() domain.NewTask {
			return domain.NewTask{IdempotencyKey: in.GetIdempotencyKey(), Expected: in.GetExpectedGeneration(),
				BackupID: domain.BackupID(in.GetBackupId()), Target: in.GetTargetName(), StorageGiB: in.GetTargetStorageGib()}
		}
	})
	task("/database/rotate-credentials", domain.OperationRotate, func() (proto.Message, func() domain.NewTask) {
		in := &starportv1.RotateDatabaseCredentialsRequest{}
		return in, func() domain.NewTask {
			return domain.NewTask{IdempotencyKey: in.GetIdempotencyKey(), Expected: in.GetExpectedGeneration(), Version: in.GetCredentialVersion()}
		}
	})
	task("/jobs", domain.OperationJob, func() (proto.Message, func() domain.NewTask) {
		in := &starportv1.RunOneShotJobRequest{}
		return in, func() domain.NewTask {
			n := domain.NewTask{IdempotencyKey: in.GetIdempotencyKey(), Expected: in.GetExpectedGeneration(), Purpose: purposes[in.GetPurpose()]}
			if job := fromJob(in.GetJob()); job != nil {
				n.Job = *job
			}
			return n
		}
	})
}

// change checks what the caller may do before it reads the request into in.
func (a *API) change(c call, kind domain.OperationKind, in proto.Message, read func() domain.Change) (proto.Message, error) {
	if err := a.Service.MayChange(c.Context(), c.who, c.project, c.id, kind); err != nil {
		return nil, err
	}
	if err := decode(c, in); err != nil {
		return nil, err
	}
	out := read()
	out.Kind, out.Caller, out.ProjectID, out.Installation = kind, c.who, c.project, c.id
	o, err := a.Service.Submit(c.Context(), out)
	if err != nil {
		return nil, err
	}
	return toOperation(o), nil
}

// decode reads the body into in. Unknown fields, and unknown names and numbers of
// enums, are refused. The cause isn't passed on: it can quote what was sent.
func decode(c call, in proto.Message) error {
	body, err := io.ReadAll(c.Body)
	if err != nil {
		return &domain.FieldError{Problem: "the body can't be read or is too large", Kind: domain.ErrInvalid}
	}
	if err := (protojson.UnmarshalOptions{}).Unmarshal(body, in); err != nil || unknownEnum(in.ProtoReflect()) {
		return &domain.FieldError{Problem: "the body isn't a " + string(in.ProtoReflect().Descriptor().FullName()), Kind: domain.ErrInvalid}
	}
	return nil
}

// byToken never looks at certificates.
func (a *API) byToken(r *http.Request) (domain.Principal, error) {
	if a.Tokens == nil {
		return "", domain.ErrUnavailable // nobody can be known
	}
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", domain.ErrUnauthenticated
	}
	return a.Tokens.Verify(token)
}

// refuse answers a call that failed. What isn't meant for callers is only logged.
func refuse(w http.ResponseWriter, err error) {
	status, out := http.StatusInternalServerError, &starportv1.StarportError{
		Code: starportv1.StarportErrorCode_STARPORT_ERROR_CODE_INTERNAL, Message: "internal error"}
	set := func(code int, name starportv1.StarportErrorCode, message string) {
		status, out.Code, out.Message = code, name, message
	}
	var field *domain.FieldError
	var stale *domain.StaleGenerationError
	var open *domain.InProgressError
	switch {
	case errors.Is(err, domain.ErrUnauthenticated):
		set(http.StatusUnauthorized, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_UNAUTHENTICATED, "Sign in with a valid token.")
		if !errors.As(err, &field) { // an error with an explanation isn't about a token
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
	case errors.Is(err, domain.ErrUnavailable):
		slog.Warn("a request can't be decided", "err", err)
		set(http.StatusServiceUnavailable, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_UNAVAILABLE, "Try again later, with the same idempotency_key.")
		w.Header().Set("Retry-After", "5")
	case errors.Is(err, domain.ErrNotFound):
		set(http.StatusNotFound, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_NOT_FOUND, "There is no such thing, or you may not read it.")
	case errors.Is(err, domain.ErrPermissionDenied):
		set(http.StatusForbidden, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_PERMISSION_DENIED, "You or the installation may not do this.")
	case errors.Is(err, domain.ErrIdempotencyMismatch):
		set(http.StatusConflict, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_IDEMPOTENCY_CONFLICT, "The idempotency_key was used for another request.")
	case errors.Is(err, domain.ErrUninstalled):
		set(http.StatusConflict, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_INSTALLATION_UNINSTALLED, "The installation was uninstalled.")
	case errors.As(err, &stale):
		set(http.StatusConflict, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_STALE_GENERATION, "The installation has changed. Read it again.")
		out.CurrentGeneration = stale.Current
	case errors.As(err, &open):
		set(http.StatusConflict, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_OPERATION_IN_PROGRESS, "Another operation hasn't ended.")
		out.OperationId = string(open.Operation)
	case errors.Is(err, domain.ErrRollbackBlocked):
		set(http.StatusConflict, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_ROLLBACK_BLOCKED, "There is no way back to that revision. Roll out a new release.")
	case errors.Is(err, domain.ErrSingleWriter):
		set(http.StatusConflict, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_SINGLE_WRITER_CONFLICT, "Something else may still write to the drive.")
	case errors.Is(err, domain.ErrOutcomeUnknown):
		set(http.StatusConflict, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_MIGRATION_OUTCOME_UNKNOWN, "It isn't known yet whether the migration succeeded.")
	case errors.Is(err, domain.ErrNotAutomatic):
		set(http.StatusUnprocessableEntity, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_MIGRATION_NOT_AUTOMATIC, "Starport doesn't run such a migration or upgrade.")
	case errors.Is(err, domain.ErrExposureUnsupported):
		set(http.StatusUnprocessableEntity, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_EXPOSURE_UNSUPPORTED, "The ingress slot isn't approved for this visibility.")
	case errors.Is(err, domain.ErrNotReady):
		set(http.StatusServiceUnavailable, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_UNAVAILABLE, "The database isn't ready yet. Try again later.")
		w.Header().Set("Retry-After", "5")
	case errors.Is(err, domain.ErrConflict):
		set(http.StatusConflict, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_ALREADY_EXISTS, "The name is taken.")
	case errors.Is(err, domain.ErrInvalid):
		set(http.StatusBadRequest, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_INVALID_ARGUMENT, "The request is invalid.")
	default:
		slog.Error("a request failed", "err", err)
	}
	if errors.As(err, &field) {
		out.Field = field.Field
		out.Message = field.Problem
	}
	writeProto(w, status, out)
}

func writeProto(w http.ResponseWriter, status int, m proto.Message) {
	body, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
	var compact bytes.Buffer // protojson varies its whitespace on purpose
	if err == nil {
		err = json.Compact(&compact, body)
	}
	if err != nil {
		slog.Error("encode response", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, status, json.RawMessage(compact.Bytes()))
}
