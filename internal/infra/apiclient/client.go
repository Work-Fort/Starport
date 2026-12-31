// SPDX-License-Identifier: Apache-2.0

// Package apiclient calls the API of a Starport for the command line, and lays out
// its answers as text.
package apiclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	starportv1 "github.com/Work-Fort/Proto/gen/go/workfort/starport/v1"
	"github.com/Work-Fort/Proto/wire"
)

const (
	callTimeout = 30 * time.Second
	maxAnswer   = 64 << 20 // a page can have 200 revisions
)

// Config says where Starport is, and who calls. All but URL may be empty.
type Config struct {
	URL string
	// Flag is the one that URL is from, for errors. Empty means --url.
	Flag string
	// CACert is a PEM file with the authorities to trust instead of the system's.
	CACert string
	// ClientCert and ClientKey are PEM files, and only valid together.
	ClientCert, ClientKey string
	// TokenFile has the bearer token.
	TokenFile string
}

// Client calls one Starport.
type Client struct {
	base  *url.URL
	flag  string
	token string
	http  *http.Client
}

// New reads the files of the configuration. Nothing is sent yet.
func New(c Config) (*Client, error) {
	if c.Flag == "" {
		c.Flag = "--url"
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New(c.Flag + ": want http:// or https:// with a host, and no user or query") // the cause may quote a password
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.CACert != "" {
		pem, err := os.ReadFile(c.CACert)
		if err != nil {
			return nil, fmt.Errorf("--ca-cert: %w", err)
		}
		config.RootCAs = x509.NewCertPool()
		if !config.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("--ca-cert: %s has no PEM certificate", c.CACert)
		}
	}
	if (c.ClientCert == "") != (c.ClientKey == "") {
		return nil, errors.New("--client-cert and --client-key are needed together")
	}
	if c.ClientCert != "" {
		if u.Scheme != "https" {
			return nil, errors.New("--client-cert needs an https:// " + c.Flag)
		}
		cert, err := tls.LoadX509KeyPair(c.ClientCert, c.ClientKey)
		if err != nil {
			return nil, fmt.Errorf("--client-cert and --client-key: %w", err)
		}
		// Sent whatever authorities the server names, so that it can say what is wrong.
		config.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &cert, nil }
	}
	out := &Client{base: u, flag: c.Flag}
	if c.TokenFile != "" {
		raw, err := os.ReadFile(c.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("--token-file: %w", err)
		}
		out.token = strings.TrimSpace(string(raw))
		if out.token == "" || strings.ContainsFunc(out.token, func(r rune) bool { return r <= ' ' || r > '~' }) {
			return nil, fmt.Errorf("--token-file: %s doesn't have one token and nothing else", c.TokenFile)
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = config
	out.http = &http.Client{Timeout: callTimeout, Transport: transport,
		// Nobody else is told what was meant for this service.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return out, nil
}

// Exposed is whether a token goes over the network unencrypted.
func (c *Client) Exposed() bool {
	ip, _ := netip.ParseAddr(c.base.Hostname())
	return c.token != "" && c.base.Scheme == "http" && !ip.IsLoopback() && c.base.Hostname() != "localhost"
}

// Error is an answer that isn't the one asked for.
type Error struct {
	Status int
	// Code is that of the API without its prefix, such as NOT_FOUND. It is empty if
	// the answer isn't from Starport's API.
	Code, Message, Field string
	// Generation is the present one, if the request was based on another.
	Generation int64
	// Operation is the one that is in the way, if there is one.
	Operation string
	// advice replaces what is said by default to do about it.
	advice string
}

// idError is about an ID that can't be part of a path.
type idError struct{ id string }

func (e *idError) Error() string { return fmt.Sprintf("%q is not an ID", e.id) }

func (e *Error) Error() string {
	var b strings.Builder
	if e.Code != "" {
		b.WriteString(e.Code + " ")
	}
	fmt.Fprintf(&b, "(HTTP %d): ", e.Status)
	if e.Field != "" {
		b.WriteString(clean(e.Field) + ": ")
	}
	b.WriteString(clean(e.Message))
	if hint := e.hint(); hint != "" {
		b.WriteString("\n" + hint)
	}
	return b.String()
}

// hint says what to do about it.
func (e *Error) hint() string {
	if e.advice != "" {
		return e.advice
	}
	switch e.Code {
	case "STALE_GENERATION":
		return fmt.Sprintf("It is at generation %d now. If the change is still right, send it with --expected-generation %[1]d, or without the flag.", e.Generation)
	case "OPERATION_IN_PROGRESS":
		if e.Operation != "" {
			return "Wait for operation " + clean(e.Operation) + "."
		}
	case "IDEMPOTENCY_CONFLICT":
		return "To repeat a change, give the same flags and files, and the same --expected-generation if it has one. For another change, leave --idempotency-key out."
	}
	switch e.Status {
	case http.StatusUnauthorized:
		return "Check --token-file, or --client-cert and --client-key."
	case http.StatusForbidden:
		if e.Field != "" {
			return "Ask an operator to allow it."
		}
		return "Ask an operator for a grant on the project."
	case http.StatusNotFound:
		if e.Code == "" {
			return "Check that --url is the address of a Starport."
		}
		return `Check --project and the IDs. "starport projects list" shows what you may read.`
	}
	return ""
}

// Read asks for a resource.
func (c *Client) Read(ctx context.Context, r Resource) (*Answer, error) {
	body, err := c.call(ctx, http.MethodGet, inProjects(r.path), r.query, nil, http.StatusOK)
	if err != nil {
		return nil, err
	}
	return &Answer{JSON: body, layOut: r.layOut}, nil
}

// inProjects is a path below that of all projects.
func inProjects(path []string) []string { return append([]string{"api", "v1", "projects"}, path...) }

// call returns the JSON of an answer with the status want. A body is JSON too.
func (c *Client) call(ctx context.Context, method string, path []string, query url.Values, send []byte, want int) ([]byte, error) {
	var escaped []string
	for _, p := range path {
		if p == "" || p == "." || p == ".." { // these would name something else
			return nil, &idError{p}
		}
		escaped = append(escaped, url.PathEscape(p))
	}
	u := c.base.JoinPath(escaped...)
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(send))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if send != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err // without the query
		}
		return nil, fmt.Errorf("no answer from %s: %w\nCheck %s, --ca-cert, and whether the address needs --client-cert", c.base.Redacted(), err, c.flag)
	}
	defer res.Body.Close() //nolint:errcheck // only read
	body, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil {
		return nil, fmt.Errorf("the answer was cut off: %w", err)
	}
	if len(body) > maxAnswer {
		return nil, errors.New("the answer is too large; ask for fewer with --page-size")
	}
	if res.StatusCode != want {
		return nil, refusal(res.StatusCode, body)
	}
	body = bytes.TrimSpace(body)
	if !json.Valid(body) {
		return nil, fmt.Errorf("the answer isn't JSON; check that %s is right", c.flag)
	}
	return body, nil
}

func refusal(status int, body []byte) error {
	out := &Error{Status: status, Message: http.StatusText(status)}
	var e starportv1.StarportError
	// Anything else comes from a proxy before Starport, or isn't one.
	if wire.Unmarshal(body, &e) == nil && e.GetCode() != starportv1.StarportErrorCode_STARPORT_ERROR_CODE_UNSPECIFIED {
		out.Code, out.Field = suffix(e.GetCode()), e.GetField()
		out.Generation, out.Operation = e.GetCurrentGeneration(), e.GetOperationId()
		if e.GetMessage() != "" {
			out.Message = e.GetMessage()
		}
	}
	if out.Message == "" {
		out.Message = "unexpected answer"
	}
	return out
}
