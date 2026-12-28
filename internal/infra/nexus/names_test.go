// SPDX-License-Identifier: Apache-2.0

package nexus

import (
	"regexp"
	"strings"
	"testing"
)

func TestNexusTakesTheNames(t *testing.T) {
	t.Parallel()
	nexusName := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,22}[a-z0-9])?$`)
	for _, kind := range []string{"sp-data", "sp-db", "sp-bak", "sp-job"} {
		for _, key := range []string{"", "a", "spd_ABC", strings.Repeat("x", 200)} {
			if got := name(kind, key); !nexusName.MatchString(got) {
				t.Errorf("Nexus doesn't take %q, of %d characters", got, len(got))
			}
		}
	}
}
