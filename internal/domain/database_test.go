// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestEngineVersions(t *testing.T) {
	spec := func(version string) DatabaseSpec {
		return DatabaseSpec{EngineVersion: version, Image: ImageRef{Repository: "repo_postgres", Digest: "sha256:" + strings.Repeat("c", 64)},
			StorageGiB: 20, Resources: Resources{Cores: 2, MemoryMiB: 2048}, Role: "app", Credential: SecretVersion{Ref: "sec_db", Version: "ver_1"}}
	}
	for _, version := range []string{"17", "18", "19"} {
		if d, err := spec(version).Normalize(); err != nil || d.EngineVersion != version {
			t.Errorf("%s: %q, %v", version, d.EngineVersion, err)
		}
	}
	for _, version := range []string{"", "16", "20", "19.0", "latest"} {
		var field *FieldError
		if _, err := spec(version).Normalize(); !errors.As(err, &field) || field.Field != "release.database.engine_version" {
			t.Errorf("%q: %v", version, err)
		}
	}
}
