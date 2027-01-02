-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- The feed of security advisories of each catalog: where it was read, its ETag, and when it
-- last said that this is all.
CREATE TABLE advisory_feeds (
	source     TEXT   NOT NULL PRIMARY KEY,
	url        TEXT   NOT NULL,
	etag       TEXT   NOT NULL,
	checked_at BIGINT NOT NULL
);
-- The newest version of each advisory, as JSON.
CREATE TABLE advisories (
	source      TEXT   NOT NULL,
	entry_kind  TEXT   NOT NULL,
	entry_id    TEXT   NOT NULL,
	advisory_id TEXT   NOT NULL,
	version     BIGINT NOT NULL,
	document    TEXT   NOT NULL,
	PRIMARY KEY (source, entry_kind, entry_id, advisory_id)
);
-- What operators were warned about: each advisory once for an installation.
CREATE TABLE advisory_alerts (
	source          TEXT   NOT NULL,
	entry_kind      TEXT   NOT NULL,
	entry_id        TEXT   NOT NULL,
	advisory_id     TEXT   NOT NULL,
	installation_id TEXT   NOT NULL REFERENCES installations (id),
	created_at      BIGINT NOT NULL,
	PRIMARY KEY (source, entry_kind, entry_id, advisory_id, installation_id)
);

-- +goose Down
DROP TABLE advisory_alerts;
DROP TABLE advisories;
DROP TABLE advisory_feeds;
