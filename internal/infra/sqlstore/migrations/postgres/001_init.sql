-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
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

-- +goose Down
DROP TABLE idempotency;
DROP TABLE operations;
DROP TABLE installations;
