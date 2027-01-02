// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Work-Fort/Starport/internal/infra/apiclient"
)

// defaultURL is where a daemon without settings listens.
const defaultURL = "http://127.0.0.1:17500"

// connectionFlags are those of every command that calls a running Starport. Each is
// also read from the environment.
var connectionFlags = []envFlag{
	{"url", defaultURL, "address of Starport"},
	{"ca-cert", "", "file with the certificate authorities to trust instead of the system's (PEM)"},
	{"client-cert", "", "file with the client certificate to sign in with (PEM); needs --client-key"},
	{"client-key", "", "file with the key of --client-cert (PEM)"},
	{"token-file", "", "file with the bearer token to sign in with"},
}

type envFlag struct{ name, fallback, usage string }

func envOf(flag string) string {
	return "STARPORT_" + strings.ToUpper(strings.ReplaceAll(flag, "-", "_"))
}

// group is a command that only holds those below it, which all call Starport.
func group(use, short string, below ...*cobra.Command) *cobra.Command {
	c := &cobra.Command{Use: use, Short: short, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	addFlags(c, connectionFlags)
	c.PersistentFlags().Bool("json", false, "print the answer of the API as it is")
	c.AddCommand(below...)
	return c
}

// addFlags adds flags that are also read from the environment.
func addFlags(c *cobra.Command, flags []envFlag) {
	for _, f := range flags {
		c.PersistentFlags().String(f.name, f.fallback, f.usage+" ("+envOf(f.name)+")")
	}
}

// setting is the value of such a flag, or of the environment if it isn't given.
func setting(cmd *cobra.Command, name string) string {
	flag := cmd.Flags().Lookup(name)
	if env := os.Getenv(envOf(name)); env != "" && !flag.Changed {
		return env
	}
	return flag.Value.String()
}

// connect connects to Starport.
func connect(cmd *cobra.Command) (*apiclient.Client, error) { return connectTo(cmd, "url") }

// connectTo connects to the address in a flag, as the caller that the others name.
func connectTo(cmd *cobra.Command, address string) (*apiclient.Client, error) {
	get := func(name string) string { return setting(cmd, name) }
	client, err := apiclient.New(apiclient.Config{URL: get(address), Flag: "--" + address, CACert: get("ca-cert"), ClientCert: get("client-cert"),
		ClientKey: get("client-key"), TokenFile: get("token-file")})
	if err != nil {
		return nil, err
	}
	if client.Exposed() {
		cmd.PrintErrln("Warning: the token is sent without encryption. Use an https:// address if there is one.")
	}
	return client, nil
}

// reads returns a command that shows one resource. what finds it from the arguments.
func reads(use, short string, args int, what func(cmd *cobra.Command, args []string) apiclient.Resource) *cobra.Command {
	return &cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(args), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := connect(cmd)
		if err != nil {
			return err
		}
		answer, err := client.Read(cmd.Context(), what(cmd, args))
		if err != nil {
			return err
		}
		return show(cmd, answer)
	}}
}

// show prints an answer, and what else there is to say about it on standard error.
func show(cmd *cobra.Command, answer *apiclient.Answer) error {
	if raw, _ := cmd.Flags().GetBool("json"); raw {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\n", answer.JSON)
		return err
	}
	text, err := answer.Text()
	if err != nil {
		return err
	}
	if err := text.Write(cmd.OutOrStdout()); err != nil {
		return err
	}
	for _, note := range text.Notes {
		cmd.PrintErrln(note)
	}
	return nil
}

// inProject adds --project.
func inProject(c *cobra.Command) *cobra.Command {
	c.Flags().String("project", "", "ID of the project")
	if err := c.MarkFlagRequired("project"); err != nil {
		panic(err) // the flag is right above
	}
	return c
}

// paged adds the flags for one page of a list.
func paged(c *cobra.Command) *cobra.Command {
	c.Flags().Int("page-size", 0, "how many to show at most (default: Starport chooses)")
	c.Flags().String("page-token", "", "where to go on, as the page before says")
	return c
}

func pageOf(cmd *cobra.Command) apiclient.Page {
	var p apiclient.Page
	if cmd.Flags().Changed("page-size") {
		n, _ := cmd.Flags().GetInt("page-size")
		p.Size = &n
	}
	p.Token, _ = cmd.Flags().GetString("page-token")
	return p
}

func project(cmd *cobra.Command) string {
	id, _ := cmd.Flags().GetString("project")
	return id
}

// apiCommands show and change what the web UI does.
func apiCommands() []*cobra.Command {
	one := func(use, short string, what func(apiclient.Ref) apiclient.Resource) *cobra.Command {
		return inProject(reads(use+" <installation-id>", short, 1, func(cmd *cobra.Command, args []string) apiclient.Resource {
			return what(apiclient.Ref{Project: project(cmd), Installation: args[0]})
		}))
	}
	list := func(use, short string, what func(apiclient.Ref, apiclient.Page) apiclient.Resource) *cobra.Command {
		return paged(inProject(reads(use+" <installation-id>", short, 1, func(cmd *cobra.Command, args []string) apiclient.Resource {
			return what(apiclient.Ref{Project: project(cmd), Installation: args[0]}, pageOf(cmd))
		})))
	}
	part := func(id, short string, what func(apiclient.Ref, string) apiclient.Resource) *cobra.Command {
		return inProject(reads("get <installation-id> <"+id+">", short, 2, func(cmd *cobra.Command, args []string) apiclient.Resource {
			return what(apiclient.Ref{Project: project(cmd), Installation: args[0]}, args[1])
		}))
	}
	installations := paged(inProject(reads("list", "List the installations of a project", 0, func(cmd *cobra.Command, _ []string) apiclient.Resource {
		uninstalled, _ := cmd.Flags().GetBool("include-uninstalled")
		return apiclient.Installations(project(cmd), uninstalled, pageOf(cmd))
	})))
	installations.Flags().Bool("include-uninstalled", false, "also list those that were uninstalled")
	return []*cobra.Command{
		group("projects", "Show projects",
			reads("list", "List the projects that you may read, and your permissions", 0, func(*cobra.Command, []string) apiclient.Resource { return apiclient.Projects() })),
		group("installations", "Show and change installations", append(installationChanges(),
			installations,
			one("get", "Show an installation", apiclient.Installation),
			one("status", "Show the components, database, ingress and image pins of an installation", apiclient.Status),
			one("advisories", "Show the known security problems of an installation", apiclient.Advisories))...),
		group("revisions", "Show the revisions of an installation, and deploy others", append(revisionChanges(),
			list("list", "List revisions, the newest first", apiclient.Revisions),
			part("revision-id", "Show a revision", apiclient.Revision))...),
		group("operations", "Show the operations of an installation",
			list("list", "List operations, the newest first", apiclient.Operations),
			part("operation-id", "Show an operation", apiclient.Operation)),
		group("database", "Back up, restore and show the database of an installation", append(databaseChanges(),
			list("backups", "List backups, the newest first", apiclient.Backups))...),
		group("jobs", "Run jobs of an installation, and show their runs", append(jobChanges(),
			list("list", "List job runs, the newest first", apiclient.Jobs),
			part("job-run-id", "Show a job run", apiclient.Job))...),
		catalogCommand(),
		installCommand(),
	}
}
