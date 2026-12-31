# Mod definitions

A mod has a name, an optional description and one or more methods or events.
The [TypeScript example](hello.example.ts) and [Go example](definition_test.go)
produce the same [public JSON](testdata/hello.json). Describing a definition
doesn't call its handlers.

## TypeScript

```ts
import { defineMod, event, method, z } from "./mod.ts"

export default defineMod({
  name: "hello",
  methods: {
    greet: method({
      input: z.strictObject({ name: z.string() }),
      output: z.string(),
      run(_ctx, { name }) {
        return "Hello, " + name
      },
    }),
  },
  events: { greeted: event(z.string()) },
})
```

`method` infers the handler's types from Zod, parses defaults and checks the
return value. Use strict objects to reject unexpected fields. `event` describes
the published value. Declaring an event never emits it.

## Go

```go
type Greeting struct {
    Name string `json:"name"`
}

hello, err := modkit.Define(modkit.Definition{
    Name: "hello",
    Methods: map[string]modkit.Method{
        "greet": modkit.Handle("", func(_ modkit.Context, in Greeting) (string, error) {
            return "Hello, " + in.Name, nil
        }),
    },
    Events: map[string]modkit.Event{"greeted": modkit.Emits[string]()},
})
```

Import `contextdrop.dev/context-drop/modkit`. `Handle` infers JSON Schema from
the function signature, including JSON field names. Check the error from
`Define`. The Go adapter encodes and decodes JSON. The host must enforce the
schemas at the invocation boundary, including required fields.

## Contract

- Mod names use up to 40 lowercase ASCII letters, digits and hyphens, starting
  with a letter. Local export names start with an ASCII letter and may also
  contain digits, underscores and hyphens.
- Methods and events share a namespace. The fully qualified name, such as
  `hello.greet`, fits in 128 bytes. Authors supply only the local name.
- Methods describe both input and output. Events describe only input. Use
  inline JSON schemas up to 16 KiB and 24 levels deep, without references.
- Serialize definitions with `JSON.stringify` or `json.Marshal`. Handlers stay
  local. The host supplies caller identity, mod identity, cancellation, nested
  calls and event publication. Storage is a separate capability.

This step covers authoring. There is no installer or host for these definitions
yet. Existing deployed mods continue using `@contextdrop/mod`.

From the repository root, run the following to inspect and test the example.

```sh
deno eval --lock=modkit/deno.lock --frozen 'import hello from "./modkit/hello.example.ts"; console.log(JSON.stringify(hello, null, 2))'
make test-modkit
go test -race ./modkit
```
