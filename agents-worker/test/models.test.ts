import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { openModels } from "../src/models.ts";

// The models `cdrop agent create` and the console offer (cli/internal/persistent/models.json) come from Dari's
// catalog, which gains a model before the pi-ai the worker pins may know it. One it doesn't know gets no answer, so
// the catalog offers only models the pinned pi-ai has: bump pi-ai before offering a newer one.
test("every model the catalog offers is one the worker's pi-ai runs", () => {
	const catalog: { providers: { id: string; models: { id: string }[] }[] } = JSON.parse(
		readFileSync(new URL("../../cli/internal/persistent/models.json", import.meta.url), "utf8"),
	);
	const unknown: string[] = [];
	for (const provider of catalog.providers) {
		for (const { id } of provider.models) {
			if (openModels({ provider: provider.id, model: id }, "key").getModel(provider.id, id) === undefined) unknown.push(`${provider.id}/${id}`);
		}
	}
	assert.ok(catalog.providers.some((p) => p.models.length > 0), "the catalog offers no models");
	assert.deepEqual(unknown, [], "offered, and the worker's pi-ai doesn't know them");
});
