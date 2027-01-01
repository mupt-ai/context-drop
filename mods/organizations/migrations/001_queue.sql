-- A reservation is the job. Terminal rows retain ownership but not email.
CREATE TABLE reservations (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    slug text UNIQUE NOT NULL,
    url text NOT NULL,
    owner_id text NOT NULL,
    owner_email text,
    status text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued','provisioning','ready','failed')),
    attempt integer NOT NULL DEFAULT 0 CHECK (attempt BETWEEN 0 AND 5),
    due timestamptz DEFAULT now(),
    CHECK ((status IN ('queued','provisioning')) = (due IS NOT NULL)),
    CHECK ((due IS NULL) = (owner_email IS NULL))
);
CREATE INDEX by_owner ON reservations(owner_id);
CREATE INDEX pending ON reservations(due, id) WHERE due IS NOT NULL;

-- Serialize admissions, not workers. Updating one row also forces a stale
-- repeatable-read transaction to abort rather than bypass either quota.
CREATE TABLE admission (singleton boolean PRIMARY KEY CHECK (singleton), generation bigint NOT NULL);
INSERT INTO admission VALUES (true, 0);

CREATE FUNCTION reserve(request jsonb) RETURNS SETOF jsonb LANGUAGE plpgsql AS $$
BEGIN
    UPDATE admission SET generation = generation + 1;
    IF NOT EXISTS (SELECT FROM reservations WHERE slug = request->>'slug')
       AND (SELECT count(*) FROM reservations WHERE owner_id = request->>'owner') < 3
       AND (SELECT count(*) FROM reservations WHERE due IS NOT NULL) < 100 THEN
        INSERT INTO reservations (slug, url, owner_id, owner_email)
        VALUES (request->>'slug', request->>'url', request->>'owner', request->>'email');
    END IF;
    RETURN QUERY SELECT jsonb_build_object('slug',slug,'url',url,'status',status)
        FROM reservations WHERE slug = request->>'slug' AND owner_id = request->>'owner';
END;
$$;
