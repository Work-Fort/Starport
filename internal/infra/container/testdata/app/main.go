// SPDX-License-Identifier: Apache-2.0

// Command app is what the tests run in real containers. It says what it was given.
package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const secrets = "/run/nexus/secrets"

func main() {
	http.HandleFunc("/ready", func(http.ResponseWriter, *http.Request) {})
	http.HandleFunc("/env", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, os.Getenv(r.URL.Query().Get("name")))
	})
	http.HandleFunc("/files", func(w http.ResponseWriter, _ *http.Request) {
		entries, _ := os.ReadDir(secrets)
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				continue
			}
			content, _ := os.ReadFile(filepath.Join(secrets, e.Name()))
			owner := info.Sys().(*syscall.Stat_t)
			_, _ = fmt.Fprintf(w, "%s %o %d:%d %s\n", e.Name(), info.Mode().Perm(), owner.Uid, owner.Gid, content)
		}
		if err := os.WriteFile(filepath.Join(secrets, "new"), nil, 0o600); err != nil {
			_, _ = fmt.Fprint(w, "read-only")
		}
	})
	http.HandleFunc("/dial", func(w http.ResponseWriter, r *http.Request) {
		c, err := net.DialTimeout("tcp", r.URL.Query().Get("to"), 2*time.Second)
		if err != nil {
			_, _ = fmt.Fprint(w, "no")
			return
		}
		_ = c.Close()
		_, _ = fmt.Fprint(w, "yes")
	})
	if err := http.ListenAndServe(":8080", nil); err != nil {
		os.Exit(1)
	}
}
