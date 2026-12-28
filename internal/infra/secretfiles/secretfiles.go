// SPDX-License-Identifier: Apache-2.0

// Package secretfiles reads secrets from a directory that something else, such as
// a secret manager's agent, keeps up to date. Starport stores none of them.
//
//	credentials/<name>          Starport's own, for Factory and Nexus
//	secrets/<ref_id>/<version>  those of apps; the content of a version never changes
package secretfiles

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/Work-Fort/Starport/internal/domain"
)

// maxSize is what Nexus takes for one file.
const maxSize = 64 << 10

// Dir reads from a directory. Without one it has nothing.
type Dir struct{ path string }

var (
	_ domain.SecretResolver   = Dir{}
	_ domain.CredentialSource = Dir{}
)

// New returns a Dir for the directory at path, which may be empty.
func New(path string) Dir { return Dir{path} }

// ResolveSecret implements domain.SecretResolver.
func (d Dir) ResolveSecret(_ context.Context, ref, version string) (domain.Secret, error) {
	content, err := d.read("secrets", ref, version)
	if errors.Is(err, fs.ErrNotExist) {
		return domain.Secret{}, domain.ErrSecretsMissing
	}
	return domain.NewSecret(content), err
}

// Credential implements domain.CredentialSource. It drops white space around it,
// which editors like to add.
func (d Dir) Credential(_ context.Context, name string) (domain.Secret, error) {
	content, err := d.read("credentials", name)
	if err != nil {
		return domain.Secret{}, fmt.Errorf("credential %q: %w", name, errors.Join(domain.ErrUnavailable, err))
	}
	content = bytes.TrimSpace(content)
	if len(content) == 0 {
		return domain.Secret{}, fmt.Errorf("credential %q is empty: %w", name, domain.ErrUnavailable)
	}
	return domain.NewSecret(content), nil
}

func (d Dir) read(names ...string) (content []byte, err error) {
	if d.path == "" {
		return nil, fs.ErrNotExist
	}
	for _, n := range names {
		if n == "" || n == "." || n == ".." || strings.ContainsAny(n, "/\\\x00") {
			return nil, fmt.Errorf("not a plain name: %w", domain.ErrInvalid)
		}
	}
	unavailable := func(err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return fmt.Errorf("%w: %w", domain.ErrUnavailable, err)
	}
	// A root doesn't follow links that lead out of it.
	root, err := os.OpenRoot(d.path)
	if err != nil {
		// The directory itself is missing: nothing is known about the secret.
		return nil, fmt.Errorf("%w: the secrets directory can't be opened", domain.ErrUnavailable)
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	f, err := root.Open(path.Join(names...))
	if err != nil {
		return nil, unavailable(err)
	}
	defer f.Close() //nolint:errcheck // only read from
	content, err = io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, unavailable(err)
	}
	if len(content) > maxSize {
		clear(content)
		return nil, fmt.Errorf("larger than %d bytes: %w", maxSize, domain.ErrInvalid)
	}
	return content, nil
}
