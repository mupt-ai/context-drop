# Relay examples

Use a Go toolchain matching go.mod and Python 3. Run from the repository
root. The [fixture host](mockrelay/main.go) installs Go mods on the native
relay. All identities are fixed demo names available to anyone on loopback.
Use only synthetic inputs and a fresh host for this walkthrough.

In one terminal, set DATABASE_URL to a fresh disposable Postgres database, then start the fixture and leave it running.

```sh
go run ./examples/mockrelay -port 18787
```

In another terminal, build the native CLI and select the fixture.

```sh
export PATH="$PWD/bin:$PATH"
export CDROP_RELAY_URL=http://127.0.0.1:18787
go build -o bin/cdrop ./cmd/cdrop
CDROP_RELAY_TOKEN=bot cdrop mods --json
```

## PR bot

```sh
python3 examples/prbot/main.py
```

The [Python bot](prbot/main.py) calls only `cdrop call` with JSON. It sends
the same synthetic diff to agent:logic and agent:tests, runs each deterministic
reviewer under its own identity, matches replies by sender and parent ID and
posts a single combined review to pr/42 through mock.send.

## Issue triage

```sh
go run ./examples/triage
go run ./examples/triage "Relay stopped"
CDROP_RELAY_TOKEN=bot cdrop call mock.outbox --json '{}' --print-json
```

The [Go app](triage/main.go) uses only the public SDK and standard library.
It subscribes to mock.issue, publishes a synthetic issue and routes the
received text to agent:docs if it contains “docs” or agent:runtime otherwise.
The selected agent reads and replies through messages. The bot reads that
reply and sends its body to issue/17 through the mock extension.

Expect three outbox entries in order, one review with both notes and two
answers about method discovery and reproduction steps. The extension records
posts in memory and never contacts a provider. Stop the host with Ctrl-C.
Each run creates new messages and posts. These single-run demos assume an
uncluttered first inbox page and simulate the agents in the app process.

## Remote mod

The greeter runs in its own process. Build the three binaries from the repo root:

```sh
mkdir -p bin
(cd core && go build -o ../bin/context-drop-relay ./cmd/context-drop-relay)
go build -o bin/cdrop ./cmd/cdrop
go build -o bin/remote-mod ./examples/remote-mod
```

Start the development relay in one terminal:

```sh
RELAY_CLIENT_TOKEN=demo-client RELAY_PROVIDER_TOKEN=demo-provider \
  bin/context-drop-relay -port 18787
```

Start the provider in another terminal:

```sh
CDROP_RELAY_URL=http://127.0.0.1:18787 RELAY_PROVIDER_TOKEN=demo-provider \
  bin/remote-mod -greeting Hello
```

In a third terminal, discover and call it using the distinct client token:

```sh
export CDROP_RELAY_URL=http://127.0.0.1:18787 CDROP_RELAY_TOKEN=demo-client
bin/cdrop mods --json
bin/cdrop call greeter.greet --json '"Ada"' --print-json  # "Hello, Ada!"
```

Stop only the provider. `bin/cdrop mods --json` no longer lists `greeter.greet`
once the relay detects the disconnect. Restart the provider with `-greeting Hi`,
then make the same call to get `"Hi, Ada!"`. Restart again with `-greeting Hello`
to roll back. The relay stays up throughout. These tokens and the relay's default
sample policy are for loopback development only.

## Real mailbox integration

The fixture installs the native messages and storage mods. Only messages
can invoke storage.query. Mail survives restarts. The mock extension
outbox resets with the process.

Set CONTEXT_DROP_TEST_POSTGRES to a disposable Postgres server URL with
database creation privileges. Run both apps through the test harness.

```sh
go test -race -count=1 -v ./sdk ./e2e/sdk
```

TestAppsWithMessages checks all eight messages, their receipts and the
four reply chains through the typed messages API. It skips without the
test database. No live provider accounts are involved.
