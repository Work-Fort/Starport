// SPDX-License-Identifier: Apache-2.0

package armory

import (
	"errors"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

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
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/public/blobs/sha256/"+d.Hex() || r.Header.Get("Authorization") != "" {
					t.Errorf("got %s, %v", r.URL, r.Header)
				}
				c.answer(w, r)
			}))
			defer server.Close()
			var got []byte
			in, err := New(nil).Fetch(t.Context(), server.URL+"/public", d, true)
			if err == nil {
				got, err = io.ReadAll(iotest.OneByteReader(in))
				if _, again := in.Read(make([]byte, 1)); again == nil {
					t.Error("it goes on after its end")
				}
				if err := in.Close(); err != nil {
					t.Error(err)
				}
			}
			if !errors.Is(err, c.want) {
				t.Fatal(err)
			}
			if c.want == nil && string(got) != content {
				t.Errorf("got %q", got)
			}
			if c.want != nil && len(got) >= len(content) {
				t.Errorf("all of a wrong object was handed out: %q", got)
			}
		})
	}
}

// TestNoFiles keeps downloads off the disk of the host.
func TestNoFiles(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 2 {
		t.Fatalf("found %v, %v", files, err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		// Without these there is no os.CreateTemp, os.Create, os.WriteFile or any other way.
		for _, i := range f.Imports {
			if slices.Contains([]string{`"os"`, `"io/ioutil"`, `"syscall"`, `"os/exec"`}, i.Path.Value) {
				t.Errorf("%s imports %s", name, i.Path.Value)
			}
		}
	}
}
