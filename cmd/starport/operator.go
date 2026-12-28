// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/Work-Fort/Starport/internal/config"
	"github.com/Work-Fort/Starport/internal/domain"
	"github.com/Work-Fort/Starport/internal/infra/sqlstore"
)

// operatorCommand is how operators say what installations may use. No request to
// the API can.
func operatorCommand() *cobra.Command {
	operator := &cobra.Command{Use: "operator", Short: "Say what installations may use"}
	apply := &cobra.Command{
		Use:   "apply",
		Short: "Read a JSON document with settings, grants and enrollments, and record it in the database",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(cmd.Flags())
			if err != nil {
				return err
			}
			return applyOperator(cmd.Context(), cfg.DB, cmd.InOrStdin())
		},
	}
	config.AddFlags(apply.Flags())
	operator.AddCommand(apply)
	return operator
}

func applyOperator(ctx context.Context, db string, in io.Reader) (err error) {
	decoder := json.NewDecoder(in)
	decoder.DisallowUnknownFields() // a misspelled member must not be lost
	var document domain.Operator
	if err := decoder.Decode(&document); err != nil {
		return fmt.Errorf("read the document: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("read the document: there is more than one")
	}
	store, err := sqlstore.Open(ctx, db)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	return store.ApplyOperator(ctx, document)
}
