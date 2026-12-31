-- Only the offline importer may associate a verified legacy email with an ID.
CREATE TABLE imported (
    id uuid PRIMARY KEY REFERENCES people(id) ON DELETE CASCADE ON UPDATE CASCADE,
    email text NOT NULL
);
