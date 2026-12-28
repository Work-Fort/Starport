// SPDX-License-Identifier: Apache-2.0

package app

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
)

func TestNexusTakesTheNames(t *testing.T) {
	t.Parallel()
	nexusName := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,22}[a-z0-9])?$`)
	seen := map[string]bool{}
	check := func(name string) {
		t.Helper()
		if !nexusName.MatchString(name) {
			t.Errorf("Nexus doesn't take %q, of %d characters", name, len(name))
		}
		if seen[name] {
			t.Errorf("%q is used twice", name)
		}
		seen[name] = true
	}
	for n := range 100 {
		id := domain.InstallationID(fmt.Sprintf("ins_%d", n))
		check(networkName(id))
		check(restoreNetworkName(id))
		for _, component := range []string{"a", "0", "db", "web", "console", "gateways", "gateways-a", "gateways-b", "gateway-api", "a------b",
			"a-------b", strings.Repeat("a", 63), "a" + strings.Repeat("-", 61) + "b"} {
			check(unitName(id, 1, component))
			check(unitName(id, 1<<62, component))
		}
	}
	if name := unitName("ins_1", 1, "console"); !strings.HasSuffix(name, "-console") {
		t.Errorf("%q doesn't tell the component", name)
	}
	if name := unitName("ins_1", 1, "gateway-api"); !strings.HasSuffix(name, "-gateway") {
		t.Errorf("%q doesn't end with the start of the component", name)
	}
}
