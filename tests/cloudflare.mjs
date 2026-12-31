// Run the actual module under local workerd with Miniflare R2, no cloud account.
import https from 'node:https';
import {createRequire} from 'node:module';
import {readFileSync} from 'node:fs';
import {strict as assert} from 'node:assert';
import {createHmac, createHash} from 'node:crypto';
import {sign} from '../deploy/cloudflare/worker.mjs';
const {Miniflare} = createRequire(import.meta.url)('miniflare');
const fixture = JSON.parse(readFileSync('internal/server/testdata/ingress-v1.json'));
const raw = Buffer.from(fixture.mimeBase64, 'base64');
for (const {headers: h} of fixture.requests) {
  const signed = await sign({SECRET_HEX:fixture.keyHex, KEY_NAME:h.Key}, {id:h.ID,from:h.From,to:h.To},
    raw.length, h.SHA256, h.Time, h.Nonce);
  for (const [k,v] of Object.entries(h)) assert.equal(signed['X-RM-'+k],v);
}
const endpoint = 'https://ingress.example.test/v1/inbound';
const calls = [];
let mode = 'offline';
const mf = new Miniflare({modules:true, compatibilityDate:'2026-01-01', r2Buckets:['SPOOL'],
  bindings:{DOMAIN:'example.test', RECIPIENTS:'blind@example.test', ENDPOINT:endpoint, KEY_NAME:'test-1',
    SECRET_HEX:fixture.keyHex, ACCESS_ID:'test', ACCESS_SECRET:'dummy'},
  script:readFileSync('deploy/cloudflare/worker.mjs','utf8').replace('export default {','const handler = {') + `
    export default {async fetch(req,env){
      const op = new URL(req.url).pathname;
      let reject, work;
      const ctx={waitUntil(p){work=p}};
      if(op==='/tick') await handler.scheduled({},env);
      else if(op==='/race') { const id=await req.text(); await Promise.all([attempt(env,id),attempt(env,id)]); }
      else {
        if(op==='/pull') env={...env,MODE:'pull',ENDPOINT:undefined,ACCESS_ID:undefined,ACCESS_SECRET:undefined};
        if(op==='/fail') env={...env,SPOOL:{put(){throw Error('full')}}};
        const msg={from:'',to:op==='/bad'?'blind@other.test':'blind@EXAMPLE.TEST',raw:req.body,
          rawSize:op==='/large'?22000000:Number(req.headers.get('size')),setReject(s){reject=s}};
        try {await handler.email(msg,env,ctx);await work;} catch {return new Response('threw',{status:503})}
      }
      return new Response(reject || 'ok',{status:reject?400:200});
    }};`,
  outboundService:async req=>{
    const headers=req.headers;
    calls.push({url:req.url,body:Buffer.from(await req.arrayBuffer()),headers});
    const id=headers.get('X-RM-ID');
    if(mode==='local') {
      const body=calls.at(-1).body;
      return new Promise((resolve,reject)=>{
        const request=https.request({host:'127.0.0.1',port:Number(process.env.INGRESS_PORT),
          ca:readFileSync(process.env.INGRESS_CA),path:'/v1/inbound',method:'POST',
          headers:{...Object.fromEntries(headers),'content-length':String(body.length)}},res=>{
            const chunks=[];res.on('data',c=>chunks.push(c));
            res.on('end',()=>resolve(new Response(Buffer.concat(chunks),{status:res.statusCode})));
          });
        request.on('error',reject);request.end(body);
      });
    }
    if(mode==='offline')return new Response('busy',{status:503});
    if(mode==='redirect')return new Response(null,{status:302,headers:{Location:'https://other.test/'}});
    if(mode==='replay')return new Response('{"code":"replay"}',{status:409});
    return new Response(JSON.stringify({id:mode==='wrong'?'wrong':id,status:'queued'}),{status:202});
  }});
try {
  const bucket=await mf.getR2Bucket('SPOOL');
  const run=async (path,want=200,body=raw)=>{
    const r=await mf.dispatchFetch('https://local.test/'+path,{method:'POST',headers:{size:String(body.length)},body});
    assert.equal(r.status,want,await r.text());
  };
  await run('bad',400);await run('large',400);await run('fail',503);
  assert.equal((await bucket.list()).objects.length,0);
  await run('pull');
  const [pulled]=(await bucket.list({prefix:'pull/'})).objects;
  const stored=await bucket.get(pulled.key);
  assert.deepEqual(Buffer.from(await stored.arrayBuffer()),raw);
  const meta=stored.customMetadata;
  assert.equal(meta.size,String(raw.length));
  assert.equal(meta.from,'<>');assert.equal(meta.to,'blind@example.test');
  const canonical=['RM-PULL-1',meta.kid,meta.created,pulled.key.slice(5),meta.from,meta.to,raw.length,meta.digest].join('\n');
  assert.equal(meta.signature,createHmac('sha256',Buffer.from(fixture.keyHex,'hex')).update(canonical).digest('hex'));
  await run('tick');assert.equal(calls.length,0);assert.ok(await bucket.head(pulled.key));
  await run('mail');assert.equal(calls.length,1);
  const id=calls[0].headers.get('X-RM-ID');
  const state=async()=>await (await bucket.get('state/'+id)).json();
  const original=await bucket.get('mail/'+id);
  assert.deepEqual(Buffer.from(await original.arrayBuffer()),raw);
  assert.equal((await state()).tries,1);
  await run('tick');assert.equal(calls.length,1);
  for (mode of ['wrong','replay','ok']) {
    await bucket.delete('state/'+id); // crash before lease or missed notification
    if(mode==='ok') await run('race',200,id); else await run('tick');
    assert.equal(!!await bucket.head('mail/'+id),mode!=='ok');
  }
  assert.equal(calls.length,4);
  assert.equal(new Set(calls.map(c=>c.headers.get('X-RM-Nonce'))).size,4);
  for(const c of calls) {
    const h=k=>c.headers.get('X-RM-'+k);
    assert.equal(c.url,endpoint);assert.deepEqual(c.body,raw);assert.equal(h('ID'),id);
    assert.equal(h('From'),'<>');assert.equal(h('To'),'blind@example.test');
    assert.equal(h('SHA256'),createHash('sha256').update(raw).digest('hex'));
    const fields='Key Time Nonce ID From To Size SHA256'.split(' ').map(h);
    assert.equal(h('Signature'),createHmac('sha256',Buffer.from(fixture.keyHex,'hex'))
      .update(['RM-INBOUND-1','POST','/v1/inbound',...fields].join('\n')).digest('hex'));
  }
  mode='redirect';await run('mail');assert.equal(calls.length,5);
  const other=calls.at(-1).headers.get('X-RM-ID');assert.notEqual(other,id);
  assert.equal((await (await bucket.get('state/'+other)).json()).result,'http-302');
  await run('tick');assert.equal(calls.length,5);
  // Force a second page behind quarantined objects; no expired mail may leave R2.
  const expired=[];
  for(let n=0;n<7;n++) {
    const key='rm1-'+String(n).padStart(64,'0');expired.push(key);
    await bucket.put('mail/'+key,new Uint8Array(raw).buffer,{customMetadata:{...original.customMetadata,id:key,created:'1'}});
  }
  await run('tick');await run('tick');assert.equal(calls.length,5);
  for(const key of expired) {
    assert.equal((await (await bucket.get('state/'+key)).json()).result,'expired');
    assert.ok(await bucket.head('mail/'+key));
  }
  if(process.env.INGRESS_PORT) {
    mode='local';await run('mail');
    const sent=calls.at(-1).headers.get('X-RM-ID');
    assert.notEqual(sent,other);
    assert.equal(await bucket.head('mail/'+sent),null);
    console.log('PASS workerd -> local HTTPS adapter ACK');
  }
  console.log('PASS workerd/R2 persistence, replay, retries, CAS, raw MIME, signatures, redirects');
} finally {await mf.dispose()}
