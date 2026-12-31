import { mod, z, type InputSchema } from "@contextdrop/mod"

const flags = z.object({ sample: z.array(z.number()).describe("Measurements to summarize") })

// Advertise the flags to callers and give run a sorted, nonempty sample.
const input: InputSchema<number[]> = {
  toJSON: () => flags.toJSON(),
  parse(value) {
    const { sample } = flags.parse(value)
    if (!sample.length) throw new Error("provide at least one measurement")
    return sample.sort((a, b) => a - b)
  },
}

export default mod({
  name: "median",
  description: "Find the median measurement",
  input,
  run(sample) {
    const mid = Math.floor(sample.length / 2)
    return sample.length % 2 ? sample[mid] : (sample[mid - 1] + sample[mid]) / 2
  },
})
