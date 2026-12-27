import assert from "node:assert/strict";
import { once } from "node:events";
import { test } from "node:test";
import type { AddressInfo } from "node:net";
import { WebSocket } from "ws";
import { scriptedModel } from "./fakes.ts";
import { scopedOrg } from "./scope-fixture.ts";

process.env.AGENTS_WORKER_TOKEN = "synthetic-sender";
const { server } = await import("../src/server.ts");
const { forget } = await import("../src/agent.ts");

test("lost sender receipt is recovered without paying twice or crossing payer scope", { timeout: 10000 }, async (t) => {
 const org = await scopedOrg();
 const model = await scriptedModel([{ say: "alpha complete" }, { say: "beta complete" }]);
 await new Promise<void>(resolve => server.listen(0,"127.0.0.1",resolve));
 const endpoint = `ws://127.0.0.1:${(server.address() as AddressInfo).port}/v1/agent`;
 const agent="sender-recovery";
 t.after(() => { server.close(); org.server.close(); model.server.close(); forget("scope-test",agent); });
 async function connect() {
  const socket=new WebSocket(endpoint,{headers:{"X-Agents-Token":"synthetic-sender"}});
  t.after(() => socket.terminate());
  const frames: Array<{type:string; id?:string; status?:number; result?:{failed:string}}> = [];
  socket.on("message", raw => frames.push(JSON.parse(raw.toString())));
  await once(socket,"open");
  return { socket, send:(frame:object) => new Promise<void>((resolve,reject) => socket.send(JSON.stringify(frame),err=>err?reject(err):resolve())), next:async()=> {if(!frames.length) await once(socket,"message",{signal:AbortSignal.timeout(4000)}); return frames.shift();} };
 }
 async function run(c:Awaited<ReturnType<typeof connect>>, id:string, scope:string, key:string, text:string) {
  org.authorized.set(id,scope);
  await c.send({type:"available",id}); assert.deepEqual(await c.next(),{type:"claim",id});
  await c.send({type:"run",input:{org:"scope-test",agent,id,scope,key,text,sender_plan:true,api:org.url,token:"cdh_test",model:{provider:"custom",model:"fake",base_url:model.url}}});
  const receipt=await c.next(); assert.ok(receipt); assert.equal(receipt.status,200,JSON.stringify(receipt)); return receipt;
 }
 const first=await connect();
 await run(first,"alpha","alpha-scope","fake-payer-alpha","alpha private input");
 // The durable run is done, but its receipt is not delivered to the org.
 first.socket.terminate();
 const second=await connect();
 await run(second,"alpha","alpha-scope","fake-payer-alpha","alpha private input");
 assert.equal(model.seen.length,1,"replay spent on a second provider request");
 await run(second,"beta","beta-scope","fake-payer-beta","beta private input");
 assert.equal(model.seen.length,2);
 assert.deepEqual(model.headers.map(h=>h.authorization),["Bearer fake-payer-alpha","Bearer fake-payer-beta"]);
 assert.match(JSON.stringify(model.seen[1].messages),/beta private input/);
 assert.doesNotMatch(JSON.stringify(model.seen[1].messages),/alpha private input|alpha complete/);
});
