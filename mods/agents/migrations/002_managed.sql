-- Local registrations have an independent lifetime across worker reconnects.
ALTER TABLE agents ADD COLUMN managed boolean NOT NULL DEFAULT false;
CREATE INDEX managed_claims ON agents (machine_id, person_id)
 WHERE managed AND (state IN ('starting','running','stopping') OR credential_id IS NOT NULL);
