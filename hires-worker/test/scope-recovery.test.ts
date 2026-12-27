import assert from "node:assert/strict";
import { test } from "node:test";
import { BACKGROUND_CONTEXT as ctx } from "@earendil-works/chord/context";
import type { ConversationId } from "@earendil-works/pi-durable";
import { JournalStorage, openCopy } from "../src/journal.ts";
import { Written } from "../src/store.ts";
import { LogFake } from "./testlog.ts";

test("takeover fences a stale writer and recovers the winner's durable state", async () => {
 const log = new LogFake();
 const stale = new JournalStorage(await openCopy(log), log);
 const winner = new JournalStorage(await openCopy(log), log);
 const id = await winner.mintId<ConversationId>();
 await winner.commit([[{ type: "conversation", value: { id } as never }]], () => {}, ctx);
 const staleId = await stale.mintId();
 await assert.rejects(stale.commit([[{ type: "conversation", value: { id: staleId } as never }]], () => {}, ctx), Written);
 const recovered = new JournalStorage(await openCopy(log));
 assert.equal((await recovered.conversation(id, ctx))?.id, id);
 assert.equal((await recovered.scanConversations({}, 10, undefined, ctx)).items.length, 1);
 assert.equal(log.entries.length, 1);
});

test("a lost journal acknowledgement survives a fresh owner without duplicate commits", async () => {
 const log = new LogFake();
 const first = new JournalStorage(await openCopy(log), log);
 const id = await first.mintId<ConversationId>();
 log.lose = 1;
 await first.commit([[{ type: "conversation", value: { id } as never }]], () => {}, ctx);
 const next = new JournalStorage(await openCopy(log), log);
 assert.equal((await next.conversation(id, ctx))?.id, id);
 assert.equal(log.entries.length, 1);
 assert.equal((await next.scanConversations({}, 10, undefined, ctx)).items.length, 1);
});
