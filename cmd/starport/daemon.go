// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/Work-Fort/Starport/internal/app"
	"github.com/Work-Fort/Starport/internal/config"
	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/factory"
	"github.com/Work-Fort/Starport/internal/infra/httpapi"
	"github.com/Work-Fort/Starport/internal/infra/nexus"
	"github.com/Work-Fort/Starport/internal/infra/oidc"
	"github.com/Work-Fort/Starport/internal/infra/peer"
	"github.com/Work-Fort/Starport/internal/infra/secretfiles"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
)

const (
	shutdownTimeout = 10 * time.Second
	reconcileEvery  = 5 * time.Second
)

// runDaemon serves until ctx ends or the listener fails. The database closes
// after the last request.
func runDaemon(ctx context.Context, cfg *config.Config) (err error) {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel})))

	store, err := sqlstore.Open(ctx, cfg.DB)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()

	service := app.NewService(store, store, store)
	api := &httpapi.API{Health: app.NewHealth(store), Version: Version, Service: service, Tasks: app.NewTasks(service, store)}
	// The background work ends before the database closes.
	ctx, stop := context.WithCancel(ctx)
	var background sync.WaitGroup
	defer background.Wait()
	defer stop()
	if cfg.OIDC.Issuer != "" {
		tokens, err := oidc.New(oidc.Config{Issuer: cfg.OIDC.Issuer, JWKSURL: cfg.OIDC.JWKSURL, Audiences: cfg.OIDC.Audiences,
			CACertFile: cfg.OIDC.CACertFile, CheckURL: domain.CheckURL})
		if err != nil {
			return err
		}
		api.Tokens = tokens
		background.Go(func() { tokens.Run(ctx) })
	}
	secrets := secretfiles.New(cfg.SecretsDir)
	registry, compute := factory.New(store, secrets), nexus.New(store, secrets)
	deployer := app.NewDeployer(store, registry, compute, secrets, time.Now)
	worker := app.NewWorker(store, app.Runtimes{Databases: nexus.NewDatabases(compute), Jobs: nexus.NewJobs(compute), Secrets: secrets, Registry: registry})
	peers := peer.New(store, secrets)
	deployer.With(worker, app.NewIngress(store, peers, peers))
	background.Go(func() { app.NewReconciler(store, store, deployer).Run(ctx, reconcileEvery) })
	background.Go(func() { worker.Run(ctx, reconcileEvery) })

	server := api.Server(cfg.Addr)
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	return serve(ctx, server, listener, shutdownTimeout)
}

// serve runs server until ctx ends or it fails, then gives the requests under
// way until timeout to finish.
func serve(ctx context.Context, server *http.Server, listener net.Listener, timeout time.Duration) error {
	slog.Info("listening", "addr", listener.Addr().String())
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()

	var err error
	select {
	case <-ctx.Done():
		slog.Info("shutting down")
	case err = <-failed:
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if stop := server.Shutdown(ctx); stop != nil {
		slog.Warn("cutting the requests still under way", "err", stop)
		err = errors.Join(err, server.Close())
	}
	return err
}
