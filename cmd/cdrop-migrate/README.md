# Offline people import

Use one trusted legacy snapshot and one dedicated native database per
organization. Keep the destination offline and backed up. Use the exact
legacy organization ID for both export and import. The source ID determines
stable profile UUIDs. The native distribution uses the fixed namespace org.
Never reuse the same target database for another organization.

With psql configured for an offline copy of the legacy database, export
the directory. Treat the result as private data.

    umask 077
    psql -XAt -v ON_ERROR_STOP=1 -v org=fixture -f cmd/cdrop-migrate/export.sql > people.json

Point the importer at the target server's local Postgres socket, port 5432.
Run the read-only preflight first. Check the membership count and the owner
address. Use --apply only when ready to import.

    bin/cdrop-migrate --manifest people.json --org fixture --socket /var/run/postgresql --database cdrop
    bin/cdrop-migrate --manifest people.json --org fixture --socket /var/run/postgresql --database cdrop --apply

The importer rejects unknown domains, invalid or duplicate profiles, files
over 8 MiB and conflicting IDs or email addresses. Schema creation can
commit independently. Profile insertion and import markers commit together.
Reapplying identical data before cutover is safe. Later profile edits can
produce conflicts. Restore the backup to roll back.

OAuth sign-in can link imported identities by verified email under the
server's normal admission rules. Check OWNER_EMAIL before starting.
No role, credential, membership policy, agent, hire, conversation, file or
provider installation is transferred. Keep the old deployment and data
available until you have accounted for those separately.
