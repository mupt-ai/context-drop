# Go relay SDK

Import `contextdrop.dev/context-drop/sdk`. Work from the root Go module.
Until core has a published version, an external module also needs a
`replace contextdrop.dev/context-drop/core => /path/to/context-drop/core`
directive pointing to the matching checkout.

Create one client per bearer identity. Reuse it across goroutines. The base
URL accepts HTTPS or HTTP with a loopback IP and an optional path prefix.
The SDK sends the bearer in the authorization header and refuses redirects.

## Discover and call

Given a context and a relay that exposes the counter mod, this function
looks up its schemas and invokes it once.

```go
import (
    "context"
    "fmt"

    "contextdrop.dev/context-drop/sdk"
)

func increment(ctx context.Context, endpoint, token string) (int64, error) {
    c, err := sdk.New(endpoint, token)
    if err != nil {
        return 0, err
    }
    m, err := c.Schema(ctx, "counter.increment")
    if err != nil {
        return 0, err
    }
    fmt.Printf("%s takes %s and returns %s\n", m.Name, m.Input, m.Output)
    return sdk.Call[int64](ctx, c, m.Name, struct{}{})
}
```

- `c.Discover(ctx)` reads the caller's entire visible catalog. Each method
  carries raw JSON Schema in Input and Output. Events have Event set and
  only an input schema. Schema performs fresh discovery by qualified name.
- `c.Invoke(ctx, name, input)` returns raw JSON. Inputs use Go JSON encoding.
  Use `json.RawMessage` for pre-encoded JSON and `struct{}{}` for an empty
  object. The relay checks schemas and permissions on dispatch.
- `c.Invoker(ctx)` works with public modkit clients. For example, import
  `people "contextdrop.dev/context-drop/mods/people/api"` and call
  `people.Get(c.Invoker(ctx), id)` on a [people host](../mods/people/README.md).
- Use `var failure *sdk.Error` and `errors.As(err, &failure)` to inspect
  relay codes such as `denied` and `invalid_input`. Transport failures,
  unexpected HTTP responses and decoding errors can also occur. HTTP calls
  and WebSocket setup have a 35 second ceiling and respect earlier context
  deadlines. Responses and incoming frames are capped at 4 MiB. A lost
  response can follow a committed write. The SDK does no application retries.

## WebSocket events

Subscribe before triggering a publication. On the counter demo, use
the following inside a function returning error with a deadline on ctx.

```go
sub, err := c.Subscribe(ctx, "counter.incremented")
if err != nil {
    return err
}
defer sub.Close()
if _, err := c.Invoke(ctx, "counter.increment", struct{}{}); err != nil {
    return err
}
event, err := sub.Next(ctx)
if err != nil {
    return err
}
fmt.Println(event.Name, string(event.Input), event.Access.Caller.ID)
return nil
```

Subscribe waits for acknowledgment and owns one socket per subscription.
Its setup context may expire afterward. Canceling Next stops that wait.
Close releases the connection. Queued events remain readable before the
terminal error. Falling behind the 64-event buffer terminates the stream.
Events are transient and have no automatic replay or reconnect.

`c.Publish(ctx, name, input)` opens a short-lived socket and waits for the
relay's acknowledgment. Publication requires separate permission. The
counter demo permits only the mod to publish its own event. See the
[issue triage app](../examples/triage/main.go) for direct publication.

## Run an independent provider

Use a client with a **provider** bearer, not an ordinary CLI or session token.
`c.ServeProvider(ctx, sdk.ProviderOptions{}, exports...)` registers each `sdk.Export` on one WebSocket
and then serves calls until canceled or disconnected. Each export describes a
method and its wire schemas (`sdk.Method`) and supplies a handler; event
exports have `Event: true` and no handler. The relay still validates schemas
and authorizes every operation. `call.Access()` exposes server-supplied caller
and routing identity. Pass `call` directly to typed mod clients for nested
calls, or use `call.Invoke` and `call.Publish`. Use `call.Context()` for
cancellation; handlers run concurrently and should stop promptly.

The relay host must provision a distinct, namespace-scoped provider identity
and grant its registrations and nested calls explicitly. Reserve native mod
IDs for their native providers. The native product server does not currently
issue remote-provider credentials; the walkthrough uses the standalone relay.

If the relay has a custom frame size limit, set `ProviderOptions.MaxFrameBytes`
to match it. Oversized child requests and handler responses fail that call
with `frame_too_large` without dropping the provider socket.

Registration is per export, not atomic. Closing the connection removes its
registrations; an invocation interrupted by a disconnect may have had side
effects. The SDK neither replays invocations nor reconnects automatically.
Use a process supervisor or call `ServeProvider` again with backoff. For
replacements, stop the old provider and wait for its registrations to disappear
before starting the new process. There is a gap in availability for those
methods. Other providers and the relay don't need to restart.

Remote providers register methods and events only. This does not install native
`modkit.Definition` values, storage migrations, or HTTP routes such as `/console/`,
and does not upload or host user code.

See [the remote provider walkthrough](../examples/README.md#remote-mod) and
[`examples/remote-mod/main.go`](../examples/remote-mod/main.go).
