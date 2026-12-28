-- SPDX-License-Identifier: Apache-2.0
-- +goose Up

-- The certificate that Pylon must expect of the app behind a slot.
ALTER TABLE ingress_slots ADD COLUMN upstream_tls_server_name TEXT NOT NULL DEFAULT '';
ALTER TABLE ingress_slots ADD COLUMN upstream_tls_ca_source TEXT NOT NULL DEFAULT '';
ALTER TABLE ingress_slots ADD COLUMN upstream_tls_issuer_profile TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX ingress_slots_server_name ON ingress_slots (upstream_tls_server_name) WHERE upstream_tls_server_name <> '';

-- Who may have certificates: the VM of one front, of one generation. Nothing in it is
-- secret: of the token there is only a hash, and the key never leaves the node.
CREATE TABLE upstream_tls_enrollments (
	id              TEXT PRIMARY KEY,
	principal_id    TEXT NOT NULL UNIQUE,
	installation_id TEXT NOT NULL REFERENCES installations (id),
	slot            TEXT NOT NULL,
	generation      BIGINT NOT NULL,
	component       TEXT NOT NULL,
	node_id         TEXT NOT NULL,
	workload_id     TEXT NOT NULL,
	drive_id        TEXT NOT NULL,
	dns_server_name TEXT NOT NULL,
	issuer_profile  TEXT NOT NULL,
	status          TEXT NOT NULL CHECK (status IN ('pending', 'issued', 'retired', 'unknown_outcome')),
	token_hash      TEXT NOT NULL,
	token_used      BIGINT NOT NULL CHECK (token_used IN (0, 1)),
	cert_serial     TEXT NOT NULL, -- of the present certificate
	created_at      BIGINT NOT NULL,
	retired_at      BIGINT NOT NULL,
	discarded       BIGINT NOT NULL CHECK (discarded IN (0, 1)),
	UNIQUE (installation_id, slot, generation)
);
-- No two enrollments ever have a drive in common.
CREATE UNIQUE INDEX upstream_tls_drives ON upstream_tls_enrollments (drive_id) WHERE drive_id <> '';

-- Each time the CA was asked. A serial is only ever replaced once, and '' stands for the
-- first certificate.
CREATE TABLE upstream_tls_issues (
	issuer_operation_id TEXT PRIMARY KEY,
	enrollment_id       TEXT NOT NULL REFERENCES upstream_tls_enrollments (id),
	replaces_serial     TEXT NOT NULL,
	csr_fingerprint     TEXT NOT NULL,
	csr_pem             TEXT NOT NULL,
	status              TEXT NOT NULL CHECK (status IN ('issued', 'unknown_outcome')),
	certificate_pem     TEXT NOT NULL,
	ca_pem              TEXT NOT NULL,
	cert_serial         TEXT NOT NULL,
	cert_sha256         TEXT NOT NULL,
	not_before          BIGINT NOT NULL,
	not_after           BIGINT NOT NULL,
	started_at          BIGINT NOT NULL,
	UNIQUE (enrollment_id, replaces_serial),
	CHECK ((status = 'issued') = (cert_serial <> ''))
);

-- +goose Down
DROP TABLE upstream_tls_issues;
DROP TABLE upstream_tls_enrollments;
DROP INDEX ingress_slots_server_name;
ALTER TABLE ingress_slots DROP COLUMN upstream_tls_issuer_profile;
ALTER TABLE ingress_slots DROP COLUMN upstream_tls_ca_source;
ALTER TABLE ingress_slots DROP COLUMN upstream_tls_server_name;
