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

// installations serves workfort.starport.v1.
func (a *API) installations(mux *http.ServeMux) {
	const all = "/api/v1/projects/{project}/installations"
	const one = all + "/{installation}"
	handle := func(pattern string, status int, run func(call) (proto.Message, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			who, err := a.identify(r)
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
	handle("POST "+one+"/rollouts", http.StatusAccepted, func(c call) (proto.Message, error) {
		in := &starportv1.RolloutRequest{}
		return a.change(c, in, func() (domain.Change, error) {
			release, err := fromRelease(in.GetRelease())
			return domain.Change{Kind: domain.OperationRollout, Key: in.GetIdempotencyKey(), Expected: in.GetExpectedGeneration(), Release: release}, err
		})
	})
	handle("POST "+one+"/stop", http.StatusAccepted, func(c call) (proto.Message, error) {
		in := &starportv1.StopInstallationRequest{}
		return a.change(c, in, func() (domain.Change, error) {
			return domain.Change{Kind: domain.OperationStop, Key: in.GetIdempotencyKey(), Expected: in.GetExpectedGeneration()}, nil
		})
	})
	handle("POST "+one+"/start", http.StatusAccepted, func(c call) (proto.Message, error) {
		in := &starportv1.StartInstallationRequest{}
		return a.change(c, in, func() (domain.Change, error) {
			return domain.Change{Kind: domain.OperationStart, Key: in.GetIdempotencyKey(), Expected: in.GetExpectedGeneration()}, nil
		})
	})
}

func (a *API) create(c call) (proto.Message, error) {
	in := &starportv1.CreateInstallationRequest{}
	return a.change(c, in, func() (domain.Change, error) {
		release, err := fromRelease(in.GetRelease())
		return domain.Change{Kind: domain.OperationDeploy, Key: in.GetIdempotencyKey(), Slug: in.GetSlug(),
			DisplayName: in.GetDisplayName(), Release: release}, err
	})
}

// change checks what the caller may do before it reads the request into in.
func (a *API) change(c call, in proto.Message, read func() (domain.Change, error)) (proto.Message, error) {
	if err := a.Service.MayChange(c.Context(), c.who, c.project, c.id); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(c.Body)
	if err != nil {
		return nil, &domain.FieldError{Problem: "the body can't be read or is too large", Kind: domain.ErrInvalid}
	}
	// Unknown fields and enum names are refused. The cause isn't passed on: it can
	// quote what was sent.
	if err := (protojson.UnmarshalOptions{}).Unmarshal(body, in); err != nil {
		return nil, &domain.FieldError{Problem: "the body isn't a " + string(in.ProtoReflect().Descriptor().FullName()), Kind: domain.ErrInvalid}
	}
	out, err := read()
	if err != nil {
		return nil, err
	}
	out.Caller, out.ProjectID, out.Installation = c.who, c.project, c.id
	o, err := a.Service.Submit(c.Context(), out)
	if err != nil {
		return nil, err
	}
	return toOperation(o), nil
}

func (a *API) identify(r *http.Request) (domain.Principal, error) {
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
		w.Header().Set("WWW-Authenticate", "Bearer")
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
	case errors.Is(err, domain.ErrConflict):
		set(http.StatusConflict, starportv1.StarportErrorCode_STARPORT_ERROR_CODE_ALREADY_EXISTS, "The slug is taken.")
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
