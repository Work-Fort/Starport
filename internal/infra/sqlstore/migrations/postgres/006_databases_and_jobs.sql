-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
ALTER TABLE installations ADD COLUMN uninstall_requested BIGINT NOT NULL DEFAULT 0;
ALTER TABLE installations ADD COLUMN uninstalled_at BIGINT NOT NULL DEFAULT 0;
-- The slug before the uninstall. The column slug then has the ID as well, so that
-- the slug can be used again.
ALTER TABLE installations ADD COLUMN released_slug TEXT NOT NULL DEFAULT '';

CREATE TABLE databases (
	id              TEXT PRIMARY KEY,
	installation_id TEXT NOT NULL UNIQUE REFERENCES installations (id),
	project_id      TEXT NOT NULL,
	state           TEXT NOT NULL CHECK (state IN ('provisioning', 'running', 'stopped', 'retained')),
	spec            TEXT NOT NULL,
	network         TEXT NOT NULL,
	quarantine      TEXT NOT NULL,
	previous_image  TEXT NOT NULL DEFAULT '{}',
	drive           TEXT NOT NULL DEFAULT '',
	epoch           BIGINT NOT NULL DEFAULT 1,
	writer          BIGINT NOT NULL DEFAULT 0,
	ready           BIGINT NOT NULL DEFAULT 0,
	pending_version TEXT NOT NULL DEFAULT '',
	last_backup_at  BIGINT NOT NULL DEFAULT 0,
	created_at      BIGINT NOT NULL,
	updated_at      BIGINT NOT NULL,
	CHECK (writer IN (0, epoch) OR writer < epoch),
	CHECK (ready <= epoch),
	CHECK (network <> quarantine)
);
-- No two databases share a drive.
CREATE UNIQUE INDEX databases_drive ON databases (drive) WHERE drive <> '';

CREATE TABLE retired_credentials (
	database_id TEXT NOT NULL REFERENCES databases (id),
	version     TEXT NOT NULL,
	retired_at  BIGINT NOT NULL,
	PRIMARY KEY (database_id, version)
);

-- Every name that an installation ever gave a drive.
CREATE TABLE database_drives (
	installation_id TEXT NOT NULL REFERENCES installations (id),
	name            TEXT NOT NULL,
	drive           TEXT NOT NULL DEFAULT '',
	retained_at     BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY (installation_id, name)
);

CREATE TABLE tasks (
	id              TEXT PRIMARY KEY,
	installation_id TEXT NOT NULL REFERENCES installations (id),
	project_id      TEXT NOT NULL,
	kind            TEXT NOT NULL CHECK (kind IN ('db_backup', 'db_restore', 'db_rotate_credentials', 'run_one_shot_job')),
	generation      BIGINT NOT NULL,
	state           TEXT NOT NULL CHECK (state IN ('pending', 'blocked', 'succeeded', 'failed')),
	code            TEXT NOT NULL DEFAULT '',
	backup_id       TEXT NOT NULL DEFAULT '',
	job_run_id      TEXT NOT NULL DEFAULT '',
	version         TEXT NOT NULL DEFAULT '',
	target          TEXT NOT NULL DEFAULT '',
	drive           TEXT NOT NULL DEFAULT '',
	prepare_epoch   BIGINT NOT NULL DEFAULT 0,
	prepared        BIGINT NOT NULL DEFAULT 0,
	idempotency_key TEXT NOT NULL,
	request         TEXT NOT NULL,
	created_by      TEXT NOT NULL,
	created_at      BIGINT NOT NULL,
	updated_at      BIGINT NOT NULL,
	finished_at     BIGINT NOT NULL DEFAULT 0,
	UNIQUE (installation_id, kind, created_by, idempotency_key)
);
-- An installation has one task under way at most. Operations are apart: a backup or a
-- job doesn't raise the generation, and a restore or a rotation has one of each.
CREATE UNIQUE INDEX tasks_open ON tasks (installation_id) WHERE state IN ('pending', 'blocked');

CREATE TABLE backups (
	id              TEXT PRIMARY KEY,
	database_id     TEXT NOT NULL REFERENCES databases (id),
	installation_id TEXT NOT NULL REFERENCES installations (id),
	project_id      TEXT NOT NULL,
	state           TEXT NOT NULL CHECK (state IN ('running', 'completed', 'failed')),
	engine_version  TEXT NOT NULL,
	drive           TEXT NOT NULL,
	snapshot        TEXT NOT NULL DEFAULT '',
	size_bytes      BIGINT NOT NULL DEFAULT 0,
	operation_id    TEXT NOT NULL,
	created_at      BIGINT NOT NULL,
	completed_at    BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE job_runs (
	id              TEXT PRIMARY KEY,
	installation_id TEXT NOT NULL REFERENCES installations (id),
	project_id      TEXT NOT NULL,
	purpose         TEXT NOT NULL CHECK (purpose IN ('pre_switch_migration', 'ad_hoc_bootstrap', 'ad_hoc_maintenance')),
	operation_id    TEXT NOT NULL DEFAULT '',
	rollout_id      TEXT NOT NULL DEFAULT '',
	revision_id     TEXT NOT NULL DEFAULT '',
	database_id     TEXT NOT NULL DEFAULT '',
	spec            TEXT NOT NULL,
	network         TEXT NOT NULL,
	generation      BIGINT NOT NULL,
	state           TEXT NOT NULL CHECK (state IN ('pending', 'running', 'succeeded', 'failed', 'outcome_unknown')),
	exit_code       BIGINT,
	code            TEXT NOT NULL DEFAULT '',
	created_by      TEXT NOT NULL DEFAULT '',
	created_at      BIGINT NOT NULL,
	started_at      BIGINT NOT NULL DEFAULT 0,
	finished_at     BIGINT NOT NULL DEFAULT 0,
	CHECK ((purpose = 'pre_switch_migration') = (operation_id = '')),
	CHECK ((purpose = 'pre_switch_migration') = (rollout_id <> '' AND revision_id <> '' AND database_id <> ''))
);
-- A migration has one run, ever.
CREATE UNIQUE INDEX job_runs_migration ON job_runs (rollout_id, revision_id, database_id) WHERE purpose = 'pre_switch_migration';
CREATE INDEX job_runs_open ON job_runs (created_at, id) WHERE state NOT IN ('succeeded', 'failed');

CREATE TABLE job_approvals (
	installation_id TEXT NOT NULL REFERENCES installations (id),
	approval        TEXT NOT NULL,
	created_at      BIGINT NOT NULL,
	PRIMARY KEY (installation_id, approval)
);

-- +goose Down
DROP TABLE job_approvals;
DROP TABLE job_runs;
DROP TABLE backups;
DROP TABLE tasks;
DROP TABLE database_drives;
DROP TABLE retired_credentials;
DROP TABLE databases;
ALTER TABLE installations DROP COLUMN released_slug;
ALTER TABLE installations DROP COLUMN uninstalled_at;
ALTER TABLE installations DROP COLUMN uninstall_requested;
