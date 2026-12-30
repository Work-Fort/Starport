// SPDX-License-Identifier: Apache-2.0

package apiclient

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func laidOut(t *testing.T, r Resource, answer string) (string, *Text) {
	t.Helper()
	text, err := (&Answer{JSON: []byte(answer), layOut: r.layOut}).Text()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := text.Write(&b); err != nil {
		t.Fatal(err)
	}
	return b.String(), text
}

// TestStatusShowsEveryPart has what the UI shows of an installation.
func TestStatusShowsEveryPart(t *testing.T) {
	got, _ := laidOut(t, Status(Ref{"prj_1", "spi_1"}), `{"installation_id":"spi_1","project_id":"prj_1","generation":"3","observed_generation":"2",
		"lifecycle_state":"INSTALLATION_LIFECYCLE_STATE_RUNNING","desired_state":"INSTALLATION_DESIRED_STATE_RUNNING","current_operation_id":"spo_1",
		"components":[{"name":"web","revision_id":"rev_1","health":"COMPONENT_HEALTH_HEALTHY","restarts":2,"secrets_missing":true}],
		"database":{"database_id":"spd_1","state":"DATABASE_STATE_RUNNING","engine_version":"17","storage_gib":20,"drive_ref":"d2","retained_drive_refs":["d0","d1"],"credential_version":"v2","last_backup_at":"2026-01-02T03:04:05.6Z"},
		"ingress":[{"ingress_slot":"main","host":"wiki.example","front_component":"web","front_port":"https","visibility":"EXPOSURE_VISIBILITY_INTERNAL_PRIVATE","state":"INGRESS_BINDING_STATE_BOUND","protected_hop_verified":true,"upstream_tls_server_name":"a.apps.example","upstream_tls_internal_ca_configured":true}],
		"pins":[{"subject":"IMAGE_PIN_SUBJECT_COMPONENT","name":"web","purpose":"IMAGE_PIN_PURPOSE_DEPLOYED","state":"IMAGE_PIN_STATE_PINNED","image":{"factory_repository_id":"repo","digest":"sha256:a"},"pin_name":"wiki.web"}]}`)
	want := `ID:                   spi_1
Project:              prj_1
State:                running
Desired state:        running
Generation:           3
Observed generation:  2
Current operation:    spo_1
Observed:             -

Components
NAME  HEALTH   REVISION  RESTARTS  SECRETS
web   healthy  rev_1     2         missing

Database
ID     STATE    VERSION  STORAGE  DRIVE  RETAINED DRIVES  CREDENTIAL VERSION  LAST BACKUP
spd_1  running  17       20 GiB   d2     d0,d1            v2                  2026-01-02T03:04:05Z

Ingress
SLOT  HOST          COMPONENT  VISIBILITY        STATE  UPSTREAM TLS                           CHECKED
main  wiki.example  web:https  internal private  bound  verified a.apps.example (internal CA)  -

Image pins
NAME  TYPE       PURPOSE   STATE   IMAGE          PIN       KEPT UNTIL
web   component  deployed  pinned  repo@sha256:a  wiki.web  -
`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestFailuresAreShown(t *testing.T) {
	r := Ref{"p", "i"}
	failed := `"error":{"code":"STARPORT_ERROR_CODE_UNAVAILABLE","message":"It broke."}`
	for name, c := range map[string]struct {
		r      Resource
		answer string
	}{
		"operation":  {Operation(r, "o"), `{` + failed + `}`},
		"operations": {Operations(r, Page{}), `{"operations":[{` + failed + `}]}`},
		"job":        {Job(r, "j"), `{` + failed + `}`},
		"jobs":       {Jobs(r, Page{}), `{"job_runs":[{` + failed + `}]}`},
	} {
		if got, _ := laidOut(t, c.r, c.answer); !strings.Contains(got, "It broke.") {
			t.Errorf("%s:\n%s", name, got)
		}
	}
}

// TestTheTerminalIsSafe: names come from other people, and values from newer services.
func TestTheTerminalIsSafe(t *testing.T) {
	got, text := laidOut(t, Installations("p", false, Page{}), `{"next_page_token":"t","installations":[
		{"installation_id":"i","slug":"s","display_name":"a\u001b[2J\tb\nc é","lifecycle_state":"INSTALLATION_LIFECYCLE_STATE_NEW","managed_database":{"state":99}}]}`)
	if strings.ContainsAny(got, "\x1b\t") || strings.Count(got, "\n") != 2 || !strings.Contains(got, "c é") || !strings.Contains(got, "unknown 99") {
		t.Errorf("got %q", got)
	}
	if len(text.Notes) != 1 || !strings.HasSuffix(text.Notes[0], "--page-token t") {
		t.Errorf("got %q", text.Notes)
	}
	if e := (&Error{Status: 400, Message: "\x1b]0;x\a"}).Error(); strings.ContainsAny(e, "\x1b\a") {
		t.Errorf("got %q", e)
	}
}

// TestExposedTokens: plain HTTP is allowed, and only said to be readable for others if it is.
func TestExposedTokens(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	for url, want := range map[string]bool{"http://starport.example": true, "http://10.0.0.1:17500": true, "https://starport.example": false,
		"http://127.0.0.1:17500": false, "http://[::1]:17500": false, "http://localhost:17500": false} {
		c, err := New(Config{URL: url, TokenFile: token})
		if err != nil {
			t.Fatal(err)
		}
		if c.Exposed() != want {
			t.Errorf("%s: got %t", url, c.Exposed())
		}
	}
}
