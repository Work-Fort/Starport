// SPDX-License-Identifier: Apache-2.0

// Package httpapi serves Starport over HTTP.
package httpapi

import (
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/Work-Fort/Starport/internal/app"
	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	// statusHeadless tells Pylon that the service is up and ships no UI.
	statusHeadless = 267
	maxBody        = 1 << 20
)

// API is what the server needs.
type API struct {
	Health  *app.Health
	Version string
	// Service and Tokens serve the API for installations. Without Tokens nobody
	// can sign in, and it is unavailable.
	Service *app.Service
	Tokens  domain.TokenVerifier
	Tasks   *app.Tasks
	// Upstream signs for the nodes that Nodes names. Without Nodes it isn't served.
	Upstream *app.UpstreamTLS
	Nodes    map[domain.Principal]string
	// UI has the files of the web UI. It is nil if there is none.
	UI fs.FS
}

// Identify says who sent a request.
type Identify func(*http.Request) (domain.Principal, error)

// Server returns the server for callers with a token, to listen on addr.
func (a *API) Server(addr string) *http.Server {
	return a.server(addr, a.byToken, func(*http.ServeMux) {})
}

// CertificateServer returns a server that knows callers by identify alone, and
// takes no tokens. The caller sets its TLSConfig.
func (a *API) CertificateServer(addr string, identify Identify) *http.Server {
	return a.server(addr, identify, func(mux *http.ServeMux) {
		if len(a.Nodes) > 0 {
			a.upstreamTLS(mux, identify)
		}
	})
}

func (a *API) server(addr string, identify Identify, more func(*http.ServeMux)) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", a.health)
	a.uiRoutes(mux)
	a.projects(mux, identify)
	a.installations(mux, identify)
	more(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { writeError(w, http.StatusNotFound, "not found") })
	return &http.Server{
		Addr:              addr,
		Handler:           http.MaxBytesHandler(http.NewCrossOriginProtection().Handler(mux), maxBody),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
}

func (a *API) health(w http.ResponseWriter, r *http.Request) {
	if !a.Health.OK(r.Context()) {
		writeError(w, http.StatusServiceUnavailable, "the database does not answer")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// manifest tells Pylon about the service. hash is that of the web UI, "" without one.
func (a *API) manifest(w http.ResponseWriter, r *http.Request, hash string) {
	code, status := http.StatusOK, "ok"
	if hash == "" {
		code = statusHeadless
	}
	if !a.Health.OK(r.Context()) {
		code, status = http.StatusServiceUnavailable, "unhealthy"
	}
	m := &commonv1.ServiceManifest{
		Name: "starport", Label: "Starport", Route: "/starport", Display: "nav", Icon: "rocket",
		Version: &a.Version, Status: &status,
	}
	if hash != "" {
		m.UiHash = &hash
	}
	body, err := protojson.MarshalOptions{UseProtoNames: true, EmitDefaultValues: true}.Marshal(m)
	fields := map[string]json.RawMessage{}
	if err == nil {
		err = json.Unmarshal(body, &fields)
	}
	fields["ui"] = json.RawMessage(strconv.FormatBool(hash != "")) // not in the message
	if err != nil {
		slog.Error("encode the manifest", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, code, fields)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) { writeCached(w, code, "no-store", v) }

// writeCached also says how long the answer may be kept.
func writeCached(w http.ResponseWriter, code int, cache string, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		slog.Error("encode response", "err", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", cache)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_, _ = w.Write(body) // the caller may be gone
}
