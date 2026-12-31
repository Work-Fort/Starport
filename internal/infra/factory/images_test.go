// SPDX-License-Identifier: Apache-2.0

package factory

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
)

type registry struct{ url string }

func (r registry) Settings(context.Context) (domain.Settings, error) {
	return domain.Settings{FactoryURL: r.url}, nil
}

func (registry) Credential(context.Context, string) (domain.Secret, error) {
	return domain.NewSecret([]byte("hunter2")), nil
}

// images serves the repository repo_web, and the rest with next.
func images(t *testing.T, next http.HandlerFunc) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/repositories/repo_web", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"image_repo_id":"repo_web","full_name":"apps/web"}`))
	})
	mux.HandleFunc("GET /v2/token", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"token":"hunter3"}`)) })
	mux.HandleFunc("/v2/apps/web/", next)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	r := registry{server.URL}
	return New(r, r)
}

var pushes = domain.Enrollment{PushCredential: "push"}

func TestBlobInAStorageOfItsOwn(t *testing.T) {
	const content = `{"os":"linux"}`
	d := domain.Descriptor{Digest: domain.DigestOf([]byte(content)), Size: int64(len(content))}
	for name, c := range map[string]struct {
		status int
		body   string
		want   error
	}{
		"there":      {200, content, nil},
		"other":      {200, "hunter2", domain.ErrUnavailable},
		"refused":    {403, "", domain.ErrUnavailable},
		"leads away": {307, "", domain.ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Header.Get("Authorization") != "" || r.URL.Query().Get("signature") != "hunter4" {
					t.Errorf("the storage got %v, %s", r.Header, r.URL)
				}
				w.Header().Set("Location", "/elsewhere?signature=hunter4")
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer storage.Close()
			client := images(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer hunter3" {
					t.Error("Factory didn't get its token")
				}
				w.Header().Set("Location", storage.URL+"/object?signature=hunter4")
				w.WriteHeader(http.StatusTemporaryRedirect)
			})
			got, err := client.Blob(t.Context(), pushes, "repo_web", d)
			if !errors.Is(err, c.want) || c.want == nil && string(got) != content {
				t.Errorf("got %q, %v", got, err)
			}
			if err != nil && strings.Contains(err.Error(), "hunter") {
				t.Errorf("the error shows the link: %v", err)
			}
			if calls != 1 {
				t.Errorf("%d calls", calls)
			}
		})
	}
}

func TestRegistryRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		code   string
		want   error
	}{
		"no grant":             {401, "UNAUTHORIZED", domain.ErrPermissionDenied},
		"denied":               {403, "DENIED", domain.ErrPermissionDenied},
		"bad manifest":         {400, "MANIFEST_INVALID", domain.ErrInvalid},
		"a blob is gone again": {404, "MANIFEST_BLOB_UNKNOWN", domain.ErrUnavailable},
		"broken":               {500, "", domain.ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			client := images(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(`{"errors":[{"code":"` + c.code + `","message":"hunter2"}]}`))
			})
			err := client.PushManifest(t.Context(), pushes, domain.ImageRef{Repository: "repo_web", Digest: domain.DigestOf(nil)}, "x", []byte("{}"))
			if !errors.Is(err, c.want) || strings.Contains(err.Error(), "hunter") {
				t.Error(err)
			}
		})
	}
}
