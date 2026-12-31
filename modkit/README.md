# Native Go mods

A mod is a Go definition. The host installs trusted definitions into one relay
namespace. Core routes every call, including calls between handlers in the same
binary. No mod imports another mod to execute it.

## Try it with two real mods

[Counter](../mods/counter/counter.go) calls [storage](../mods/storage/storage.go)
through the relay. The [demo](../cmd/modkit-demo/main.go) runs entirely on
loopback with a single development token. From the repository root, build the
two binaries and run them in the same shell.

```sh
go build -o bin/ ./cmd/cdrop ./cmd/modkit-demo
export CDROP_RELAY_TOKEN="$(openssl rand -hex 32)"
export CDROP_RELAY_URL=http://127.0.0.1:18787
bin/modkit-demo -port 18787 &
demo=$!
curl -fsS --retry 10 --retry-connrefused --retry-delay 1 "$CDROP_RELAY_URL/health"
bin/cdrop mods --json
bin/cdrop counter increment --help
bin/cdrop counter increment   # 1
bin/cdrop counter increment   # 2
kill "$demo"
wait "$demo"
unset CDROP_RELAY_TOKEN CDROP_RELAY_URL
```

The counter is shared by the callers of that mod in the namespace. Each storage
record is scoped by verified invoking provider and namespace. An empty revision
means absent. Stored JSON null has a revision. Compare-and-swap retries avoid
lost increments. This example has no durability, expiration or quotas. Restarting
the demo resets its state. For persistent counters, set `DATABASE_URL` to a
development database and start `bin/modkit-demo -postgres -port 18787`.
Postgres mode also installs the [people directory](../mods/people/README.md).
The [storage guide](../mods/storage/README.md) covers migration ownership,
named SQL statements and atomic batches.

Setting `CDROP_RELAY_URL` selects relay discovery and calls for `cdrop mods` and
the generic mod command. Use `cdrop call MOD.METHOD` to avoid command-name
collisions. Object inputs accept the usual schema flags. Use `--json VALUE`
for other input shapes and `--print-json` for raw output. The CLI uses a separate
`CDROP_RELAY_TOKEN` and accepts HTTPS or an HTTP loopback IP. For existing org commands, use
[the legacy CLI](../legacy/README.md).

## Define

```go
type Greeting struct {
    Name string `json:"name"`
}

func Hello() modkit.Definition {
    return modkit.Definition{
        Name: "hello", Version: "1.0.0",
        Methods: map[string]modkit.Method{
            "greet": modkit.Handle("Greet someone", func(ctx modkit.Context, in Greeting) (string, error) {
                return "Hello, " + in.Name, nil
            }),
        },
        Events: map[string]modkit.Event{"greeted": modkit.Emits[string]()},
    }
}
```

Import `contextdrop.dev/context-drop/modkit`. `Handle` infers input and output
schemas from Go types and JSON field tags. Use `json.RawMessage` for an
arbitrary encoded JSON value. Core checks input and output on dispatch.
`Define` validates a definition explicitly. Installation also validates it.

Names start with a lowercase letter and contain up to 40 lowercase ASCII
letters, digits and hyphens. Methods and events share a local namespace.
An export starts with an ASCII letter and may also include digits, underscores
and hyphens. The fully qualified name, such as `hello.greet`, fits in 128 bytes.
The relay accepts inline JSON schemas up to 16 KiB and 24 levels deep.

## Assemble

```go
func serve(ctx context.Context, cfg core.Config) (err error) {
    relay := core.New(cfg)
    defer relay.Close()
    host := modkit.NewHost(relay, "demo")
    defer func() { err = errors.Join(err, host.Close()) }()
    if err := host.Install(counter.Mod(), storage.Mod(), Hello()); err != nil {
        return err
    }
    return relay.Run(ctx, "127.0.0.1:18787")
}
```

The containing process supplies authentication and authorization through
[core.Config](../core/README.md). Missing hooks deny external access. Use one
host per namespace and reserve installed mod IDs for their native providers.
Never issue remote provider credentials with those IDs. Native handlers have
the privileges of the process. Only compile and install trusted Go code.

The root Go module uses a local replacement for the standalone `core/` module.
Build from this checkout. An external Go module needs a matching replacement
until core has a published version.

## Compose

Import another mod through `mods/<name>/api`. The implementation package
owns the handlers and migrations. The public package owns wire types,
qualified method names and typed functions. Applications and tests that
assemble a host can import implementations to install them.
[The dependency test](imports_test.go) checks transitive imports for production
mods and ensures each API stays independent of its own implementation.

```go
import (
    "contextdrop.dev/context-drop/modkit"
    people "contextdrop.dev/context-drop/mods/people/api"
)

func lookup(ctx modkit.Context, in people.ByID) (people.Person, error) {
    return people.Get(ctx, in.ID)
}

func Mod() modkit.Definition {
    return modkit.Definition{
        Name: "directory-reader",
        Requires: map[string]string{people.Name: "1.0.0"},
        Permissions: []string{people.GetMethod},
        Methods: map[string]modkit.Method{
            "lookup": modkit.Handle("Read a profile", lookup),
        },
    }
}
```

A typed client takes a `modkit.Invoker`, the single `Invoke` method already
provided by `modkit.Context`. Pass the handler's context through unchanged.
The call follows the same relay path as a raw invocation, including the
directory's own call to storage. The host must allow the full chain.

See the public clients for [people](../mods/people/api/client.go),
[storage](../mods/storage/api/client.go) and [counter](../mods/counter/api/client.go).

- `Requires` maps a mod to `"*"` or an inclusive minimum semantic version such
  as `"1.0.0"`. Name dependencies explicitly. Versions omit the leading v.
- `Permissions` lists the exact methods this mod may call. Dependency presence
  alone grants nothing. The host checks direct calls against this declaration.
  Core also checks the configured policy for the original caller and every
  intermediary. For dynamic methods use `modkit.Invoke[Result]` or `ctx.Invoke`.
- `ctx.Caller()` is the original principal. `ctx.Invoker()` is the immediate
  provider, or the original caller on direct requests. `ctx.Self()` is the
  installed mod. All three come from the relay. Use `ctx.Logger()` for scoped
  logs and honor `ctx.Done()`.
- `ctx.Publish("greeted", payload)` publishes the mod's own declared event.
  Payloads are encoded JSON. `Subscriptions` maps a qualified topic to
  `modkit.On(func(ctx modkit.Context, value T) error { ... })`. Subscription
  policy is checked on installation and delivery. Local listeners run
  synchronously within the publisher's deadline and provenance. Delivery is
  transient. Listener failures can occur after other recipients have received
  the event. Callers must decide whether publication is best effort.
- `host.List()` returns detached manifests in startup order. `/discover` on
  the relay returns callable schemas and events filtered for the requester.

## Lifecycle

`Install` accepts a batch in any order. It checks names, versions, dependencies,
cycles, permissions and subscriptions before starting providers in dependency
order. `Start` receives a lifetime context and must return after initialization.
Registrations are committed together. Handlers become active once all
subscriptions succeed. Failure removes the batch and runs cleanup in reverse
order, including `Stop` on a partially started mod. Hooks should handle partial
initialization and clean up their own side effects.

`Uninstall(name)` refuses to remove a dependency that is still needed. It
cancels the mod, unregisters its methods and listeners, waits for handlers and
then runs `Stop`. `Close` unloads in reverse startup order. Close the host when
shutting down the distribution. Keep lifecycle calls outside handlers and
hooks. Go handlers must cooperate with cancellation for draining to finish.

## Verify

```sh
make test-modkit
make e2e-native
(cd core && go test -race ./...)
```

See the [storage E2E suite](../e2e/mods/storage/README.md) for Postgres setup.

### Server entry points

Serve the Host as the HTTP handler for one namespace to enable public routes.
A Route with Path /callback on the auth mod handles exactly /auth/callback
for its declared HTTP method. The host caps bodies at 1 MiB. Verify the
protocol (OAuth state or webhook signature) inside the handler. Headers and
request fields never select the caller. The policy sees action http and
the provider identity. Methods reached through the handler still require
declared permissions and policy approval.

Trusted server assembly may use Host.Service with a fixed installed mod name
to start work as that provider, for example to look up a credential. Do not
expose this function as an RPC or accept a mod name from the network.
The policy must explicitly allow action service. Both paths participate in
timeouts, lifecycle cancellation and draining.

Run `go test ./modkit -run '^$' -bench Dispatch -benchmem` from the root
to compare direct Go, one and two mod calls, and loopback WebSocket.
Set CONTEXT_DROP_TEST_POSTGRES to an isolated test database to include
a storage.get miss. The service benchmarks include root context creation.
