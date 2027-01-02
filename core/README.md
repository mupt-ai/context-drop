# Core relay

This directory is a standalone Go module. Copy it anywhere and run the following
commands from inside it. The only nonstandard dependencies are a WebSocket
library and a JSON Schema validator.

```sh
go test -race ./...
go build ./cmd/context-drop-relay
go build ./cmd/cdrop
RELAY_CLIENT_TOKEN="$(openssl rand -hex 32)"
RELAY_PROVIDER_TOKEN="$(openssl rand -hex 32)"
export RELAY_CLIENT_TOKEN RELAY_PROVIDER_TOKEN
./context-drop-relay
```

Both binaries build from this directory alone. The standalone `cdrop` CLI uses HTTP for discovery and invocation. It has no login, daemon or harness integration. In another terminal with the same client token, run:

```sh
export CDROP_RELAY_URL=http://127.0.0.1:8080
export CDROP_RELAY_TOKEN="$RELAY_CLIENT_TOKEN"
./cdrop mods --json
# After a provider registers echo as shown below:
./cdrop call echo --json '"hello"'
```

The example executable listens on loopback port 8080 by default. Use `-port` to select a different port. It starts empty.
With neither variable set, only health is available. With both set, one
development client can call any method registered by one provider in a single
namespace. Use distinct tokens. This sample policy belongs to the executable.

The current product server still runs separately. The relay has no database,
product routes, provider integrations, runtime for uploaded code, or distributed
state. Restarting clears every registration and subscription. A distribution
chooses what to load and owns persistence and retry semantics.

## Embed

`core.New(core.Config{Authenticate: authenticate, Authorize: authorize})`
returns an `http.Handler`. Serve it over TLS in a deployment. Call `Close`
when shutting down the host, including when using an existing HTTP server.
Alternatively `Run(ctx, addr)` manages a plain HTTP listener.

- `Authenticate(ctx, token)` verifies a bearer credential on every HTTP request
  and WebSocket upgrade. Return an `Identity` with a nonempty namespace and ID.
  Set `Provider` only for an identity trusted to handle requests. To revoke it,
  invalidate the token in the host and call `Disconnect(namespace, id)`.
- `Authorize(ctx, subject, access)` must allow the original caller **and** each
  intermediate provider individually. Check the subject's grants for
  `access.Action`, `access.Name` and the selected `access.Owner`. Missing hooks
  deny access. The runtime binds the namespace, caller and path. Inputs cannot
  override them. Host hooks must be concurrent, quick and cancellation-aware.
- `Connection(id, identity, open)` optionally observes socket opens and closes.
  A reconnect gets a fresh ID. Re-register and resubscribe after reconnecting.
- `Register(owner, method, handler)` installs a trusted Go handler or, with a
  nil handler, declares an event. Keep the returned removal function. Registrations
  are unique by namespace and name. An old removal function cannot delete a
  replacement. In-process code shares the host's privileges. Run untrusted code
  in a separate sandbox.

```go
remove, err := relay.Register(
    core.Identity{Namespace: "demo", ID: "example"},
    core.Method{
        Name: "echo",
        Input: json.RawMessage(`{"type":"string"}`),
        Output: json.RawMessage(`{"type":"string"}`),
    },
    func(call *core.Call, input json.RawMessage) (json.RawMessage, error) {
        return input, nil
    },
)
if err != nil { return err }
defer remove()
```

Use `call.Context()` for cancellation, `call.Access()` for provenance and
`call.Invoke` or `call.Publish` for nested work. A handler can return a
`*core.Error` with a public code and message. Other errors and panics are
redacted. Transport errors, cancellation and disconnects give no guarantee
about side effects already performed. There is no automatic replay.

## Wire protocol

Use `Authorization: Bearer <token>`. HTTP and WebSocket callers share the same
registry, policy, validators and dispatcher. Names start with an ASCII letter
and may contain letters, numbers, dots, underscores, colons and hyphens.

| Route | Result |
| --- | --- |
| `GET /health` | 204 while running |
| `GET /discover` | Authorized methods and subscribable events with their schemas |
| `POST /invoke` | A JSON result for a request such as `{"name":"echo","input":"hello"}` |
| `GET /ws` | WebSocket upgrade, followed by `{"op":"connected","id":"…"}` |

Each WebSocket text frame contains one JSON object. Use a unique nonempty
string `id` per outstanding request, up to 128 bytes. Await registration
before calling a method. Replies can arrive out of order. Malformed frames
and duplicate outstanding request IDs close the connection.

A provider registers a method with this frame.

```json
{"op":"register","id":"r","method":{"name":"echo","input":{"type":"string"},"output":{"type":"string"}}}
```

A client can now send the following frames, one at a time.

```json
{"op":"discover","id":"d"}
{"op":"invoke","id":"q","name":"echo","input":"hello"}
```

The provider receives `op: "invoke"` with a new opaque ID, name, input and
server-authored `access`. It replies on the same socket with the **new** ID.

```json
{"op":"result","id":"<forwarded-id>","result":"hello"}
```

The client gets `{"op":"result","id":"q","result":"hello"}`. Errors use
`"error":{"code":"…","message":"…"}` in place of the result. To call another
method during the request, the provider sends an invocation with its own fresh
ID and `"parent":"<forwarded-id>"`. Only that socket can use that live parent.
Provider identities cannot start independent invocations. Use a separately
authorized client identity for background work.

- `cancel` uses the outstanding request ID. Cancellation propagates to the
  provider and descendants. Late or unrelated replies are ignored.
- `unregister` takes a name and removes the registering socket's own method.
  Disconnect also removes its registrations.
- Register an event with `"event":true`, an input schema and no output schema.
  Clients `subscribe`, `unsubscribe` or `publish` by name. A publication includes
  `input`. Subscribers receive an `event` frame with name, input and access.
  Delivery rechecks subscription policy and has no persistence or replay.
  Replacing an event clears its subscriptions.

## Bounds

`Config.Limits` sets caps. Defaults are 1,024 sockets, 1,024 registrations,
256 concurrent requests per invocation depth, 256 Go handlers per invocation depth, 32 inbound
and 32 forwarded calls per socket, 128 subscriptions per socket, 64 queued
frames, depth 8, 1 MiB per frame, a 30-second request deadline and a 30-second
heartbeat. A slow reader with a full queue is disconnected. Handler slots stay
occupied until the handler returns, even if its caller times out. Schemas are
self-contained, at most 16 KiB each and 24 levels deep, without references.

Run `go test -race -run 'TestRemote|TestHTTPToWebSocket|TestEvents' -v` for
complete client and provider examples using actual sockets.

## Native registration

`RegisterBatch` takes local bindings and publishes them in one registry update.
It returns one removal function per binding in input order. `Listen` attaches
a local consumer to a particular event registration and returns a removal
function. Local delivery is synchronous. It preserves the original caller,
the publication path, the request deadline and depth limit. A callback can
use `call.WithCancel()` to cancel its own subtree without changing its identity.
