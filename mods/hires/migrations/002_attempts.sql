ALTER TABLE hires
    ADD COLUMN attempts integer NOT NULL DEFAULT 0,
    ADD COLUMN lease_limit timestamptz;
