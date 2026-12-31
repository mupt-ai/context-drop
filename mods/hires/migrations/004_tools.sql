-- Existing turns start without authority. A new grant is never retroactive.
ALTER TABLE hires ADD COLUMN tools jsonb NOT NULL DEFAULT '[]',
    ADD COLUMN tool_epoch bigint NOT NULL DEFAULT 0,
    ADD COLUMN delegate_epoch bigint NOT NULL DEFAULT 0,
    ADD COLUMN delegate_memory text NOT NULL DEFAULT '',
    ADD COLUMN delegate_revision bigint NOT NULL DEFAULT 0;
ALTER TABLE turns ADD COLUMN tool_epoch bigint NOT NULL DEFAULT 0,
    ADD COLUMN delegate_epoch bigint NOT NULL DEFAULT 0,
    ADD COLUMN guidance text NOT NULL DEFAULT '',
    ADD COLUMN steers integer NOT NULL DEFAULT 0,
    ADD COLUMN steps jsonb NOT NULL DEFAULT '[]';
