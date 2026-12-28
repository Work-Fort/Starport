// SPDX-License-Identifier: Apache-2.0

package pgentry

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// chown changes one file or directory, and nothing below it. Tests that don't run as
// root replace it.
var chown = (*os.Root).Chown

// checkMount fails unless something is mounted at path. Without a drive the data
// would go to the root file system of the VM, and be lost with it.
func checkMount(path string) error {
	var at, above syscall.Stat_t
	if err := syscall.Lstat(path, &at); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := syscall.Stat(filepath.Dir(path), &above); err != nil {
		return fmt.Errorf("%s: %w", filepath.Dir(path), err)
	}
	if at.Mode&syscall.S_IFMT != syscall.S_IFDIR || at.Dev == above.Dev {
		return fmt.Errorf("no drive is mounted at %s", path)
	}
	return nil
}

func (c Config) data() string { return filepath.Join(c.Mount, c.Major, "data") }

// directory returns what is known of a directory in root, or nil if there is nothing.
func directory(root *os.Root, name string) (fs.FileInfo, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil && !info.IsDir() {
		err = fmt.Errorf("%s is not a directory", name)
	}
	return info, err
}

func empty(root *os.Root, name string) (bool, error) {
	d, err := root.Open(name)
	if err != nil {
		return false, err
	}
	defer d.Close() //nolint:errcheck // only read from
	if _, err = d.Readdirnames(1); errors.Is(err, io.EOF) {
		return true, nil
	}
	return false, err
}

// prepare lets the user of PostgreSQL reach its data directory, while this still is
// root.
//
// The top of the drive keeps its owner: Nexus can only make snapshots of a drive that
// belongs to it. Nor does anything in a data directory that was there before change:
// a restored one has to be as it was.
func (c Config) prepare() error {
	if err := c.CheckMount(c.Mount); err != nil {
		return err
	}
	if err := os.Chmod(c.Mount, 0o711); err != nil { // to go through, not to list
		return err
	}
	drive, err := os.OpenRoot(c.Mount)
	if err != nil {
		return err
	}
	defer drive.Close() //nolint:errcheck // only a handle
	data := filepath.Join(c.Major, "data")

	above, err := directory(drive, c.Major)
	if err != nil {
		return err
	}
	if above == nil && c.Mode == ModeVerify {
		return errNoDatabase
	}
	if above == nil {
		if err := drive.Mkdir(c.Major, 0o711); err != nil {
			return err
		}
	}
	if above == nil || above.Mode().Perm()&0o011 != 0o011 {
		if err := drive.Chmod(c.Major, 0o711); err != nil {
			return err
		}
	}

	found, err := directory(drive, data)
	if err != nil {
		return err
	}
	if found == nil && c.Mode == ModeVerify {
		return errNoDatabase
	}
	fresh := found == nil
	if fresh {
		err = drive.Mkdir(data, 0o700)
	} else {
		fresh, err = empty(drive, data) // an earlier start may have come no further
	}
	if err != nil {
		return err
	}
	if fresh && c.Mode == ModeServe {
		if err := drive.Chmod(data, 0o700); err != nil {
			return err
		}
		if err := chown(drive, data, c.UID, c.GID); err != nil {
			return err
		}
	}
	return c.prepareSocket()
}

// prepareSocket makes the directory of the socket, which isn't on the drive.
func (c Config) prepareSocket() error {
	if err := os.MkdirAll(c.Socket, 0o755); err != nil {
		return err
	}
	run, err := os.OpenRoot(c.Socket)
	if err != nil {
		return err
	}
	defer run.Close() //nolint:errcheck // only a handle
	if err := run.Chmod(".", 0o755); err != nil {
		return err
	}
	return chown(run, ".", c.UID, c.GID)
}

// drop gives up root for good. The system calls act on all threads.
func (c Config) drop() error {
	if os.Geteuid() == c.UID && os.Getuid() == c.UID {
		return nil // it was never root
	}
	if err := syscall.Setgroups([]int{c.GID}); err != nil {
		return fmt.Errorf("give up the groups of root: %w", err)
	}
	if err := syscall.Setresgid(c.GID, c.GID, c.GID); err != nil {
		return fmt.Errorf("give up the group root: %w", err)
	}
	if err := syscall.Setresuid(c.UID, c.UID, c.UID); err != nil {
		return fmt.Errorf("give up root: %w", err)
	}
	if os.Getuid() != c.UID || os.Geteuid() != c.UID || os.Getgid() != c.GID || os.Getegid() != c.GID || syscall.Setuid(0) == nil {
		return errors.New("still root")
	}
	return nil
}
