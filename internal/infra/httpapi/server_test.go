// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/Work-Fort/Starport/internal/app"
)

type database struct{ err error }

func (d database) Ping(context.Context) error { return d.err }

func get(err error, method, path string) *httptest.ResponseRecorder {
	api := &API{Health: app.NewHealth(database{err}), Version: "v1.2.3"}
	w := httptest.NewRecorder()
	api.Server("").Handler.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

func TestHealth(t *testing.T) {
	down := errors.New("dial db.example: password=hunter2")
	for _, c := range []struct {
		err          error
		method, path string
		code         int
		body         string
	}{
		{nil, "GET", "/v1/health", 200, `{"ok":true}`},
		{down, "GET", "/v1/health", 503, `{"error":"the database does not answer"}`},
		{nil, "GET", "/ui/health", 267, `"status":"ok"`},
		{down, "GET", "/ui/health", 503, `"status":"unhealthy"`},
		{nil, "GET", "/nothing", 404, `{"error":"not found"}`},
	} {
		w := get(c.err, c.method, c.path)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.body) || w.Header().Get("Content-Type") != "application/json" {
			t.Errorf("%s %s: got %d %s", c.method, c.path, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "hunter2") {
			t.Errorf("%s tells the cause", c.path)
		}
	}
}

func TestManifestKeepsTheContract(t *testing.T) {
	body := get(nil, "GET", "/ui/health").Body
	for _, want := range []string{`"label":"Starport"`, `"icon":"rocket"`} {
		if !strings.Contains(body.String(), want) {
			t.Errorf("no %s in %s", want, body)
		}
	}
	var m commonv1.ServiceManifest
	// "ui" isn't in the message; those who read it skip what they don't know.
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`).MatchString(m.GetIcon()) {
		t.Errorf("icon %q is not a valid icon name", m.GetIcon())
	}
	if m.GetName() != "starport" || m.GetRoute() != "/starport" || m.GetVersion() != "v1.2.3" {
		t.Errorf("%v", &m)
	}
}
