// SPDX-License-Identifier: Apache-2.0

package container

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

const (
	// patience is how long a call waits for something that goes on without it.
	patience    = 3 * time.Second
	pullTimeout = 30 * time.Minute
	// maxProbe is the longest wait for one readiness check, since others wait meanwhile.
	maxProbe = 5 * time.Second
)

// jobs are the slow requests under way. The engine drops some of them when the
// connection ends, so they outlive the call that made them.
type jobs struct {
	patience time.Duration
	mu       sync.Mutex
	running  map[string]*job
}

type job struct {
	done chan struct{}
	err  error
}

// do runs work, unless what is called key is under way, and returns its outcome. It fails
// with ErrNotReady if there is none soon; the next call with that key then tells.
func (j *jobs) do(ctx context.Context, key string, limit time.Duration, work func(context.Context) error) error {
	j.mu.Lock()
	this := j.running[key]
	if this == nil {
		this = &job{done: make(chan struct{})}
		if j.running == nil {
			j.running = map[string]*job{}
		}
		j.running[key] = this
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
			defer cancel()
			err := work(ctx)
			j.mu.Lock()
			defer j.mu.Unlock()
			if this.err = err; err == nil { // a failure waits for someone to tell
				delete(j.running, key)
			}
			close(this.done)
		}()
	}
	j.mu.Unlock()
	timer := time.NewTimer(j.patience)
	defer timer.Stop()
	select {
	case <-this.done:
		j.mu.Lock()
		defer j.mu.Unlock()
		if j.running[key] == this {
			delete(j.running, key)
		}
		return this.err
	case <-timer.C:
		return domain.ErrNotReady
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (j *jobs) underWay(key string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	this := j.running[key]
	if this == nil {
		return false
	}
	select {
	case <-this.done:
		return false
	default:
		return true
	}
}

// pull has the engine fetch image, unless it has it. It fails with ErrNotReady while that
// goes on.
func (c *Client) pull(ctx context.Context, image string) error {
	err := c.engine.call(ctx, http.MethodGet, "/images/"+image+"/json", nil, nil, nil)
	if !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	header := http.Header{}
	if c.registry != "" {
		secret, err := c.credentials.Credential(ctx, c.registry)
		if err != nil {
			return err
		}
		user, password, ok := strings.Cut(string(secret.Bytes()), ":")
		if !ok {
			return fmt.Errorf("credential %q isn't <user>:<password>: %w", c.registry, domain.ErrUnavailable)
		}
		host, _, _ := strings.Cut(image, "/")
		raw, err := json.Marshal(map[string]string{"username": user, "password": password, "serveraddress": host})
		if err != nil {
			return errors.New("the registry credential can't be written")
		}
		header.Set("X-Registry-Auth", base64.URLEncoding.EncodeToString(raw))
	}
	return c.jobs.do(ctx, "pull "+image, pullTimeout, func(ctx context.Context) error {
		body, err := c.engine.open(ctx, http.MethodPost, "/images/create", url.Values{"fromImage": {image}}, header, nil)
		if err == nil {
			defer body.Close() //nolint:errcheck // only read from
			err = pulled(body)
		}
		if err != nil { // whatever it is, the image may be there later
			return fmt.Errorf("pull the image: %w: %s", domain.ErrUnavailable, err)
		}
		return nil
	})
}

// pulled reads the progress of a pull to its end: only there an engine says that it failed.
func pulled(progress io.Reader) error {
	for d := json.NewDecoder(progress); ; {
		var p struct{ Error string }
		if err := d.Decode(&p); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if p.Error != "" {
			return errors.New(p.Error[:min(len(p.Error), maxMessage)])
		}
	}
}

// newProbes returns the client for readiness checks. It uses no proxy, and follows
// nothing that an app answers to elsewhere.
func newProbes() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func ready(ctx context.Context, client *http.Client, url string, timeout time.Duration) bool {
	if timeout <= 0 || timeout > maxProbe {
		timeout = maxProbe
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	res, err := client.Do(req)
	if err != nil {
		return false
	}
	return res.Body.Close() == nil && res.StatusCode/100 == 2
}
