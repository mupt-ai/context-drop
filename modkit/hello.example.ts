import { defineMod, event, method, z } from "./mod.ts"

export default defineMod({
  name: "hello",
  description: "A greeting",
  methods: {
    greet: method({
      description: "Greet someone by name",
      input: z.strictObject({ name: z.string() }),
      output: z.string(),
      run(_ctx, { name }) {
        return "Hello, " + name
      },
    }),
  },
  events: { greeted: event(z.string()) },
})
