// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	starportv1 "github.com/Work-Fort/Proto/gen/go/workfort/starport/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/Work-Fort/Starport/internal/app"
	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	defaultPage = 50
	maxPage     = 200
	maxToken    = 1024
)

// token is what a page_token says. For binds it to a list and its caller.
type token struct {
	For   string        `json:"f"`
	After domain.Cursor `json:"a"`
}

// page is the part of a list that a call asks for.
type page struct {
	size  int
	after domain.Cursor
	scope string
}

func readPage(c call) (page, error) {
	q := c.URL.Query()
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", []string{string(c.who), c.URL.Path, q.Get("include_uninstalled")}))
	p := page{size: defaultPage, scope: hex.EncodeToString(sum[:12])}
	if raw := q.Get("page_size"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || n < 0 {
			return p, &domain.FieldError{Field: "page_size", Problem: "want 0 or more", Kind: domain.ErrInvalid}
		}
		if n > 0 {
			p.size = min(int(n), maxPage)
		}
	}
	if raw := q.Get("page_token"); raw != "" {
		var t token
		text, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || len(raw) > maxToken || json.Unmarshal(text, &t) != nil || t.For != p.scope || t.After == (domain.Cursor{}) {
			return p, &domain.FieldError{Field: "page_token", Problem: "isn't one of this list for this caller", Kind: domain.ErrInvalid}
		}
		p.after = t.After
	}
	return p, nil
}

// cut returns the entries of a page out of up to one more, and the token of the next.
func cut[T any](p page, found []T, at func(T) domain.Cursor) ([]T, string) {
	if len(found) <= p.size {
		return found, ""
	}
	found = found[:p.size]
	text, _ := json.Marshal(token{p.scope, at(found[p.size-1])}) // strings and numbers always work
	return found, base64.RawURLEncoding.EncodeToString(text)
}

func newest(at time.Time, id string) domain.Cursor {
	return domain.Cursor{Number: at.UnixMilli(), Text: id}
}

func (a *API) lists(handle func(string, int, func(call) (proto.Message, error)), all, one string) {
	handle("GET "+all, http.StatusOK, func(c call) (proto.Message, error) {
		include := false
		var wrong error
		if raw := c.URL.Query().Get("include_uninstalled"); raw != "" {
			var err error
			if include, err = strconv.ParseBool(raw); err != nil {
				wrong = &domain.FieldError{Field: "include_uninstalled", Problem: "want true or false", Kind: domain.ErrInvalid}
			}
		}
		p, err := readPage(c)
		if wrong == nil {
			wrong = err
		}
		found, err := a.Service.Installations(c.Context(), c.who, c.project, include, p.after, p.size+1)
		if err != nil {
			return nil, err
		}
		if wrong != nil {
			return nil, wrong
		}
		found, next := cut(p, found, func(s app.Status) domain.Cursor {
			if i := s.Installation; !i.UninstalledAt.IsZero() {
				return domain.Cursor{Text: i.Slug + " " + string(i.ID)} // how the store sorts these
			}
			return domain.Cursor{Text: s.Installation.Slug}
		})
		return &starportv1.ListInstallationsResponse{Installations: each(found, toInstallation), NextPageToken: next}, nil
	})
	list := func(path string, read func(c call, from domain.Lists, p page) (proto.Message, error)) {
		handle("GET "+one+path, http.StatusOK, func(c call) (proto.Message, error) {
			from, err := a.Service.Lists(c.Context(), c.who, c.project, c.id)
			if err != nil {
				return nil, err
			}
			p, err := readPage(c)
			if err != nil {
				return nil, err
			}
			return read(c, from, p)
		})
	}
	list("/revisions", func(c call, from domain.Lists, p page) (proto.Message, error) {
		found, err := from.Revisions(c.Context(), c.id, p.after, p.size+1)
		found, next := cut(p, found, func(r domain.Revision) domain.Cursor { return domain.Cursor{Number: r.Sequence} })
		return &starportv1.ListReleaseRevisionsResponse{Revisions: each(found, toRevision), NextPageToken: next}, err
	})
	list("/operations", func(c call, from domain.Lists, p page) (proto.Message, error) {
		found, err := from.Operations(c.Context(), c.id, p.after, p.size+1)
		found, next := cut(p, found, func(o domain.Operation) domain.Cursor { return newest(o.CreatedAt, string(o.ID)) })
		return &starportv1.ListOperationsResponse{Operations: each(found, toOperation), NextPageToken: next}, err
	})
	list("/database/backups", func(c call, from domain.Lists, p page) (proto.Message, error) {
		found, err := from.Backups(c.Context(), c.id, p.after, p.size+1)
		found, next := cut(p, found, func(b domain.Backup) domain.Cursor { return newest(b.CreatedAt, string(b.ID)) })
		return &starportv1.ListDatabaseBackupsResponse{Backups: each(found, toBackup), NextPageToken: next}, err
	})
	list("/jobs", func(c call, from domain.Lists, p page) (proto.Message, error) {
		found, err := from.JobRuns(c.Context(), c.id, p.after, p.size+1)
		found, next := cut(p, found, func(r domain.JobRun) domain.Cursor { return newest(r.CreatedAt, string(r.ID)) })
		return &starportv1.ListOneShotJobRunsResponse{JobRuns: each(found, toJobRun), NextPageToken: next}, err
	})
}

func each[From, To any](in []From, to func(From) To) []To {
	out := make([]To, len(in))
	for i := range in {
		out[i] = to(in[i])
	}
	return out
}

// unknownEnum reports whether a message has an enum number that its type doesn't name,
// at any level. protojson only refuses unknown names.
func unknownEnum(m protoreflect.Message) (found bool) {
	check := func(f protoreflect.FieldDescriptor, v protoreflect.Value) {
		switch f.Kind() {
		case protoreflect.EnumKind:
			found = found || f.Enum().Values().ByNumber(v.Enum()) == nil
		case protoreflect.MessageKind, protoreflect.GroupKind:
			found = found || unknownEnum(v.Message())
		}
	}
	m.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case f.IsList():
			for i := range v.List().Len() {
				check(f, v.List().Get(i))
			}
		case f.IsMap():
			v.Map().Range(func(_ protoreflect.MapKey, v protoreflect.Value) bool {
				check(f.MapValue(), v)
				return !found
			})
		default:
			check(f, v)
		}
		return !found
	})
	return found
}
