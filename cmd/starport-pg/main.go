// SPDX-License-Identifier: Apache-2.0

// Command starport-pg is the entrypoint of the PostgreSQL image that Starport runs
// databases from. See package pgentry.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Work-Fort/Starport/internal/infra/pgentry"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	c, err := pgentry.FromEnv(os.Getenv)
	if err == nil {
		err = pgentry.Run(ctx, c)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "starport-pg:", err)
		stop()
		os.Exit(1) //nolint:gocritic // stop was called
	}
}
