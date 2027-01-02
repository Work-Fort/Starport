// SPDX-License-Identifier: Apache-2.0

package apiclient

import (
	"testing"

	armoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/armory/v1"
)

func TestSecurityCheck(t *testing.T) {
	t.Parallel()
	if got := securityCheck(nil); got != "Not checked yet" {
		t.Errorf("without a check it is %q", got)
	}
	for status, want := range map[string]string{
		"passed":          "Passed",
		"advisories":      "Passed with notes",
		"failed":          "Problem found",
		"stale":           "Check is out of date",
		"outdated":        "Check is out of date",
		"inconclusive":    "Check did not finish",
		"from_the_future": "Not checked yet",
	} {
		if got := securityCheck(&armoryv1.CatalogSecurityScan{Status: status}); got != want {
			t.Errorf("%s is %q, want %q", status, got, want)
		}
		if got := securityCheck(&armoryv1.CatalogSecurityScan{Status: status, InstallsPaused: true}); got != "Problem found" {
			t.Errorf("%s, paused, is %q", status, got)
		}
	}
}
