# Two synthetic relay apps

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
