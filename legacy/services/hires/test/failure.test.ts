import assert from "node:assert/strict";
import { test } from "node:test";
import { sharedFailure } from "../src/failure.ts";

test("a failure is told in words of our own, whichever way the provider puts it", () => {
	for (const [error, told] of [
		['model_error: 400: {"message":"Your credit balance is too low to access the API"}', /out of credit/],
		["429 You exceeded your current quota, please check your plan and billing details.", /out of credit/],
		['402: {"message":"no"}', /out of credit/],
		['401: {"type":"authentication_error","message":"invalid x-api-key"}', /API key/],
		["400: Incorrect API key provided: sk-secret", /API key/],
		['{"error":{"code":400,"message":"API key not valid. Please pass a valid API key."}}', /API key/],
		['model_error: Compaction failed: Summarization failed: 401: {"message":"no such key"}', /API key/],
		["OpenAI API error (404): no such model", /model/],
		["429: slow down", /Try again later/],
		["403: blocked by policy: 'secret'", /did not allow/],
		["403: your prompt was flagged: 'secret credit balance'", /refused something/],
		["model_error: The provider stopped this answer: refusal", /refused something/],
		["400: messages.3: 'secret 401'", /could not complete/],
		["", /could not complete/],
	] as const) {
		assert.match(sharedFailure(error), told, error);
		assert.doesNotMatch(sharedFailure(error), /secret/);
	}
});
