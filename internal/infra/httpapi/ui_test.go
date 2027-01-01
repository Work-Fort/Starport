// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"errors"
	"io/fs"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Work-Fort/Starport/internal/app"
)

func serve(api *API, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	api.Server("").Handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

func TestUI(t *testing.T) {
	health := app.NewHealth(database{})
	files := fstest.MapFS{"remoteEntry.js": {Data: []byte("1")}, "assets/a.js": {Data: []byte("2")}}
	for _, c := range []struct {
		ui         fs.FS
		path       string
		code       int
		body, keep string
	}{
		{nil, "/ui/health", 267, `"route":"/starport"`, "no-store"},
		{fstest.MapFS{}, "/ui/health", 267, `"status":"ok"`, "no-store"},
		{nil, "/ui/remoteEntry.js", 404, "not found", "no-store"},
		{files, "/ui/health", 200, `"ui_hash":"` + uiHash(files) + `"`, "no-store"},
		{files, "/ui/health", 200, `"name":"starport"`, "no-store"},
		{files, "/ui/health", 200, `"label":"Apps"`, "no-store"},
		{files, "/ui/health", 200, `"display":"nav"`, "no-store"},
		{files, "/ui/health", 200, `"icon":"rocket"`, "no-store"},
		{files, "/ui/health", 200, `"ui":true`, "no-store"},
		{nil, "/ui/health", 267, `"ui":false`, "no-store"},
		{files, "/ui/remoteEntry.js", 200, "1", "no-cache"},
		{files, "/ui/assets/a.js", 200, "2", "public, max-age=31536000, immutable"},
		{files, "/ui/assets/b.js", 404, "not found", "no-store"},
		{files, "/ui/assets/", 404, "not found", "no-store"},
	} {
		api := &API{Health: health, Version: "v1", UI: c.ui}
		w := serve(api, c.path)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.body) || w.Header().Get("Cache-Control") != c.keep {
			t.Errorf("%s: %d %q %s", c.path, w.Code, w.Header().Get("Cache-Control"), w.Body)
		}
	}
	if w := serve(&API{Health: health, UI: files}, "/ui/assets/a.js"); w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers %v", w.Header())
	}
	if w := serve(&API{Health: health}, "/ui/health"); strings.Contains(w.Body.String(), "ui_hash") {
		t.Errorf("a hash without a UI: %s", w.Body)
	}
	down := app.NewHealth(database{errors.New("down")})
	if w := serve(&API{Health: down, UI: files}, "/ui/health"); w.Code != 503 || !strings.Contains(w.Body.String(), `"status":"unhealthy"`) {
		t.Errorf("unhealthy: %d %s", w.Code, w.Body)
	}
	if other := uiHash(fstest.MapFS{"remoteEntry.js": {Data: []byte("1")}}); len(other) != 16 || other == uiHash(files) {
		t.Errorf("hash %q", other)
	}
}
