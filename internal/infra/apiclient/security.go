// SPDX-License-Identifier: Apache-2.0

package apiclient

import (
	"slices"
	"strings"

	armoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/armory/v1"
)

// The results of a security check, in the words of the web UI (web/src/security.ts).
const (
	checkPassed   = "Passed"
	checkNotes    = "Passed with notes"
	checkProblem  = "Problem found"
	checkWaived   = "Allowed with a known problem"
	checkOutdated = "Check is out of date"
	checkBroken   = "Check did not finish"
	checkNone     = "Not checked yet"

	serious = "Serious"
)

// securityCheck is the result of a check. Only what is known to have passed did.
func securityCheck(s *armoryv1.CatalogSecurityScan) string {
	switch {
	case s == nil:
		return checkNone
	case s.GetInstallsPaused():
		return checkProblem
	case s.GetWaived():
		return checkWaived
	}
	switch s.GetStatus() {
	case "passed":
		return checkPassed
	case "advisories":
		return checkNotes
	case "failed":
		return checkProblem
	case "inconclusive":
		return checkBroken
	case "stale", "outdated":
		return checkOutdated
	}
	return checkNone
}

// severity is how bad a problem is. One that isn't known is never small.
func severity(s armoryv1.SecurityScanSeverity) string {
	switch s {
	case armoryv1.SecurityScanSeverity_SECURITY_SCAN_SEVERITY_MEDIUM, armoryv1.SecurityScanSeverity_SECURITY_SCAN_SEVERITY_LOW,
		armoryv1.SecurityScanSeverity_SECURITY_SCAN_SEVERITY_INFO:
		return "Small"
	}
	return serious
}

func (t *Text) findings(s *armoryv1.CatalogSecurityScan) {
	t.section("What the security check found", []string{"SEVERITY", "FOUND", "WHERE", "WHAT TO DO"}, rows(s.GetFindings(), func(f *armoryv1.SecurityScanFinding) []string {
		return []string{severity(f.GetSeverity()), f.GetSummary(), strings.TrimSpace(f.GetComponent() + " " + f.GetLocation()), f.GetRemediation()}
	}))
	if why := s.GetWaiverDisclosure(); why != "" {
		t.Notes = append(t.Notes, checkWaived+": "+clean(why))
	}
}

// Advisories are the known security problems of an installation.
func Advisories(r Ref) Resource {
	return Resource{path: r.path("advisories"), layOut: as(func(t *Text, m *armoryv1.AdvisoryFeed) {
		found := m.GetAdvisories()
		switch {
		case slices.ContainsFunc(found, func(a *armoryv1.SecurityAdvisory) bool { return severity(a.GetSeverity()) == serious }):
			t.details("Security check", checkProblem, "Checked", m.GetGeneratedAt())
		case len(found) > 0:
			t.details("Security check", checkNotes, "Checked", m.GetGeneratedAt())
		case m.GetGeneratedAt() == "":
			t.details("Security check", checkNone)
		default: // no promise that it is safe
			t.details("Checked", m.GetGeneratedAt())
			t.Notes = append(t.Notes, "No advisories.")
		}
		t.section("What the security check found", []string{"SEVERITY", "ADVISORY", "ABOUT", "FIXED IN"}, rows(found, func(a *armoryv1.SecurityAdvisory) []string {
			return []string{severity(a.GetSeverity()), a.GetAdvisoryId(), a.GetSummary(), a.GetFixedVersion()}
		}))
	})}
}
