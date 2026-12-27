import assert from "node:assert/strict";
import { once } from "node:events";
import { test } from "node:test";
import type { AddressInfo } from "node:net";
import { WebSocket } from "ws";
import { scriptedModel } from "./fakes.ts";
import { scopedOrg } from "./scope-fixture.ts";

process.env.AGENTS_WORKER_TOKEN = "synthetic-paid-call";
const { server } = await import("../src/server.ts");
const { forget } = await import("../src/agent.ts");

test("uncertain in-flight paid call is parked, not automatically sent again after disconnect", {timeout:8000}, async t => {
 const org=await scopedOrg();
 let entered!:()=>void;
 const requested=new Promise<void>(resolve=>{entered=resolve});
 let release!:()=>void;
 const blocked=new Promise<void>(resolve=>{release=resolve});
 const model=await scriptedModel([async()=>{entered();await blocked;return {say:"too late"}}, {say:"duplicate paid call"}]);
 await new Promise<void>(resolve=>server.listen(0,"127.0.0.1",resolve));
 const endpoint=`ws://127.0.0.1:${(server.address() as AddressInfo).port}/v1/agent`;
 const agent="uncertain-paid-call";
 t.after(()=>{release();server.close();org.server.close();model.server.close();forget("scope-test",agent)});
 async function connect() {
  const socket=new WebSocket(endpoint,{headers:{"X-Agents-Token":"synthetic-paid-call"}});
  t.after(()=>socket.terminate());
  const frames:Array<{type:string;id?:string;status?:number}>=[];
  socket.on("message",raw=>frames.push(JSON.parse(raw.toString())));
  await once(socket,"open");
  return {socket,send:(frame:object)=>new Promise<void>((resolve,reject)=>socket.send(JSON.stringify(frame),err=>err?reject(err):resolve())),next:async()=>{if(!frames.length)await once(socket,"message",{signal:AbortSignal.timeout(4000)});return frames.shift()}};
 }
 const req={org:"scope-test",agent,id:"input",scope:"scope-a",key:"fake-payer",text:"private input",sender_plan:true,api:org.url,token:"cdh_test",model:{provider:"custom",model:"fake",base_url:model.url}};
 org.authorized.set("input","scope-a");
 async function run(c:Awaited<ReturnType<typeof connect>>) {
  await c.send({type:"available",id:"input"});assert.deepEqual(await c.next(),{type:"claim",id:"input"});
  await c.send({type:"run",input:req});
 }
 const first=await connect();await run(first);await requested;
 assert.equal(model.seen.length,1,"the first fake provider request must have reached the network boundary");
 // The provider may have charged for that request even though the receipt and
 // response are lost. Reopening the same scope must not send it a second time.
 first.socket.terminate();
 const second=await connect();await run(second);
 const outcome=await Promise.race([
  second.next().then(frame=>({kind:"receipt" as const,frame})).catch(()=>({kind:"closed" as const})),
  new Promise<{kind:"parked"}>(resolve=>setTimeout(()=>resolve({kind:"parked"}),500)),
 ]);
 assert.equal(model.seen.length,1,`uncertain paid call was sent again (${outcome.kind})`);
 if (outcome.kind==="receipt") assert.notEqual(outcome.frame?.status,200,"uncertain call reported successful without reconciliation");
});
