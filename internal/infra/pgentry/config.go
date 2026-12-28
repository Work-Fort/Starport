// SPDX-License-Identifier: Apache-2.0

// Package pgentry is what runs first in the VM of a managed database. It gives the
// role of the app its password over the local socket, and only then lets PostgreSQL
// listen on the network. Nothing has to be run in the VM from outside.
//
// The superuser never has a password and can't sign in over the network.
package pgentry

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// The modes of STARPORT_DB_MODE.
const (
	// ModeServe serves the database, which is made if there is none.
	ModeServe = "serve"
	// ModeVerify reads a restored database in full and ends. It never listens on the
	// network and never makes a database.
	ModeVerify = "verify"
)

const (
	mount      = "/var/lib/postgresql"
	socket     = "/var/run/postgresql"
	secret     = "/run/nexus/secrets/database-password"
	programs   = "/usr/lib/postgresql/%s/bin"
	postgresID = 999 // user and group of the official Debian image
)

var (
	// roleSyntax is what Starport accepts. It can't end a quoted name.
	roleSyntax = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	pathSyntax = regexp.MustCompile(`^/[A-Za-z0-9/._-]+$`)
	dataSyntax = regexp.MustCompile(`^` + mount + `/([1-9][0-9]*)/data$`)
)

// Config says what to run. The environment only sets the first group. The rest is
// fixed by FromEnv, and only differs in tests.
type Config struct {
	Mode      string
	Role      string // of the app, and the name of its database
	Port      int
	ReadyPort int
	ReadyPath string // names the epoch and credential version, so an answer is never of another instance
	Epoch     int64
	Version   string // of the credential

	Mount     string // where the drive has to be
	Major     string // directory below Mount that has the data directory
	Socket    string // directory
	Secret    string // file with the password of Role
	Programs  string // directory
	UID, GID  int    // that everything runs as after the drive was looked at
	LocalAuth string // how the superuser signs in over the socket
	Listen    string // address for apps
	Log       io.Writer
	// Options and InitOptions are more arguments of postgres and initdb.
	Options, InitOptions []string
	// CheckMount fails if there is no drive at a path.
	CheckMount func(path string) error
}

// FromEnv reads the settings that Starport gives to the VM.
func FromEnv(getenv func(string) string) (Config, error) {
	c := Config{
		Mode: getenv("STARPORT_DB_MODE"), Role: getenv("STARPORT_DB_ROLE"), Version: getenv("STARPORT_DB_CREDENTIAL_VERSION"),
		ReadyPath: getenv("STARPORT_DB_READY_PATH"),
		Mount:     mount, Socket: socket, Secret: secret, UID: postgresID, GID: postgresID,
		LocalAuth: "peer", Listen: "*", Log: os.Stderr, CheckMount: checkMount,
	}
	var bad []string
	check := func(name string, ok bool) {
		if !ok {
			bad = append(bad, name)
		}
	}
	port := func(name string) int {
		n, err := strconv.Atoi(getenv(name))
		check(name, err == nil && n > 0 && n <= 65535)
		return n
	}
	check("STARPORT_DB_MODE", c.Mode == ModeServe || c.Mode == ModeVerify)
	check("STARPORT_DB_ROLE", roleSyntax.MatchString(c.Role) && c.Role != "postgres" && !strings.HasPrefix(c.Role, "pg_"))
	check("STARPORT_DB_CREDENTIAL_VERSION", c.Version != "")
	var err error
	c.Epoch, err = strconv.ParseInt(getenv("STARPORT_DB_EPOCH"), 10, 64)
	check("STARPORT_DB_EPOCH", err == nil && c.Epoch > 0)
	if m := dataSyntax.FindStringSubmatch(getenv("PGDATA")); m != nil {
		c.Major, c.Programs = m[1], fmt.Sprintf(programs, m[1])
	} else {
		check("PGDATA", false)
	}
	c.Port = port("PGPORT")
	if c.Mode == ModeServe {
		c.ReadyPort = port("STARPORT_DB_READY_PORT")
		check("STARPORT_DB_READY_PORT (the same as PGPORT)", c.ReadyPort != c.Port)
		check("STARPORT_DB_READY_PATH", pathSyntax.MatchString(c.ReadyPath))
	}
	if len(bad) > 0 {
		return Config{}, errors.New("missing or not allowed: " + strings.Join(bad, ", "))
	}
	return c, nil
}
