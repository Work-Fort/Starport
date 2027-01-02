-- SPDX-License-Identifier: Apache-2.0
-- +goose Up

-- Who an operator lets a slot be reached by. Those from before are private.
ALTER TABLE ingress_slots ADD COLUMN visibility TEXT NOT NULL DEFAULT 'internal_private'
	CHECK (visibility IN ('internal_private', 'external_public'));

-- +goose Down
ALTER TABLE ingress_slots DROP COLUMN visibility;
