-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- The revision that was active, and whether the backup policy asked for the backup.
ALTER TABLE backups ADD COLUMN revision_id TEXT NOT NULL DEFAULT '';
ALTER TABLE backups ADD COLUMN schema_version TEXT NOT NULL DEFAULT '';
ALTER TABLE backups ADD COLUMN scheduled BIGINT NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE backups DROP COLUMN scheduled;
ALTER TABLE backups DROP COLUMN schema_version;
ALTER TABLE backups DROP COLUMN revision_id;
