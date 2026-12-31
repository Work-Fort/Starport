// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Work-Fort/Starport/internal/infra/apiclient"
	"github.com/Work-Fort/Starport/internal/infra/armory"
)

const (
	catalogTimeout = time.Minute
	// readyInterval is how often --wait asks.
	readyInterval = time.Second
)

// catalogFlags say which catalogs to read. Reading them is up to the client: the daemon
// takes no part in it.
var catalogFlags = []envFlag{
	{"pylon-url", "", "address of the Fort's Pylon, which knows the approved catalogs"},
	{"catalog-id", "", "ID of the catalog in Pylon, if there are several"},
	{"catalog-url", "", "address of the catalog itself"},
}

func catalogCommand() *cobra.Command {
	search := &cobra.Command{Use: "search [<query>]", Short: "Find apps that have all words of the query, or list all", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sources, err := sourcesOf(cmd)
			if err != nil {
				return err
			}
			var apps []apiclient.App
			for _, s := range sources {
				err := inCatalog(cmd, s, func(c *armory.Catalog) { apps = append(apps, apiclient.Search(s, c, strings.Join(args, ""))...) })
				if err != nil {
					return err
				}
			}
			answer, err := apiclient.Found(apps)
			if err != nil {
				return err
			}
			return show(cmd, answer)
		}}
	one := &cobra.Command{Use: "show <app-id>", Short: "Show an app, its images and what it needs", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := findApp(cmd, args[0])
			if err != nil {
				return err
			}
			answer, err := app.Show()
			if err != nil {
				return err
			}
			return show(cmd, answer)
		}}
	c := &cobra.Command{Use: "catalog", Short: "Find apps to install", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	addFlags(c, slices.Concat(catalogFlags, connectionFlags[1:])) // all but the address of Starport
	c.PersistentFlags().Bool("json", false, "print JSON")
	c.AddCommand(search, one)
	return c
}

// sourcesOf returns the catalogs to read. There is no default: which ones a Fort approves
// is up to that Fort, and it may be none.
func sourcesOf(cmd *cobra.Command) ([]apiclient.Source, error) {
	id, address := setting(cmd, "catalog-id"), setting(cmd, "catalog-url")
	if address != "" {
		if _, err := catalogAddress(address); err != nil {
			return nil, fmt.Errorf("--catalog-url: %w", err)
		}
	}
	if setting(cmd, "pylon-url") == "" {
		if address == "" {
			return nil, errors.New("which catalog? Give --pylon-url for those that the Fort approves, or --catalog-url")
		}
		return []apiclient.Source{{ID: id, URL: address}}, nil
	}
	pylon, err := connectTo(cmd, "pylon-url")
	if err != nil {
		return nil, err
	}
	all, err := pylon.CatalogSources(cmd.Context())
	if err != nil {
		return nil, err
	}
	fitting := slices.DeleteFunc(slices.Clone(all), func(s apiclient.Source) bool {
		return id != "" && s.ID != id || address != "" && s.URL != address
	})
	switch {
	case len(fitting) > 0:
		return fitting, nil
	case len(all) == 0 && address == "":
		return nil, errors.New("the Fort approves no catalog. An admin of the Fort can add one in Pylon")
	case id != "":
		return nil, errors.New("the Fort approves no catalog with this --catalog-id and --catalog-url")
	}
	return []apiclient.Source{{URL: address}}, nil // to look at, but not to install from
}

// catalogAddress checks the address of a catalog. The error doesn't quote it, as it may
// have a password.
func catalogAddress(address string) (*url.URL, error) {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return nil, errors.New("want http:// or https:// with a host, and no user")
	}
	return u, nil
}

// inCatalog reads a catalog. No credentials are sent there. Plain HTTP is fine for one that
// people host themselves, but they hear of it.
func inCatalog(cmd *cobra.Command, s apiclient.Source, do func(*armory.Catalog)) error {
	u, err := catalogAddress(s.URL)
	if err != nil {
		return fmt.Errorf("the address of the catalog %s in Pylon: %w", s.ID, err)
	}
	if u.Scheme == "http" {
		cmd.PrintErrf("Warning: reading catalog %s without encryption. Use an https:// address if there is one.\n", s.URL)
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), catalogTimeout)
	defer cancel()
	c, err := armory.New(nil, "").Catalog(ctx, s.URL)
	if err != nil {
		return fmt.Errorf("%s: %w", s.URL, err)
	}
	do(c)
	return nil
}

// findApp returns the one app with an ID.
func findApp(cmd *cobra.Command, id string) (apiclient.App, error) {
	sources, err := sourcesOf(cmd)
	if err != nil {
		return apiclient.App{}, err
	}
	var found []apiclient.App
	for _, s := range sources {
		if err := inCatalog(cmd, s, func(c *armory.Catalog) {
			if app, ok := apiclient.Find(s, c, id); ok {
				found = append(found, app)
			}
		}); err != nil {
			return apiclient.App{}, err
		}
	}
	switch len(found) {
	case 0:
		return apiclient.App{}, fmt.Errorf(`no catalog has the app %q. "starport catalog search" shows what there is`, id)
	case 1:
		return found[0], nil
	}
	var ids []string
	for _, a := range found {
		ids = append(ids, a.Source.ID)
	}
	return apiclient.App{}, fmt.Errorf("several catalogs have the app %q. Choose one with --catalog-id: %s", id, strings.Join(ids, ", "))
}

func installCommand() *cobra.Command {
	c := changes("install <app-id>", "Install an app from a catalog", 1, nil)
	c.RunE = func(cmd *cobra.Command, args []string) error {
		app, err := findApp(cmd, args[0])
		if err != nil {
			return err
		}
		if app.Source.ID == "" && setting(cmd, "pylon-url") != "" {
			return fmt.Errorf("the Fort doesn't approve the catalog %s. Nothing was sent", app.Source.URL)
		}
		in := apiclient.Inputs{Slug: text(cmd, "slug"), Name: text(cmd, "display-name"), Repository: text(cmd, "image-repo"),
			Platform: text(cmd, "platform"), Digest: text(cmd, "image-digest")}
		in.Env, _ = cmd.Flags().GetStringArray("env")
		in.SecretFiles, _ = cmd.Flags().GetStringArray("secret-file")
		in.Cores, _ = cmd.Flags().GetInt32("cores")
		in.MemoryMiB, _ = cmd.Flags().GetInt32("memory-mib")
		change, notes, err := apiclient.Install(project(cmd), app, in)
		if err != nil {
			return err
		}
		client, err := connect(cmd)
		if err != nil {
			return err
		}
		for _, n := range notes {
			cmd.PrintErrln(n)
		}
		answer, err := client.Do(cmd.Context(), change, termsOf(cmd))
		if err != nil {
			return err
		}
		if wait, _ := cmd.Flags().GetBool("wait"); !wait {
			return show(cmd, answer)
		}
		accepted, err := answer.Accepted()
		if err != nil {
			return err
		}
		cmd.PrintErrf("Accepted as operation %s of installation %s. Waiting until it is ready.\n", accepted.Operation, accepted.Installation)
		timeout, _ := cmd.Flags().GetDuration("wait-timeout")
		ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
		defer cancel()
		if answer, err = client.Ready(ctx, accepted, readyInterval); err != nil {
			return err
		}
		return show(cmd, answer)
	}
	f := c.Flags()
	f.String("slug", "", "slug of the installation, which needs an enrollment (default: the name of the app)")
	f.String("display-name", "", "display name of the installation (default: that of the app)")
	f.String("image-repo", "", "ID of the repository in Factory that Starport copies the image to")
	f.String("platform", "", "platform of the Fort's nodes, such as linux/amd64 (default: the only one of the app)")
	f.String("image-digest", "", "refuse the installation if the catalog has another image than this one")
	f.StringArray("env", nil, "NAME=value of a variable; not for secrets. Can be repeated")
	f.StringArray("secret-file", nil, "filename=<name>,ref_id=<secret>,version=<version>[,mode=0400][,uid=<n>][,gid=<n>][,for=<variable>]. Can be repeated")
	f.Int32("cores", 1, "CPU cores")
	f.Int32("memory-mib", 512, "memory in MiB")
	f.Bool("wait", false, "wait until the app is ready, and fail if it doesn't get there")
	f.Duration("wait-timeout", 10*time.Minute, "how long --wait waits")
	addFlags(c, slices.Concat(connectionFlags, catalogFlags))
	c.PersistentFlags().Bool("json", false, "print JSON: the operation, or with --wait the operation and the status")
	return c
}
