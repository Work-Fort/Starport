// SPDX-License-Identifier: Apache-2.0

package secretfiles

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
)

func TestResolve(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{"d/secrets/a/v1": "hunter2\n", "d/credentials/c": " key\n", "d/credentials/empty": "\n",
		"d/secrets/a/big": strings.Repeat("x", maxSize+1), "outside": "outside"} {
		file := filepath.Join(dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, []byte(content), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../../../outside", filepath.Join(dir, "d/secrets/a/link")); err != nil {
		t.Fatal(err)
	}
	d := New(filepath.Join(dir, "d"))
	s, err := d.ResolveSecret(t.Context(), "a", "v1")
	if err != nil || string(s.Bytes()) != "hunter2\n" {
		t.Errorf("got %q, %v", s.Bytes(), err)
	}
	if c, err := d.Credential(t.Context(), "c"); err != nil || string(c.Bytes()) != "key" {
		t.Errorf("got %q, %v", c.Bytes(), err)
	}
	for _, c := range []struct {
		dir          Dir
		ref, version string
		want         error
	}{
		{d, "a", "v2", domain.ErrSecretsMissing}, {d, "b", "v1", domain.ErrSecretsMissing}, {New(""), "a", "v1", domain.ErrSecretsMissing},
		{d, "..", "v1", domain.ErrInvalid}, {d, "a", "../a/v1", domain.ErrInvalid}, {d, "a", "", domain.ErrInvalid}, {d, "a", "big", domain.ErrInvalid},
		{d, "a", "link", domain.ErrUnavailable}, {New(filepath.Join(dir, "none")), "a", "v1", domain.ErrUnavailable},
	} {
		if s, err := c.dir.ResolveSecret(t.Context(), c.ref, c.version); !errors.Is(err, c.want) || len(s.Bytes()) > 0 {
			t.Errorf("%s/%s: got %q, %v, want %v", c.ref, c.version, s.Bytes(), err, c.want)
		}
	}
	for _, name := range []string{"none", "empty"} {
		if _, err := d.Credential(t.Context(), name); !errors.Is(err, domain.ErrUnavailable) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	file := domain.ResolvedFile{Content: s}
	shown, err := json.Marshal(file)
	if text := fmt.Sprintf("%v %+v %#v %s %x %q", file, file, file, s, s, &s) + string(shown); err != nil || strings.Contains(text, "hunter") || strings.Contains(text, "68756e") || strings.Contains(text, "104 117") {
		t.Errorf("it shows %s, %v", text, err)
	}
}
