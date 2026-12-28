-- SPDX-License-Identifier: Apache-2.0

-- +goose Up
-- Nothing could write to these tables yet: up to v0.2.0 there is no API for
-- installations. For the same reason ingress_slots, which refers to them, is empty.
DROP TABLE idempotency;
DROP TABLE operations;
ALTER TABLE ingress_slots DROP CONSTRAINT ingress_slots_installation_id_fkey;
DROP TABLE installations;

CREATE TABLE settings (
	id       INTEGER PRIMARY KEY CHECK (id = 1),
	document TEXT NOT NULL
);

CREATE TABLE grants (
	principal       TEXT NOT NULL,
	project_id      TEXT NOT NULL,
	installation_id TEXT NOT NULL, -- '' is the whole project
	permission      TEXT NOT NULL,
	PRIMARY KEY (principal, project_id, installation_id, permission)
);

CREATE TABLE secret_grants (
	principal TEXT NOT NULL,
	ref_id    TEXT NOT NULL,
	PRIMARY KEY (principal, ref_id)
);

CREATE TABLE enrollments (
	id              TEXT PRIMARY KEY,
	project_id      TEXT NOT NULL,
	slug            TEXT NOT NULL,
	installation_id TEXT NOT NULL DEFAULT '', -- '' until one is created
	document        TEXT NOT NULL
);
CREATE UNIQUE INDEX enrollments_open ON enrollments (project_id, slug) WHERE installation_id = '';
CREATE UNIQUE INDEX enrollments_bound ON enrollments (installation_id) WHERE installation_id <> '';

CREATE TABLE installations (
	id                  TEXT PRIMARY KEY,
	project_id          TEXT NOT NULL,
	slug                TEXT NOT NULL,
	display_name        TEXT NOT NULL,
	enrollment_id       TEXT NOT NULL UNIQUE REFERENCES enrollments (id),
	desired             TEXT NOT NULL CHECK (desired IN ('running', 'stopped')),
	generation          BIGINT NOT NULL,
	active_revision_id  TEXT NOT NULL DEFAULT '',
	resource_id         TEXT NOT NULL DEFAULT '',
	observed_generation BIGINT NOT NULL DEFAULT 0,
	observed_state      TEXT NOT NULL DEFAULT '',
	created_at          BIGINT NOT NULL,
	updated_at          BIGINT NOT NULL,
	created_by          TEXT NOT NULL,
	updated_by          TEXT NOT NULL,
	UNIQUE (project_id, slug),
	CHECK (observed_generation <= generation)
);

CREATE TABLE revisions (
	id              TEXT PRIMARY KEY,
	installation_id TEXT NOT NULL REFERENCES installations (id),
	project_id      TEXT NOT NULL,
	sequence        BIGINT NOT NULL,
	document        TEXT NOT NULL,
	created_at      BIGINT NOT NULL,
	created_by      TEXT NOT NULL,
	UNIQUE (installation_id, sequence)
);

CREATE TABLE operations (
	id              TEXT PRIMARY KEY,
	project_id      TEXT NOT NULL,
	installation_id TEXT NOT NULL REFERENCES installations (id),
	kind            TEXT NOT NULL,
	generation      BIGINT NOT NULL,
	desired         TEXT NOT NULL CHECK (desired IN ('running', 'stopped')),
	revision_id     TEXT NOT NULL,
	idempotency_key TEXT NOT NULL,
	status          TEXT NOT NULL CHECK (status IN ('pending', 'running', 'blocked', 'succeeded', 'failed', 'superseded')),
	failure         TEXT NOT NULL DEFAULT '',
	attempts        BIGINT NOT NULL DEFAULT 0,
	created_at      BIGINT NOT NULL,
	updated_at      BIGINT NOT NULL,
	created_by      TEXT NOT NULL,
	UNIQUE (installation_id, generation)
);
-- An installation has one operation under way at most.
CREATE UNIQUE INDEX operations_open ON operations (installation_id) WHERE status IN ('pending', 'running', 'blocked');
CREATE INDEX operations_queue ON operations (updated_at, id) WHERE status IN ('pending', 'running', 'blocked');

-- A key counts per caller and path. The fingerprint is a hash of the request.
CREATE TABLE idempotency (
	caller       TEXT NOT NULL,
	path         TEXT NOT NULL,
	key          TEXT NOT NULL,
	fingerprint  TEXT NOT NULL,
	operation_id TEXT NOT NULL REFERENCES operations (id),
	created_at   BIGINT NOT NULL,
	PRIMARY KEY (caller, path, key)
);

CREATE TABLE units (
	installation_id TEXT NOT NULL REFERENCES installations (id),
	generation      BIGINT NOT NULL,
	component       TEXT NOT NULL,
	revision_id     TEXT NOT NULL,
	name            TEXT NOT NULL UNIQUE,
	resource_id     TEXT NOT NULL DEFAULT '',
	health          TEXT NOT NULL,
	secrets_missing BOOLEAN NOT NULL,
	restarts        BIGINT NOT NULL DEFAULT 0,
	created_at      BIGINT NOT NULL,
	started_at      BIGINT NOT NULL DEFAULT 0, -- 0 is never
	PRIMARY KEY (installation_id, generation, component)
);

CREATE TABLE pins (
	installation_id TEXT NOT NULL REFERENCES installations (id),
	subject         TEXT NOT NULL,
	name            TEXT NOT NULL,
	purpose         TEXT NOT NULL,
	repository_id   TEXT NOT NULL,
	digest          TEXT NOT NULL,
	revision        BIGINT NOT NULL,
	keep_until      BIGINT NOT NULL DEFAULT 0, -- 0 is no end
	PRIMARY KEY (installation_id, subject, name, purpose, repository_id)
);

ALTER TABLE ingress_slots ADD CONSTRAINT ingress_slots_installation_id_fkey
	FOREIGN KEY (installation_id) REFERENCES installations (id);

-- +goose Down
DROP TABLE pins;
DROP TABLE units;
DROP TABLE idempotency;
DROP TABLE operations;
DROP TABLE revisions;
ALTER TABLE ingress_slots DROP CONSTRAINT ingress_slots_installation_id_fkey;
DROP TABLE installations;
DROP TABLE enrollments;
DROP TABLE secret_grants;
DROP TABLE grants;
DROP TABLE settings;

CREATE TABLE installations (
	id                  TEXT PRIMARY KEY,
	project_id          TEXT NOT NULL,
	name                TEXT NOT NULL,
	desired             TEXT NOT NULL CHECK (desired IN ('running', 'stopped')),
	generation          BIGINT NOT NULL,
	resource_id         TEXT NOT NULL DEFAULT '',
	observed_generation BIGINT NOT NULL DEFAULT 0,
	observed_state      TEXT NOT NULL DEFAULT '',
	created_at          BIGINT NOT NULL,
	updated_at          BIGINT NOT NULL,
	UNIQUE (project_id, name),
	CHECK (observed_generation <= generation)
);

CREATE TABLE operations (
	id              TEXT PRIMARY KEY,
	installation_id TEXT NOT NULL REFERENCES installations (id),
	generation      BIGINT NOT NULL,
	desired         TEXT NOT NULL CHECK (desired IN ('running', 'stopped')),
	status          TEXT NOT NULL CHECK (status IN ('pending', 'succeeded', 'superseded')),
	attempts        BIGINT NOT NULL DEFAULT 0,
	created_at      BIGINT NOT NULL,
	updated_at      BIGINT NOT NULL,
	UNIQUE (installation_id, generation)
);

-- An installation has one operation under way at most.
CREATE UNIQUE INDEX operations_pending ON operations (installation_id) WHERE status = 'pending';
CREATE INDEX operations_queue ON operations (updated_at, id) WHERE status = 'pending';

CREATE TABLE idempotency (
	project_id   TEXT NOT NULL,
	key          TEXT NOT NULL,
	request      TEXT NOT NULL,
	operation_id TEXT NOT NULL REFERENCES operations (id),
	created_at   BIGINT NOT NULL,
	PRIMARY KEY (project_id, key)
);

ALTER TABLE ingress_slots ADD CONSTRAINT ingress_slots_installation_id_fkey
	FOREIGN KEY (installation_id) REFERENCES installations (id);
