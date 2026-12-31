-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- What an operation copies to Factory first, as JSON, and whether that was done. And
-- what in the request its failure is about.
ALTER TABLE operations ADD COLUMN imports TEXT NOT NULL DEFAULT '';
ALTER TABLE operations ADD COLUMN imported BIGINT NOT NULL DEFAULT 0;
ALTER TABLE operations ADD COLUMN failure_field TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE operations DROP COLUMN failure_field;
ALTER TABLE operations DROP COLUMN imported;
ALTER TABLE operations DROP COLUMN imports;
