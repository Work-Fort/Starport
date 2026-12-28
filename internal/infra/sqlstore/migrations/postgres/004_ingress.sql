-- SPDX-License-Identifier: Apache-2.0
-- 002 and 003 belong to work that goes on at the same time.
-- +goose Up

-- What operators approved. Nothing in it comes from a request. No two slots
-- share a route or an endpoint, so no installation can change another's.
CREATE TABLE ingress_slots (
	installation_id   TEXT NOT NULL REFERENCES installations (id),
	name              TEXT NOT NULL,
	project_id        TEXT NOT NULL,
	endpoint_source   TEXT NOT NULL,
	route_id          TEXT NOT NULL UNIQUE,
	endpoint_id       TEXT NOT NULL UNIQUE,
	host              TEXT NOT NULL,
	listener_scope    TEXT NOT NULL CHECK (listener_scope IN ('loopback', 'private')),
	listener_address  TEXT NOT NULL CHECK (listener_address <> ''),
	listener_protocol TEXT NOT NULL CHECK (listener_protocol = 'https'),
	listener_port     BIGINT NOT NULL,
	access_mode       TEXT NOT NULL CHECK (access_mode IN ('authenticated', 'open')),
	policy_ref        TEXT NOT NULL,
	required_role_id  TEXT NOT NULL,
	proxy_sources     TEXT NOT NULL, -- a JSON array
	updated_at        BIGINT NOT NULL,
	PRIMARY KEY (installation_id, name)
);

-- What a slot's endpoint may lead to, as far as Starport did it.
CREATE TABLE ingress_targets (
	installation_id TEXT NOT NULL,
	slot            TEXT NOT NULL,
	protocol        TEXT NOT NULL,
	host            TEXT NOT NULL,
	port            BIGINT NOT NULL,
	revision_id     TEXT NOT NULL,
	node            TEXT NOT NULL,
	workload_id     TEXT NOT NULL,
	endpoint_name   TEXT NOT NULL,
	intent          TEXT NOT NULL, -- JSON
	active          BIGINT NOT NULL CHECK (active IN (0, 1)),
	PRIMARY KEY (installation_id, slot, protocol, host, port),
	FOREIGN KEY (installation_id, slot) REFERENCES ingress_slots (installation_id, name)
);
CREATE UNIQUE INDEX ingress_targets_active ON ingress_targets (installation_id, slot) WHERE active = 1;

-- What was found.
CREATE TABLE ingress_bindings (
	installation_id       TEXT NOT NULL,
	slot                  TEXT NOT NULL,
	generation            BIGINT NOT NULL,
	intent                TEXT NOT NULL, -- JSON
	state                 TEXT NOT NULL CHECK (state IN ('pending', 'bound', 'mismatch', 'unavailable')),
	route_id              TEXT NOT NULL,
	endpoint_id           TEXT NOT NULL,
	host                  TEXT NOT NULL,
	revision_id           TEXT NOT NULL,
	verified              TEXT NOT NULL, -- JSON
	route_revision        BIGINT NOT NULL,
	endpoint_revision     BIGINT NOT NULL,
	verified_at           BIGINT NOT NULL,
	PRIMARY KEY (installation_id, slot),
	FOREIGN KEY (installation_id, slot) REFERENCES ingress_slots (installation_id, name),
	CHECK ((state = 'bound') = (revision_id <> ''))
);

-- Requests to change an endpoint that may still be carried out.
CREATE TABLE endpoint_writes (
	id              TEXT PRIMARY KEY,
	installation_id TEXT NOT NULL,
	slot            TEXT NOT NULL,
	generation      BIGINT NOT NULL,
	base_revision   BIGINT NOT NULL,
	created_at      BIGINT NOT NULL,
	FOREIGN KEY (installation_id, slot) REFERENCES ingress_slots (installation_id, name)
);
CREATE INDEX endpoint_writes_slot ON endpoint_writes (installation_id, slot, base_revision);

-- +goose Down
DROP TABLE endpoint_writes;
DROP TABLE ingress_bindings;
DROP TABLE ingress_targets;
DROP TABLE ingress_slots;
