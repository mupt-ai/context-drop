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

See [the walkthrough and test commands](../examples/README.md).
