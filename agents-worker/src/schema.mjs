// The server tells the worker each tool as JSON Schema (the same description for every harness); pi-durable
// takes its own schema builders. Only what the tools use is converted: an object of strings, numbers, and
// free-form objects.
import { map, num, obj, opt, str, unknown } from "@earendil-works/pi-schema";

export function toSchema(spec) {
	const note = spec.description ? { description: spec.description } : {};
	switch (spec.type) {
		case "string":
			return str(note);
		case "number":
		case "integer":
			return num(note);
		case "object": {
			if (!spec.properties) return map(unknown(), note);
			const required = new Set(spec.required ?? []);
			const props = {};
			for (const [name, child] of Object.entries(spec.properties)) {
				const schema = toSchema(child);
				props[name] = required.has(name) ? schema : opt(schema);
			}
			return obj(props, note);
		}
		default:
			return unknown(note);
	}
}
