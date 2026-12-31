// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Work-Fort/Starport/internal/domain"
)

func serve(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewTLSServer(h)
	t.Cleanup(server.Close)
	c, err := NewClient(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestServiceURL(t *testing.T) {
	for url, ok := range map[string]bool{
		"https://pylon.example.com": true, "https://pylon.example.com:8443/base": true, "http://127.0.0.1:80": true, "http://[::1]:80": true,
		"http://pylon.example.com": false, "http://10.0.0.5": false, "http://localhost": false, "pylon.example.com": false, "": false,
		"https://user:hunter2@pylon.example.com": false, "https://pylon.example.com/?token=hunter2": false, "https://hunter2:x:y": false,
	} {
		_, err := NewClient(url, http.DefaultClient)
		if (err == nil) != ok || err != nil && (!errors.Is(err, domain.ErrInvalid) || strings.Contains(err.Error(), "hunter2")) {
			t.Errorf("%s: got %v", url, err)
		}
	}
}

// TestAnswers: only what Pylon says itself is final. After anything else a
// change may have been made.
func TestAnswers(t *testing.T) {
	const code = `{"code":"%s","message":"hunter2"}`
	for name, c := range map[string]struct {
		status      int
		body        string
		read, write error
	}{
		"stale":              {409, strings.ReplaceAll(code, "%s", "stale_revision"), domain.ErrUnavailable, domain.ErrStaleRevision},
		"not the source":     {403, strings.ReplaceAll(code, "%s", "forbidden"), domain.ErrUnavailable, domain.ErrRefused},
		"unprotected hop":    {403, strings.ReplaceAll(code, "%s", "upstream_not_allowed"), domain.ErrUnavailable, domain.ErrRefused},
		"none":               {404, strings.ReplaceAll(code, "%s", "not_found"), domain.ErrNotFound, domain.ErrRefused},
		"someone else's 404": {404, `hunter2`, domain.ErrUnavailable, domain.ErrUnavailable},
		"someone else's 409": {409, `{"error":"hunter2"}`, domain.ErrUnavailable, domain.ErrUnavailable},
		"no sign-in":         {401, `{"error":"hunter2"}`, domain.ErrUnavailable, domain.ErrUnavailable},
		"broken":             {500, strings.ReplaceAll(code, "%s", "stale_revision"), domain.ErrUnavailable, domain.ErrUnavailable},
		"garbage":            {200, `<hunter2>`, domain.ErrUnavailable, domain.ErrUnavailable},
		"too long":           {200, `{"x":"` + strings.Repeat("hunter2", maxAnswer/7) + `"}`, domain.ErrUnavailable, domain.ErrUnavailable},
		"redirect":           {307, ``, domain.ErrUnavailable, domain.ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			p := NewPylon(serve(t, func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			}))
			_, route := p.Routes(t.Context(), "rt_1")
			_, endpoint := p.Endpoint(t.Context(), "ep_1")
			_, write := p.PointEndpoint(t.Context(), domain.Endpoint{ID: "ep_1", Address: domain.Address{Protocol: domain.ProtocolHTTP}}, nil)
			for _, got := range []struct{ err, want error }{{route, c.read}, {endpoint, c.read}, {write, c.write}} {
				if !errors.Is(got.err, got.want) || strings.Contains(got.err.Error(), "hunter2") {
					t.Errorf("got %v, want %v", got.err, got.want)
				}
			}
			if calls != 3 {
				t.Errorf("%d calls, want 3", calls)
			}
		})
	}
	t.Run("an empty answer", func(t *testing.T) {
		p := NewPylon(serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) }))
		_, route := p.Routes(t.Context(), "rt_1")
		_, endpoint := p.Endpoint(t.Context(), "ep_1")
		if !errors.Is(route, domain.ErrUnavailable) || !errors.Is(endpoint, domain.ErrUnavailable) {
			t.Errorf("got %v and %v", route, endpoint)
		}
	})
	t.Run("a lost connection", func(t *testing.T) {
		c := serve(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
		_, err := NewPylon(c).PointEndpoint(t.Context(), domain.Endpoint{ID: "ep_1"}, nil)
		if !errors.Is(err, domain.ErrUnavailable) || strings.Contains(err.Error(), c.base.Host) {
			t.Errorf("got %v", err)
		}
	})
}

// TestNewerPylon: what this program can't read is never taken for private,
// approved or withdrawn.
func TestNewerPylon(t *testing.T) {
	p := NewPylon(serve(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/routes/") {
			if r.URL.EscapedPath() != "/v1/routes/..%2Fendpoints" {
				t.Errorf("path %s", r.URL.EscapedPath())
			}
			_, _ = io.WriteString(w, `{"route":{"id":"rt_1","listener":{"bind":{"scope":"BIND_SCOPE_PUBLIC"},"protocol":"ROUTE_PROTOCOL_HTTPS","tls_mode":1},
				"access":{"mode":"ROUTE_ACCESS_MODE_ANYONE"},"status":{"state":"ROUTE_STATE_ODD"}}}`)
			return
		}
		_, _ = io.WriteString(w, `{"endpoint":{"endpoint_id":"ep_1","state":"ENDPOINT_STATE_DRAINING"}}`)
	}))
	routes, err := p.Routes(t.Context(), "../endpoints")
	if err != nil || len(routes) != 1 {
		t.Fatalf("%v, %v", routes, err)
	}
	r := routes[0]
	if r.Listener.Scope == domain.ScopeLoopback || r.Listener.Scope == domain.ScopePrivate || r.Listener.Protocol == domain.ProtocolHTTPS ||
		r.Access.Mode == domain.AccessOpen || r.Access.Mode == domain.AccessAuthenticated || r.State == domain.RouteActive || r.State == domain.RoutePending {
		t.Errorf("%+v", r)
	}
	if e, err := p.Endpoint(t.Context(), "ep_1"); err != nil || !e.Available {
		t.Errorf("%+v, %v", e, err)
	}
}

func TestCatalogSources(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
		want   error
	}{
		"approved":  {200, `{"catalog_sources":[{"id":"official","url":"https://armory.example/catalog.json"}]}`, nil},
		"forbidden": {403, `{"code":"forbidden"}`, domain.ErrUnavailable},
		"none":      {404, `{"code":"not_found"}`, domain.ErrUnavailable},
		"broken":    {500, ``, domain.ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/catalog-sources" {
					t.Errorf("got %s %s", r.Method, r.URL)
				}
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer server.Close()
			client, err := NewClient(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			got, err := NewPylon(client).CatalogSources(t.Context())
			if !errors.Is(err, c.want) {
				t.Fatal(err)
			}
			if c.want == nil && (len(got) != 1 || got[0].ID != "official" || got[0].URL != "https://armory.example/catalog.json") {
				t.Errorf("got %v", got)
			}
		})
	}
}
