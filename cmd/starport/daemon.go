// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/Work-Fort/Starport/internal/app"
	"github.com/Work-Fort/Starport/internal/config"
	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/armory"
	"github.com/Work-Fort/Starport/internal/infra/container"
	"github.com/Work-Fort/Starport/internal/infra/factory"
	"github.com/Work-Fort/Starport/internal/infra/httpapi"
	"github.com/Work-Fort/Starport/internal/infra/mtls"
	"github.com/Work-Fort/Starport/internal/infra/nexus"
	"github.com/Work-Fort/Starport/internal/infra/oidc"
	"github.com/Work-Fort/Starport/internal/infra/peer"
	"github.com/Work-Fort/Starport/internal/infra/secretfiles"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
	"github.com/Work-Fort/Starport/internal/infra/stepca"
	webui "github.com/Work-Fort/Starport/web"
)

const (
	shutdownTimeout = 10 * time.Second
	reconcileEvery  = 5 * time.Second
	// advisoryTick is how soon after the machine slept the security advisories are read.
	advisoryTick = time.Minute
)

// runDaemon serves until ctx ends or a listener fails. The database closes after
// the last request.
func runDaemon(ctx context.Context, cfg *config.Config) (err error) {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel})))

	var certificates *tls.Config
	if cfg.MTLS.Addr != "" { // before anything is written: without its files there is no start
		certificates, err = mtls.ServerConfig(mtls.Files{Cert: cfg.MTLS.CertFile, Key: cfg.MTLS.KeyFile, ClientCA: cfg.MTLS.ClientCAFile})
		if err != nil {
			return fmt.Errorf("client-certificate listener: %w", err)
		}
	}
	var ca *stepca.CA
	if u := cfg.UpstreamCA; u.URL != "" {
		ca, err = stepca.New(stepca.Config{URL: u.URL, Provisioner: u.Provisioner, Root: u.RootFile, Cert: u.CertFile, Key: u.KeyFile})
		if err != nil {
			return fmt.Errorf("CA for apps: %w", err)
		}
	}
	secrets := secretfiles.New(cfg.SecretsDir)
	var engine *container.Client
	if cfg.Runtime.Kind == config.RuntimeContainer {
		engine, err = container.New(container.Options{Engine: cfg.Runtime.Engine, RegistryCredential: cfg.Runtime.RegistryCredential}, secrets)
		if err != nil {
			return err
		}
	}
	store, err := sqlstore.Open(ctx, cfg.DB)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()

	peers := peer.New(store, secrets)
	runs := runtimeOf(engine, store, secrets, peers)
	registry := factory.New(store, secrets)
	catalogs := armory.New(nil)
	imports := app.NewImporter(peers, catalogs, registry)
	service := app.NewService(store, store, store).Limit(runs.check).Import(imports)
	api := &httpapi.API{Health: app.NewHealth(store), Version: Version, Service: service, Tasks: app.NewTasks(service, store), UI: webui.Files()}
	// The background work ends before the database closes.
	ctx, stop := context.WithCancel(ctx)
	var background sync.WaitGroup
	defer background.Wait()
	defer stop()
	if cfg.OIDC.Issuer != "" {
		issuers := []oidc.Config{{Issuer: cfg.OIDC.Issuer, JWKSURL: cfg.OIDC.JWKSURL, Audiences: cfg.OIDC.Audiences,
			CACertFile: cfg.OIDC.CACertFile, CheckURL: domain.CheckURL}}
		for _, e := range cfg.OIDC.Extra {
			issuers = append(issuers, oidc.Config{Issuer: e.Issuer, JWKSURL: e.JWKSURL, Audiences: e.Audiences,
				CACertFile: e.CACertFile, CheckURL: domain.CheckURL, Namespace: e.Namespace})
		}
		tokens, err := oidc.NewIssuers(issuers...)
		if err != nil {
			return err
		}
		api.Tokens = tokens
		background.Go(func() { tokens.Run(ctx) })
	}
	deployer := app.NewDeployer(store, registry, runs.compute, secrets, time.Now)
	worker := app.NewWorker(store, app.Runtimes{Databases: runs.databases, Jobs: runs.jobs, Secrets: secrets, Registry: registry})
	var signer domain.UpstreamSigner
	if ca != nil { // not a nil CA in the interface
		signer = ca
	}
	upstream := app.NewUpstreamTLS(store, runs.drives, signer, cfg.UpstreamCA.DNSSuffix, time.Now)
	api.Upstream, api.Nodes = upstream, cfg.UpstreamCA.Nodes
	deployer.With(worker, app.NewIngress(store, peers, peers).Verify(stepca.NewProber(ca))).Enroll(upstream).Import(imports)
	background.Go(func() {
		app.NewReconciler(store, store, deployer).Run(ctx, reconcileEvery)
		imports.Wait() // they use the database
	})
	background.Go(func() { worker.Run(ctx, reconcileEvery) })
	background.Go(func() {
		app.NewAdvisoryWatcher(peers, catalogs, store, time.Now, slog.Default()).Run(ctx, advisoryTick)
	})

	servers := []*http.Server{api.Server(cfg.Addr)}
	if certificates != nil {
		server := api.CertificateServer(cfg.MTLS.Addr, mtls.Identify(cfg.MTLS.SANSuffix))
		server.TLSConfig = certificates
		servers = append(servers, server)
	}
	listeners, err := listen(servers)
	if err != nil {
		return err
	}
	return serve(ctx, servers, listeners, shutdownTimeout)
}

// runtime is what runs apps.
type runtime struct {
	compute   domain.Compute
	databases domain.DatabaseRuntime
	jobs      domain.JobRuntime
	drives    domain.CredentialDrives
	// check refuses a release that it can't run.
	check func(domain.Release) error
}

// runtimeOf returns the one on engine, or that of Nexus without one.
func runtimeOf(engine *container.Client, settings domain.SettingsReader, credentials domain.CredentialSource, peers *peer.Peers) runtime {
	if engine != nil {
		return runtime{engine, container.Databases{}, container.Jobs{}, container.CredentialDrives{}, container.CheckRelease}
	}
	compute := nexus.New(settings, credentials)
	return runtime{compute, nexus.NewDatabases(compute), nexus.NewJobs(compute), nexus.NewCredentialDrives(compute, peers.HTTP),
		func(domain.Release) error { return nil }}
}

// listen opens the address of every server, or none.
func listen(servers []*http.Server) ([]net.Listener, error) {
	var listeners []net.Listener
	for _, s := range servers {
		l, err := net.Listen("tcp", s.Addr)
		if err != nil {
			for _, open := range listeners {
				err = errors.Join(err, open.Close())
			}
			return nil, err
		}
		listeners = append(listeners, l)
	}
	return listeners, nil
}

// serve runs each server on its listener until ctx ends or one of them fails. Then
// it stops them all at once, and gives the requests under way until timeout to finish.
func serve(ctx context.Context, servers []*http.Server, listeners []net.Listener, timeout time.Duration) error {
	failed := make(chan error, len(servers))
	for i, server := range servers {
		slog.Info("listening", "addr", listeners[i].Addr().String(), "client_certificates", server.TLSConfig != nil)
		go func() {
			if server.TLSConfig != nil {
				failed <- server.ServeTLS(listeners[i], "", "")
				return
			}
			failed <- server.Serve(listeners[i])
		}()
	}

	var err error
	select {
	case <-ctx.Done():
		slog.Info("shutting down")
	case err = <-failed:
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	cut := make([]error, len(servers))
	var stopping sync.WaitGroup
	for i, server := range servers {
		stopping.Go(func() {
			if stop := server.Shutdown(ctx); stop != nil {
				slog.Warn("cutting the requests still under way", "addr", listeners[i].Addr().String(), "err", stop)
				cut[i] = server.Close()
			}
		})
	}
	stopping.Wait()
	return errors.Join(append(cut, err)...)
}
