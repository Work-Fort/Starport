// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/Work-Fort/Starport/internal/infra/apiclient"
)

// changes returns a command that asks for a change. what makes it from the arguments and
// flags.
func changes(use, short string, args int, what func(cmd *cobra.Command, args []string) (apiclient.Change, error)) *cobra.Command {
	c := inProject(&cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(args), RunE: func(cmd *cobra.Command, args []string) error {
		change, err := what(cmd, args)
		if err != nil {
			return err
		}
		client, err := connect(cmd)
		if err != nil {
			return err
		}
		answer, err := client.Do(cmd.Context(), change, termsOf(cmd))
		if err != nil {
			return err
		}
		return show(cmd, answer)
	}})
	c.Flags().String("idempotency-key", "", "the same key makes a repeated change happen only once (default: a new one)")
	return c
}

// changesOne returns a command that changes an installation.
func changesOne(use, short string, what func(cmd *cobra.Command, r apiclient.Ref) (apiclient.Change, error)) *cobra.Command {
	c := changes(use+" <installation-id>", short, 1, func(cmd *cobra.Command, args []string) (apiclient.Change, error) {
		return what(cmd, apiclient.Ref{Project: project(cmd), Installation: args[0]})
	})
	c.Flags().Int64("expected-generation", 0, "refuse the change if the installation is at another generation (default: the present one)")
	return c
}

// termsOf only has what was given, also if it is empty: Starport refuses that.
func termsOf(cmd *cobra.Command) apiclient.Terms {
	var t apiclient.Terms
	if cmd.Flags().Changed("idempotency-key") {
		key, _ := cmd.Flags().GetString("idempotency-key")
		t.Key = &key
	}
	if cmd.Flags().Changed("expected-generation") {
		n, _ := cmd.Flags().GetInt64("expected-generation")
		t.Generation = &n
	}
	return t
}

// needs adds a flag that has to be there.
func needs(c *cobra.Command, name, usage string) *cobra.Command {
	c.Flags().String(name, "", usage)
	if err := c.MarkFlagRequired(name); err != nil {
		panic(err) // the flag is right above
	}
	return c
}

// text is the value of a flag.
func text(cmd *cobra.Command, name string) string {
	v, _ := cmd.Flags().GetString(name)
	return v
}

// content reads the file of --file.
func content(cmd *cobra.Command) ([]byte, error) {
	name := text(cmd, "file")
	var raw []byte
	var err error
	if name == "-" {
		raw, err = io.ReadAll(cmd.InOrStdin())
	} else {
		raw, err = os.ReadFile(name)
	}
	if err != nil {
		return nil, fmt.Errorf("--file: %w", err)
	}
	return raw, nil
}

// simple is a change that needs nothing but the installation.
func simple(what func(apiclient.Ref) apiclient.Change) func(*cobra.Command, apiclient.Ref) (apiclient.Change, error) {
	return func(_ *cobra.Command, r apiclient.Ref) (apiclient.Change, error) { return what(r), nil }
}

func installationChanges() []*cobra.Command {
	create := needs(changes("create", "Create an installation and deploy a release", 0, func(cmd *cobra.Command, _ []string) (apiclient.Change, error) {
		file, err := content(cmd)
		if err != nil {
			return apiclient.Change{}, err
		}
		return apiclient.Create(project(cmd), file, text(cmd, "slug"), text(cmd, "name"))
	}), "file", "JSON file with the release, or with slug, display_name and release; - for standard input")
	create.Flags().String("slug", "", "slug of the installation (default: that of the file)")
	create.Flags().String("name", "", "display name of the installation (default: that of the file)")
	return []*cobra.Command{
		create,
		changesOne("start", "Start an installation", simple(apiclient.Start)),
		changesOne("stop", "Stop an installation", simple(apiclient.Stop)),
		needs(changesOne("uninstall", "Uninstall an installation for good; its database is kept", func(cmd *cobra.Command, r apiclient.Ref) (apiclient.Change, error) {
			return apiclient.Uninstall(r, text(cmd, "confirm")), nil
		}), "confirm", "slug of the installation, to confirm that it is the right one"),
	}
}

func revisionChanges() []*cobra.Command {
	return []*cobra.Command{
		needs(changesOne("rollout", "Deploy a release as a new revision", func(cmd *cobra.Command, r apiclient.Ref) (apiclient.Change, error) {
			file, err := content(cmd)
			if err != nil {
				return apiclient.Change{}, err
			}
			return apiclient.Rollout(r, file)
		}), "file", "JSON file with the release; - for standard input"),
		needs(changesOne("rollback", "Go back to an earlier revision", func(cmd *cobra.Command, r apiclient.Ref) (apiclient.Change, error) {
			return apiclient.Rollback(r, text(cmd, "revision")), nil
		}), "revision", "ID of the revision"),
	}
}

func databaseChanges() []*cobra.Command {
	restore := needs(needs(changesOne("restore", "Restore a backup to a new drive, and use that", func(cmd *cobra.Command, r apiclient.Ref) (apiclient.Change, error) {
		size, _ := cmd.Flags().GetInt32("target-storage-gib")
		return apiclient.Restore(r, text(cmd, "backup"), text(cmd, "target-name"), size), nil
	}), "backup", "ID of the backup"), "target-name", "name of the new drive")
	restore.Flags().Int32("target-storage-gib", 0, "size of the new drive in GiB (default: that of the present one)")
	return []*cobra.Command{
		changesOne("backup", "Back up the database", simple(apiclient.Backup)),
		restore,
		needs(changesOne("rotate-credentials", "Change the password of the database to another version of its secret", func(cmd *cobra.Command, r apiclient.Ref) (apiclient.Change, error) {
			return apiclient.RotateCredentials(r, text(cmd, "credential-version")), nil
		}), "credential-version", "version of the secret"),
	}
}

func jobChanges() []*cobra.Command {
	run := needs(changesOne("run", "Run a job once", func(cmd *cobra.Command, r apiclient.Ref) (apiclient.Change, error) {
		file, err := content(cmd)
		if err != nil {
			return apiclient.Change{}, err
		}
		return apiclient.RunJob(r, file, text(cmd, "purpose"))
	}), "file", "JSON file with the job, or with purpose and job; - for standard input")
	run.Flags().String("purpose", "", "ad_hoc_bootstrap or ad_hoc_maintenance (default: that of the file)")
	return []*cobra.Command{run}
}
