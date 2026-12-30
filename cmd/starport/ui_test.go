// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"io/fs"
	"net/http/httptest"
	"os"
	"path"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/Work-Fort/Starport/internal/app"
	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/httpapi"
	webui "github.com/Work-Fort/Starport/web"
)

// TestEmbeddedUI looks at the UI that the binary is built with.
func TestEmbeddedUI(t *testing.T) {
	if webui.Files() == nil {
		t.Skip(`built without the UI: run "mise run web:build", and test with -tags ui`)
	}
	// Scope brings the theme: the bundle has no stylesheet of its own.
	must(t, fs.WalkDir(webui.Files(), ".", func(name string, _ fs.DirEntry, err error) error {
		if strings.EqualFold(path.Ext(name), ".css") {
			t.Errorf("a stylesheet is in the bundle: %s", name)
		}
		return err
	}))
	eachService(t, func(s *service) {
		handler := (&httpapi.API{Health: app.NewHealth(s.store), Version: "v1", UI: webui.Files()}).Server("").Handler
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "/ui/health", nil))
		var m obj
		must(s.T, json.Unmarshal(w.Body.Bytes(), &m))
		if hash, _ := m["ui_hash"].(string); w.Code != 200 || m["ui"] != true || len(hash) != 16 || m["name"] != "starport" ||
			m["label"] != "Starport" || m["route"] != "/starport" || m["display"] != "nav" || m["icon"] != "rocket" {
			s.Errorf("manifest: %d %v", w.Code, m)
		}
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "/ui/remoteEntry.js", nil))
		if kind := w.Header().Get("Content-Type"); w.Code != 200 || w.Body.Len() == 0 || !strings.Contains(kind, "javascript") {
			s.Errorf("remoteEntry.js: %d, %d bytes of %q", w.Code, w.Body.Len(), kind)
		}
	})
}

// TestVoidablePinning keeps the Voidable packages at one exact version: Scope
// shares its own @voidable/ui with the UI, and refuses one that has drifted.
func TestVoidablePinning(t *testing.T) {
	data, err := os.ReadFile("../../web/package.json")
	must(t, err)
	var manifest struct {
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	must(t, json.Unmarshal(data, &manifest))
	ui := manifest.Dependencies["@voidable/ui"]
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(ui) {
		t.Errorf("@voidable/ui is %q, not an exact X.Y.Z", ui)
	}
	for _, name := range []string{"@voidable/theme", "@voidable/cli"} {
		if got := manifest.DevDependencies[name]; got != ui {
			t.Errorf("%s is %q, but @voidable/ui is %q", name, got, ui)
		}
	}
}

// TestProjects asks for them as the UI does.
func TestProjects(t *testing.T) {
	eachService(t, func(s *service) {
		must(s.T, s.store.ApplyOperator(s.Context(), domain.Operator{Grants: []domain.Grant{
			{Principal: "user:ann", ProjectID: "prj_b", Permission: domain.PermissionRead},
			{Principal: "user:ann", ProjectID: "prj_a", Installation: "spi_1", Permission: domain.PermissionWrite},
			{Principal: "user:ann", ProjectID: "prj_c", Permission: domain.PermissionRunJob},
			{Principal: "mtls:builder", ProjectID: "prj_d", Permission: domain.PermissionAdmin},
		}}))
		ask := func(certificate bool, who string) (*httptest.ResponseRecorder, obj) {
			r, handler := httptest.NewRequest("GET", "/api/v1/projects", nil), s.handler
			if certificate {
				handler = s.nodeAPI
				r.Header.Set("Test-Caller", who)
			} else if who != "" {
				r.Header.Set("Authorization", "Bearer "+who)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			var out obj
			must(s.T, json.Unmarshal(w.Body.Bytes(), &out))
			return w, out
		}
		for _, c := range []struct {
			certificate bool
			who         string
			want        string
		}{
			{false, "ann", `{"principal":"user:ann","projects":[
				{"project_id":"prj_a","permissions":[],"installation_grants":{"spi_1":["starport:write"]}},
				{"project_id":"prj_b","permissions":["starport:read"],"installation_grants":{}}]}`},
			{true, "mtls:builder", `{"principal":"mtls:builder","projects":[{"project_id":"prj_d","permissions":["starport:admin"],"installation_grants":{}}]}`},
			{false, "nobody", `{"principal":"user:nobody","projects":[]}`},
		} {
			w, got := ask(c.certificate, c.who)
			var want obj
			must(s.T, json.Unmarshal([]byte(c.want), &want))
			if w.Code != 200 || !reflect.DeepEqual(got, want) || w.Header().Get("Cache-Control") != "private, no-store" {
				s.Errorf("%s: got %d %q %s", c.who, w.Code, w.Header().Get("Cache-Control"), w.Body)
			}
		}
		for _, who := range []string{"", "forged"} {
			if w, _ := ask(false, who); w.Code != 401 {
				s.Errorf("%q: got %d %s", who, w.Code, w.Body)
			}
		}
		if w, _ := ask(true, ""); w.Code != 401 {
			s.Errorf("nobody by certificate: got %d %s", w.Code, w.Body)
		}
		s.authority.down = true
		if w, _ := ask(false, "ann"); w.Code != 503 {
			s.Errorf("without the store: got %d %s", w.Code, w.Body)
		}
	})
}
