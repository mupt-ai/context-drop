// Test-only provider network boundary. This recorder never resolves credentials
// or calls a real provider. Production intent wiring is deliberately NOT
// assumed: a test must publish each observed durable intent with authorize().
import { listen } from "./fakes.ts";
import type { IncomingMessage } from "node:http";

type Permit = { id: string; scope: string; lease: string };
type Invocation = { kind: "generation"|"compaction"; permit?: Permit; authorized: boolean };
type Dispatch = { permit?: Permit; authorized: boolean; request: unknown };

async function body(req: IncomingMessage): Promise<unknown> {
 const chunks: Buffer[]=[];
 for await (const chunk of req) chunks.push(chunk);
 const text=Buffer.concat(chunks).toString();
 try { return JSON.parse(text); } catch { return text; }
}

export async function providerFaultFixture() {
 const permits: Permit[]=[];
 const used=new Set<string>();
 const dispatches: Dispatch[]=[];
 const invocations: Invocation[]=[];
 let active: Invocation | undefined;
 const waiters: Array<(dispatch:Dispatch)=>void>=[];
 let lease="";
 let scope="";
 let respond: "success"|"hold"|"drop" = "success";
 const held: Array<()=>void>=[];
 const {server,url}=await listen(async(req,res)=>{
  const request=await body(req);
  // SDK-internal retries can issue multiple HTTP sends within the same
  // logical invocation. The adapter must mark invocation boundaries.
  const permit=active?.permit;
  const authorized=!!active?.authorized && !!permit && permit.lease===lease && permit.scope===scope;
  const dispatch={permit,authorized,request};
  dispatches.push(dispatch);
  waiters.shift()?.(dispatch);
  if(respond==="hold") await new Promise<void>(resolve=>held.push(resolve));
  if(respond==="drop") {res.destroy();return}
  if (!authorized) {
   res.writeHead(409,{"content-type":"application/json"});
   res.end(JSON.stringify({error:"no fresh fenced intent"}));
   return;
  }
  const stream=typeof request==="object" && request!==null && "stream" in request && request.stream===true;
  if (stream) {
   res.writeHead(200,{"content-type":"text/event-stream"});
   const chunk=(delta:object,finish_reason:string|null=null)=>res.write(`data: ${JSON.stringify({id:"fake",object:"chat.completion.chunk",model:"fake",choices:[{index:0,delta,finish_reason}]})}\n\n`);
   chunk({role:"assistant",content:"synthetic"});chunk({},"stop");res.end("data: [DONE]\n\n");
   return;
  }
  res.writeHead(200,{"content-type":"application/json"});
  res.end(JSON.stringify({id:"fake",object:"chat.completion",model:"fake",choices:[{index:0,message:{role:"assistant",content:"synthetic"},finish_reason:"stop"}],usage:{prompt_tokens:1,completion_tokens:1,total_tokens:2}}));
 });
 return {
  server,url,dispatches,invocations,
  fence:(next:{scope:string;lease:string})=>{scope=next.scope;lease=next.lease},
  authorize:(permit:Permit)=>{if(used.has(permit.id) || permits.some(p=>p.id===permit.id)) throw new Error("duplicate intent");permits.push({...permit})},
  beginInvocation:(kind:Invocation["kind"])=>{
   if(active) throw new Error("overlapping synthetic invocation");
   const permit=permits.shift();
   const authorized=!!permit && permit.lease===lease && permit.scope===scope && !used.has(permit.id);
   if(permit) used.add(permit.id);
   active={kind,permit,authorized};invocations.push(active);
   return active;
  },
  endInvocation:()=>{active=undefined},
  mode:(next:"success"|"hold"|"drop")=>{respond=next},
  release:()=>{for(const unblock of held.splice(0))unblock()},
  nextDispatch:()=>new Promise<Dispatch>(resolve=>waiters.push(resolve)),
  outstanding:()=>permits.map(p=>({...p})),
 };
}
