// SPDX-License-Identifier: Apache-2.0

package apiclient

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	starportv1 "github.com/Work-Fort/Proto/gen/go/workfort/starport/v1"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// unknown is shown for what isn't known, which is never the same as 0.
const unknown = "-"

// Answer is what Starport said.
type Answer struct {
	// JSON is the answer as it was sent.
	JSON   []byte
	layOut func([]byte) (*Text, error)
}

// Text lays the answer out for people.
func (a *Answer) Text() (*Text, error) {
	t, err := a.layOut(a.JSON)
	if err != nil {
		return nil, fmt.Errorf("the answer can't be read; try --json: %w", err)
	}
	return t, nil
}

// Text is an answer for people.
type Text struct {
	// Notes aren't part of what was asked for: who asks, that a list is empty, or
	// how to get the next page.
	Notes  []string
	blocks []block
}

type block struct {
	title string
	rows  [][]string
}

// Write writes everything but the notes.
func (t *Text) Write(w io.Writer) error {
	for i, b := range t.blocks {
		if i > 0 {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
		if b.title != "" {
			if _, err := fmt.Fprintln(w, b.title); err != nil {
				return err
			}
		}
		table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, row := range b.rows {
			cells := make([]string, len(row))
			for i, c := range row {
				if cells[i] = clean(c); cells[i] == "" {
					cells[i] = unknown
				}
			}
			if _, err := fmt.Fprintln(table, strings.Join(cells, "\t")); err != nil {
				return err
			}
		}
		if err := table.Flush(); err != nil {
			return err
		}
	}
	return nil
}

// details adds names and their values.
func (t *Text) details(pairs ...string) {
	b := block{}
	for i := 0; i+1 < len(pairs); i += 2 {
		b.rows = append(b.rows, []string{pairs[i] + ":", pairs[i+1]})
	}
	t.blocks = append(t.blocks, b)
}

// section adds a table with a title, unless there is nothing in it.
func (t *Text) section(title string, head []string, rows [][]string) {
	if len(rows) > 0 {
		t.blocks = append(t.blocks, block{title, append([][]string{head}, rows...)})
	}
}

// list adds the one table of a list.
func (t *Text) list(what, next string, head []string, rows [][]string) {
	t.section("", head, rows)
	if len(rows) == 0 {
		t.Notes = append(t.Notes, "No "+what+".")
	}
	if next != "" {
		t.Notes = append(t.Notes, "There are more. For the next page: --page-token "+clean(next))
	}
}

// clean keeps text of others from breaking the table or controlling the terminal.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r != ' ' && !unicode.IsGraphic(r) {
			return unicode.ReplacementChar
		}
		return r
	}, s)
}

func rows[T any](in []T, row func(T) []string) [][]string {
	out := make([][]string, len(in))
	for i, v := range in {
		out[i] = row(v)
	}
	return out
}

// suffix is the name of an enum value without the prefix that all of its type have.
func suffix(e protoreflect.Enum) string {
	values := e.Descriptor().Values()
	prefix := strings.TrimSuffix(string(values.ByNumber(0).Name()), "UNSPECIFIED")
	if v := values.ByNumber(e.Number()); v != nil {
		return strings.TrimPrefix(string(v.Name()), prefix)
	}
	return fmt.Sprintf("UNKNOWN_%d", e.Number())
}

// word is an enum value for people. A newer service may have others.
func word(e protoreflect.Enum) string {
	if e.Number() == 0 {
		return "unknown"
	}
	return strings.ToLower(strings.ReplaceAll(suffix(e), "_", " "))
}

func moment(at *timestamppb.Timestamp) string {
	if at == nil {
		return unknown
	}
	return at.AsTime().UTC().Format(time.RFC3339)
}

func actor(a *commonv1.ActorRef) string {
	if a.GetKind() == "" {
		return a.GetId()
	}
	return a.GetKind() + ":" + a.GetId()
}

func image(i *starportv1.ImageRef) string {
	if i == nil {
		return unknown
	}
	return i.GetFactoryRepositoryId() + "@" + i.GetDigest()
}

func size(n int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	v, unit := float64(n), 0
	for v >= 1024 && unit < len(units)-1 {
		v /= 1024
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", v, units[unit])
}

func yes(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
