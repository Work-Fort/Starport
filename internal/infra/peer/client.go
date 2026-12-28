// SPDX-License-Identifier: Apache-2.0

// Package peer calls the services that Starport depends on for its ingress:
// Pylon, and Nexus on each node.
package peer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"time"

	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	callTimeout = 10 * time.Second
	maxAnswer   = 1 << 20
)

// Client calls one service.
type Client struct {
	base *url.URL
	http *http.Client
}

// NewClient returns a client of the service at base. The service knows Starport
// by the client certificate in client's transport. Only a service on this host
// may be called without TLS.
func NewClient(base string, client *http.Client) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("a service URL that isn't only an address is %w", domain.ErrInvalid) // the cause may quote a password
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	if u.Scheme != "https" && (u.Scheme != "http" || !ip.IsLoopback()) {
		return nil, fmt.Errorf("a service URL without https is %w", domain.ErrInvalid)
	}
	c := *client
	if c.Timeout == 0 || c.Timeout > callTimeout {
		c.Timeout = callTimeout
	}
	// Nobody else is told what was meant for this service.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{base: u, http: &c}, nil
}

// call sends in, unless it is nil, and reads the answer into out. If the status
// isn't 200 it returns that and the body. The error is ErrUnavailable if there is
// no whole answer.
func (c *Client) call(ctx context.Context, method string, in, out proto.Message, path ...string) (status int, refusal []byte, err error) {
	var body io.Reader
	if in != nil {
		b, err := wire.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	escaped := make([]string, len(path))
	for i, p := range path {
		escaped[i] = url.PathEscape(p)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.JoinPath(escaped...).String(), body)
	if err != nil {
		return 0, nil, fmt.Errorf("a path of the service is %w", domain.ErrInvalid)
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err // without the address
		}
		return 0, nil, fmt.Errorf("%w: %w", domain.ErrUnavailable, err)
	}
	defer res.Body.Close() //nolint:errcheck // only read
	answer, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil || len(answer) > maxAnswer {
		return 0, nil, fmt.Errorf("%w: the answer was cut off", domain.ErrUnavailable)
	}
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, answer, nil
	}
	if err := wire.Unmarshal(answer, out); err != nil {
		return 0, nil, fmt.Errorf("%w: the answer can't be read", domain.ErrUnavailable) // the cause may quote it
	}
	return http.StatusOK, nil, nil
}
