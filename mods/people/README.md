# People

People stores human profiles in the current organization's Postgres schema.
A profile has a generated UUID, display name, optional email and avatar URL,
and creation and update timestamps. A profile carries no login or access grant.

## Run locally

Set `DATABASE_URL` to a development Postgres database where the role can create
schemas. From the root of the repository, run these commands in one shell.

```sh
make build
export CDROP_RELAY_TOKEN="$(openssl rand -hex 32)"
export CDROP_RELAY_URL=http://127.0.0.1:18787
bin/modkit-demo -postgres -namespace demo -port 18787 &
demo=$!
curl -fsS --retry 10 --retry-connrefused --retry-delay 1 "$CDROP_RELAY_URL/health"

bin/cdrop people create --help
person=$(bin/cdrop people create "Ada" --email ada@example.org --print-json)
id=$(printf '%s' "$person" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
bin/cdrop people get "$id"
bin/cdrop people update "$id" --name "Ada Lovelace" --email=
bin/cdrop people list --limit 10
bin/cdrop people delete "$id"

kill "$demo"
wait "$demo"
unset CDROP_RELAY_TOKEN CDROP_RELAY_URL
```

The development token grants all directory operations. Use a fresh namespace
for an empty directory. Restarting the host with the same namespace and database
reuses its records. The example deletes only the profile it creates.

## Methods

| Method | Input and result |
| --- | --- |
| `people.create` | Requires `name`. Accepts `email` and `avatar_url`. Returns the new person. |
| `people.get` | Takes `id` and returns the matching person. |
| `people.list` | Returns up to 50 people by default, ordered by UUID. Use `--limit` from 1 to 100 and `--after LAST_ID` for the next page. |
| `people.update` | Takes `id` and at least one changed field. Omitted fields are preserved. Use an empty string to clear email or avatar. Returns the updated person. |
| `people.delete` | Takes `id`, permanently deletes the profile and returns it. |

Names are trimmed and limited to 256 bytes. Email is trimmed, lowercased and
unique per organization when present. Avatar URLs accept HTTP and HTTPS. The
mod stores the URL without fetching it. Duplicate email returns `conflict`.
An unknown UUID returns `not_found`. Invalid values return `invalid_input`.

## Composition

The [host](../../cmd/modkit-demo/main.go) installs the [embedded migration](migrations/001_people.sql)
and [named statements](queries.go) with storage. Append new migrations to
`Migrations()` in order. Storage scopes each statement by the authenticated
namespace and verified invoking mod. The only permission people requests is
`storage.query`. Memory-only storage lacks this method, so the demo installs
people only with `-postgres`.

Import [the client](api/client.go) as `people`. Declare `people.Name` in
`Requires` and `people.GetMethod` in `Permissions`. The host policy also
needs to allow the resulting nested storage call.

```go
import people "contextdrop.dev/context-drop/mods/people/api"

// Inside a handler
person, err := people.Get(ctx, id)
```

## Verify

Run `go test ./mods/people` for input validation. Set
`CONTEXT_DROP_TEST_POSTGRES` to a disposable test server URL with database
creation privileges and run `go test -count=1 -v ./e2e/mods/people` for the
[real CLI suite](../../e2e/mods/people/people_test.go). It creates and drops
a private test database.
