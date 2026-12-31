// SPDX-License-Identifier: Apache-2.0

package internal

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/Work-Fort/Starport"

func within(pkg, parent string) bool { return pkg == parent || strings.HasPrefix(pkg, parent+"/") }

// broken says what is wrong with a file of the package dir importing imp, or "".
// Dependencies point inward: cmd wires infra to app, and both know only domain.
// Tests keep the same rules, but may also use dbtest where databases are, catest and enginetest.
func broken(dir, imp string, test bool) string {
	isOwn := within(imp, module)
	own := strings.TrimPrefix(strings.TrimPrefix(imp, module), "/")
	first, _, _ := strings.Cut(imp, "/")
	thirdParty := !isOwn && strings.Contains(first, ".")
	outside := func(allowed ...string) string {
		if isOwn && own != dir && !slices.Contains(allowed, own) {
			return "may not depend on " + imp
		}
		return ""
	}
	if isOwn && dir != own && (own == "internal/infra/dbtest" || own == "internal/infra/catest" || own == "internal/infra/enginetest") {
		if test && (strings.HasPrefix(dir, "internal/infra/") || strings.HasPrefix(dir, "cmd/")) {
			return ""
		}
		return "is for tests of adapters and commands"
	}
	parses := imp == "net/netip" || imp == "net/url" // they parse text and reach nothing
	switch {
	case dir == "internal/domain", dir == "internal/app": // both flat: what is below them has no rule
		if thirdParty || slices.ContainsFunc([]string{"C", "database/sql", "net", "os", "syscall"},
			func(infrastructure string) bool { return !parses && within(imp, infrastructure) }) {
			return "belongs behind a port"
		}
		if dir == "internal/domain" {
			return outside()
		}
		return outside("internal/domain")
	case dir == "internal/config":
		if thirdParty && imp != "github.com/spf13/pflag" && imp != "github.com/spf13/viper" {
			return "is not needed to read settings"
		}
		return outside("internal/domain")
	case dir == "internal/infra/httpapi": // drives the app instead of serving it
		return outside("internal/domain", "internal/app")
	case strings.HasPrefix(dir, "internal/infra/"):
		return outside("internal/domain")
	case strings.HasPrefix(dir, "cmd/"):
		if thirdParty && imp != "github.com/spf13/cobra" {
			return "belongs behind a port"
		}
		return ""
	case dir == "web": // only holds the built files
		if thirdParty {
			return "is not needed to embed files"
		}
		return outside()
	case dir == "internal" && test && !thirdParty:
		return outside()
	}
	return "is in a package without a rule: give it one"
}

// scan checks every Go file below root, whatever its build tags. It returns
// what is wrong and the directories it found code in.
func scan(root string) (wrong []string, dirs map[string]bool, err error) {
	dirs = map[string]bool{}
	err = fs.WalkDir(os.DirFS(root), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && name != "." && strings.HasPrefix(d.Name(), ".") {
			return fs.SkipDir
		}
		if d.IsDir() || path.Ext(name) != ".go" {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, name), nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		dirs[path.Dir(name)] = true
		for _, i := range f.Imports {
			imp, err := strconv.Unquote(i.Path.Value)
			if err != nil {
				return err
			}
			if why := broken(path.Dir(name), imp, strings.HasSuffix(name, "_test.go")); why != "" {
				wrong = append(wrong, fmt.Sprintf("%s: %s %s", name, imp, why))
			}
		}
		return nil
	})
	return wrong, dirs, err
}

func TestNothingGoesAroundThePorts(t *testing.T) {
	wrong, dirs, err := scan("..")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range wrong {
		t.Error(w)
	}
	for _, dir := range []string{"cmd/starport", "cmd/starport-pg", "internal/app", "internal/config", "internal/domain", "internal/infra/apiclient", "internal/infra/armory", "internal/infra/container", "internal/infra/factory", "internal/infra/httpapi", "internal/infra/mtls", "internal/infra/nexus", "internal/infra/peer", "internal/infra/pgentry", "internal/infra/sqlstore", "internal/infra/stepca", "web"} {
		if !dirs[dir] {
			t.Errorf("found no code in %s: were its rules left behind?", dir)
		}
	}
}

// TestTheScanFindsViolations plants files that break the rules in a tree of
// their own, and expects each to be reported.
func TestTheScanFindsViolations(t *testing.T) {
	bad := map[string]string{
		"internal/domain/db.go":           `import "database/sql"`,
		"internal/domain/tagged.go":       `import "net/http"`,
		"internal/domain/sdk_test.go":     `import _ "github.com/google/uuid"`,
		"internal/domain/deeper/types.go": `import "context"`,
		"internal/app/store.go":           `import . "` + module + `/internal/infra/sqlstore"`,
		"internal/infra/a/a.go":           `import alias "` + module + `/internal/infra/b"`,
		"cmd/starport/driver.go":          `import _ "modernc.org/sqlite"`,
		"pkg/helper.go":                   `import "fmt"`,
		"web/app.go":                      `import "` + module + `/internal/app"`,
		"web/config.go":                   `import "github.com/spf13/viper"`,
	}
	good := map[string]string{
		"internal/domain/types.go": `import "time"`,
		"internal/domain/addr.go":  `import "net/netip"`,
		"internal/infra/b/b.go":    `import "database/sql"`,
	}
	root := t.TempDir()
	write := func(name, imports string) {
		t.Helper()
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("//go:build never\n\npackage x\n\n"+imports+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, imports := range bad {
		write(name, imports)
	}
	for name, imports := range good {
		write(name, imports)
	}
	wrong, _, err := scan(root)
	if err != nil {
		t.Fatal(err)
	}
	for name := range bad {
		if !slices.ContainsFunc(wrong, func(w string) bool { return strings.HasPrefix(w, name+": ") }) {
			t.Errorf("%s was not reported", name)
		}
	}
	if len(wrong) != len(bad) {
		t.Errorf("got %d reports, want %d:\n%s", len(wrong), len(bad), strings.Join(wrong, "\n"))
	}
}

func TestTheBoundaryRules(t *testing.T) {
	for _, c := range []struct {
		dir, imp string
		test, ok bool
	}{
		{"internal/domain", "errors", false, true},
		{"internal/domain", "C", false, false},
		{"internal/domain", "database/sql/driver", false, false},
		{"internal/domain", "os/exec", false, false},
		{"internal/domain", "google.golang.org/protobuf/proto", false, false},
		{"internal/domain", module, false, false},
		{"internal/domain", module + "/internal/app", false, false},
		{"internal/domain", module + "/internal/domain", true, true},
		{"internal/app", module + "/internal/domain", false, true},
		{"internal/app", module + "/internal/domainx", false, false},
		{"internal/app", module + "/internal/config", false, false},
		{"internal/app", module + "/internal/infra/sqlstore", true, false},
		{"internal/app", module + "/internal/infra/dbtest", true, false},
		{"internal/app", "database/sql", false, false},
		{"internal/config", "github.com/spf13/viper", false, true},
		{"internal/config", "github.com/google/uuid", false, false},
		{"internal/config", module + "/internal/infra/sqlstore", false, false},
		{"internal/infra/httpapi", module + "/internal/app", false, true},
		{"internal/infra/httpapi", module + "/internal/infra/sqlstore", false, false},
		{"internal/infra/sqlstore", "github.com/google/uuid", false, true},
		{"internal/infra/sqlstore", module + "/internal/app", false, false},
		{"internal/infra/sqlstore", module + "/internal/infra/dbtest", true, true},
		{"internal/infra/sqlstore", module + "/internal/infra/dbtest", false, false},
		{"cmd/starport", module + "/internal/infra/sqlstore", false, true},
		{"cmd/starport", module + "/internal/infra/dbtest", false, false},
		{"internal/infra/stepca", module + "/internal/infra/catest", true, true},
		{"internal/infra/stepca", module + "/internal/infra/catest", false, false},
		{"internal/app", module + "/internal/infra/catest", true, false},
		{"internal/infra/container", module + "/internal/infra/enginetest", true, true},
		{"internal/infra/container", module + "/internal/infra/enginetest", false, false},
		{"cmd/starport", "github.com/jackc/pgx/v5", false, false},
		{".", "fmt", false, false},
	} {
		if why := broken(c.dir, c.imp, c.test); (why == "") != c.ok {
			t.Errorf("%s imports %s (test: %t): %q", c.dir, c.imp, c.test, why)
		}
	}
}
