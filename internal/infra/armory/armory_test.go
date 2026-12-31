// SPDX-License-Identifier: Apache-2.0

package armory

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
)

func TestFetch(t *testing.T) {
	const content = "a layer"
	d := domain.Descriptor{Digest: domain.DigestOf([]byte(content)), Size: int64(len(content))}
	for name, c := range map[string]struct {
		answer http.HandlerFunc
		want   error
	}{
		"whole":     {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(content)) }, nil},
		"too long":  {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(content + "s")) }, domain.ErrInvalid},
		"too short": {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("a")) }, domain.ErrInvalid},
		"other":     {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("b layer")) }, domain.ErrInvalid},
		"cut off": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "7")
			_, _ = w.Write([]byte("a l"))
		}, domain.ErrUnavailable},
		"gone":      {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) }, domain.ErrNotFound},
		"broken":    {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }, domain.ErrUnavailable},
		"elsewhere": {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) }, domain.ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/public/blobs/sha256/"+d.Hex() || r.Header.Get("Authorization") != "" {
					t.Errorf("got %s, %v", r.URL, r.Header)
				}
				c.answer(w, r)
			}))
			defer server.Close()
			got, err := New(nil, dir).Fetch(t.Context(), server.URL+"/public", d, true)
			if !errors.Is(err, c.want) {
				t.Fatal(err)
			}
			if err == nil {
				in, err := got.Open()
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := io.ReadAll(in)
				_ = in.Close()
				if string(raw) != content {
					t.Errorf("got %q", raw)
				}
				if err := got.Remove(); err != nil {
					t.Error(err)
				}
			}
			if left, _ := os.ReadDir(dir); len(left) != 0 {
				t.Errorf("%v stays", left)
			}
		})
	}
}
