// SPDX-License-Identifier: Apache-2.0

package container

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/Work-Fort/Starport/internal/domain"
)

// secretsPath is where components find their secret files, the same as on Nexus.
const secretsPath = "/run/nexus/secrets"

func volumeName(unit string) string { return unit + "-secrets" }

// secretMount is the volume with the secret files of a unit. The unit itself only gets it
// read-only.
func secretMount(unit string, readOnly bool) mount {
	m := mount{Type: "volume", Source: volumeName(unit), Target: secretsPath, ReadOnly: readOnly}
	m.VolumeOptions.NoCopy = true // nothing of the image
	return m
}

type volume struct {
	Name   string
	Labels map[string]string
}

// volume returns that of a unit. Engines may answer for one whose name only begins so.
func (c *Client) volume(ctx context.Context, unit string) error {
	var found volume
	name := volumeName(unit)
	if err := c.engine.call(ctx, http.MethodGet, "/volumes/"+name, nil, nil, &found); err != nil {
		return err
	}
	if found.Name != name {
		return fmt.Errorf("volume %s: %w", name, domain.ErrNotFound)
	}
	if found.Labels[labelManaged] == "" {
		return fmt.Errorf("volume %s: %w", name, errForeign)
	}
	return nil
}

func (c *Client) makeVolume(ctx context.Context, s spec) error {
	err := c.engine.call(ctx, http.MethodPost, "/volumes/create", nil, map[string]any{"Name": volumeName(s.Name),
		"Labels": map[string]string{labelManaged: "true", labelInstallation: string(s.Installation), labelNetwork: s.Network}}, nil)
	if err != nil && !errors.Is(err, domain.ErrConflict) {
		return err
	}
	return c.volume(ctx, s.Name) // an engine may have given one that was there
}

func (c *Client) removeVolume(ctx context.Context, unit string) error {
	if err := c.volume(ctx, unit); err != nil {
		return gone(err)
	}
	return gone(c.engine.call(ctx, http.MethodDelete, "/volumes/"+volumeName(unit), nil, nil, nil))
}

// deliver writes files to the volume of a unit that doesn't run. That goes by a second
// container, which can write there, has no network and is never started: so the content
// is in no variable, label, command line or layer of an image, and on no path of the host
// that Starport would have to share.
func (c *Client) deliver(ctx context.Context, s spec, files []domain.ResolvedFile) (err error) {
	archive, err := archiveOf(files)
	defer func() { clear(archive) }()
	if err != nil {
		return err
	}
	name := s.Name + filesSuffix
	if err := c.discard(ctx, name); err != nil {
		return err
	}
	if err := c.volume(ctx, s.Name); err != nil {
		return err
	}
	labels, err := s.labels()
	if err != nil {
		return err
	}
	helper := createContainer{Image: s.Image, Labels: labels, HostConfig: hostConfig{NetworkMode: "none", Mounts: []mount{secretMount(s.Name, false)}}}
	helper.HostConfig.RestartPolicy.Name = "no"
	id, err := c.engine.create(ctx, name, helper)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, c.engine.remove(context.WithoutCancel(ctx), id)) }()
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	body, err := c.engine.open(ctx, http.MethodPut, "/containers/"+id+"/archive", url.Values{"path": {secretsPath}},
		http.Header{"Content-Type": {"application/x-tar"}}, archive)
	if err != nil {
		var r *refusal
		if errors.As(err, &r) {
			r.message = "" // it may quote the archive
		}
		return err
	}
	return body.Close()
}

func archiveOf(files []domain.ResolvedFile) ([]byte, error) {
	size := 4 << 10
	for _, f := range files {
		size += len(f.Content.Bytes()) + 2<<10
	}
	b := bytes.NewBuffer(make([]byte, 0, size)) // it never grows, which would leave copies
	w := tar.NewWriter(b)
	for _, f := range files {
		mode := int64(f.Mode)
		if mode == 0 {
			mode = 0o400
		}
		if err := w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: f.Filename, Size: int64(len(f.Content.Bytes())), Mode: mode,
			Uid: int(f.UID), Gid: int(f.GID), ModTime: time.Unix(0, 0), Format: tar.FormatGNU}); err != nil {
			return b.Bytes(), err
		}
		if _, err := w.Write(f.Content.Bytes()); err != nil {
			return b.Bytes(), err
		}
	}
	err := w.Close()
	return b.Bytes(), err
}
