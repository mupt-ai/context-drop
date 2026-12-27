import assert from "node:assert/strict";
import { test } from "node:test";
import { providerFaultFixture } from "./provider-fault-fixture.ts";

test("each logical generation or compaction needs an intent; SDK retries can share that invocation",async t=>{
 const p=await providerFaultFixture();t.after(()=>{p.release();p.server.close()});
 p.fence({scope:"alpha",lease:"lease-1"});
 p.authorize({id:"intent-1",scope:"alpha",lease:"lease-1"});
 const send=()=>fetch(p.url,{method:"POST",body:JSON.stringify({model:"synthetic"})});
 assert.equal(p.beginInvocation("generation").authorized,true);
 assert.equal((await send()).status,200);
 assert.equal((await send()).status,200,"SDK retry stays within the same logical invocation");
 p.endInvocation();
 assert.equal(p.beginInvocation("compaction").authorized,false,"compaction needs its own intent");
 assert.equal((await send()).status,409);
 p.endInvocation();
 p.authorize({id:"intent-2",scope:"alpha",lease:"lease-1"});
 p.fence({scope:"beta",lease:"lease-2"});
 assert.equal(p.beginInvocation("generation").authorized,false,"stale scope/lease cannot authorize a new invocation");
 assert.equal((await send()).status,409);
 p.endInvocation();
 p.authorize({id:"intent-3",scope:"beta",lease:"lease-2"});
 assert.equal(p.beginInvocation("compaction").authorized,true);
 assert.equal((await send()).status,200);
 p.endInvocation();
 assert.deepEqual(p.dispatches.map(d=>d.authorized),[true,true,false,false,true]);
});

test("provider recorder exposes an unconsumed intent if execution stops before send",async t=>{
 const p=await providerFaultFixture();t.after(()=>p.server.close());
 p.fence({scope:"alpha",lease:"lease-1"});
 p.authorize({id:"intent-before-crash",scope:"alpha",lease:"lease-1"});
 assert.deepEqual(p.outstanding(),[{id:"intent-before-crash",scope:"alpha",lease:"lease-1"}]);
 assert.equal(p.dispatches.length,0);
 // Whether this unresolved intent parks or can be proven not sent is the
 // production recovery contract; this fixture does not decide it.
});
