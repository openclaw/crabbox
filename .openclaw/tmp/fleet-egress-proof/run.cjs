const assert = require('node:assert/strict');
const { once } = require('node:events');
const { join } = require('node:path');
const { writeFileSync, readFileSync } = require('node:fs');
const { execFileSync } = require('node:child_process');
const { Miniflare, convertV4MiniflareOptions } = require('../../../worker/node_modules/miniflare');
const WebSocket = require('../../../worker/node_modules/ws');

const count = Number(process.env.ROWS ?? 34000);
const padding = Number(process.env.PADDING ?? 3900);
const rounds = Number(process.env.ROUNDS ?? 3);
const burst = Number(process.env.BURST ?? 12);
const output = process.env.RESULT ?? join(__dirname, 'result.json');
const token = 'local-proof-shared-token-no-access';
const t0 = performance.timeOrigin;
const ms = () => performance.now();
const delay = (n) => new Promise(resolve => setTimeout(resolve, n));
const deferred = () => Promise.withResolvers();
const durable = [];
const timeline = [];
const cases = [];
const summarizeEvent = (event, props) => timeline.push({event, at: ms(), ...props});
const control = new Map();
const sockets = [];
const wall = Date.now();
let serial = 0;

async function main() {
  const script = readFileSync(join(__dirname,process.env.BUNDLE ?? 'bundle','worker.js'),'utf8');
  const mf = new Miniflare(convertV4MiniflareOptions({
    name:'fleet-probe', modules:true, script,
    compatibilityDate:'2026-04-30', compatibilityFlags:['nodejs_compat'],
    host:'127.0.0.1', port:0, cf:false, telemetry:{enabled:false}, resourceTmpPath:join(__dirname,'runtime-tmp'),
    durableObjects:{ FLEET:{className:'ProbeFleet', useSQLite:true} },
    bindings:{CRABBOX_SHARED_TOKEN:token, CRABBOX_SESSION_SECRET:'local-distinct-synthetic-session-secret', CRABBOX_SHARED_OWNER:'fixture@example.test', CRABBOX_DEFAULT_ORG:'example-org'},
    outboundService: async request => { throw new Error('unexpected outbound fetch: ' + new URL(request.url).hostname); },
    serviceBindings:{ UPSTREAM: async request => {
      const name = new URL(request.url).pathname.slice(1);
      const c = control.get(name);
      assert(c, 'unknown control ' + name);
      summarizeEvent('upstream-arrive-held', {name});
      c.arrived.resolve();
      await c.release.promise;
      summarizeEvent('upstream-released', {name});
      return new Response('synthetic local upstream released');
    } },
    handleStructuredLogs: entry => {
      const combined = JSON.stringify(entry);
      const hit = /FLEET_PROBE (.*)/.exec(entry.message ?? '');
      if (hit) durable.push({...JSON.parse(hit[1]), receivedAt:ms()});
      else if (combined.includes('FLEET_PROBE')) timeline.push({event:'raw-durable-entry', entry});
      else if (entry.level === 'error' || entry.level === 'warn') console.log('WORKER', combined);
    }
  }));
  try {
    const base = await mf.ready;
    console.log('runtime ready', base.origin);
    const request = async (path, init) => {
      const response = await fetch(new URL(path,base), {...init, signal:AbortSignal.timeout(35_000),headers:{authorization:'Bearer '+token,'content-type':'application/json',...(init?.headers ?? {})}});
      const text = await response.text();
      if (!response.ok) throw new Error(path + ' ' + response.status + ' ' + text.slice(0,400));
      return {http:response.status, text};
    };
    const seed = async (start, end) => JSON.parse((await request('/__proof/seed',{method:'POST',body:JSON.stringify({start,end,padding,now:wall})})).text);
    await seed(-1,0);
    const lease = '/v1/leases/cbx_ffffffffffff/egress';
    const peers = {};
    const inflight = new Map();
    globalThis.inflightForArtifact = inflight.values();
    let failure;
    for (const role of ['host','client']) {
      const ticket = JSON.parse((await request(lease+'/ticket',{method:'POST',body:JSON.stringify({role,sessionID:'egress_proof_main',allow:['fixture.example']})})).text);
      const url = new URL(lease+'/'+role,base);
      url.protocol = 'ws:';
      const peer = new WebSocket(url,{headers:{authorization:'Bearer '+ticket.ticket}, handshakeTimeout:5000});
      peers[role] = peer;
      sockets.push(peer);
      peer.on('error', e=>{failure=e;});
      peer.on('close', (code, reason)=>{summarizeEvent('peer-close',{role,code,reason:String(reason)});});
      peer.on('message', (data, binary) => {
        const body = data.toString();
        const record = inflight.get(body);
        try {
          assert(record,'unrecognized frame '+body);
          assert.equal(record.to,role);
          assert.equal(record.binary,binary);
          assert.equal(record.received,undefined,'duplicate frame');
          record.received=ms();
          record.done.resolve(record);
        } catch(e) {failure=e;}
      });
      await once(peer,'open');
      summarizeEvent('peer-open',{role,sessionID:ticket.sessionID});
      console.log('opened',role);
    }
    const status = JSON.parse((await request(lease+'/status')).text);
    assert(status.hostConnected && status.clientConnected);
    const send = (name,from,binary) => {
      const body = name+':'+(++serial);
      const record = {name, body, from, to:from==='client'?'host':'client', binary, sent:ms(), done:deferred()};
      inflight.set(body,record);
      peers[from].send(binary ? Buffer.from(body) : body);
      return record;
    };
    const pair = name => [send(name,'client',false),send(name,'host',true)];
    const waitAll = async records => {
      const deadline = AbortSignal.timeout(10_000);
      const all = Promise.all(records.map(r=>r.done.promise));
      if (failure) throw failure;
      await Promise.race([all, once(deadline,'abort').then(()=>{throw new Error('missing frames');})]);
    };
    const stat = (name, records, extra={}) => {
      const delays = records.map(r=>r.received-r.sent).sort((a,b)=>a-b);
      const s = {name, frames:records.length, p50:delays[Math.floor(0.5*(delays.length-1))], p95:delays[Math.floor(0.95*(delays.length-1))], max:delays.at(-1), ...extra};
      cases.push(s);
      console.log(JSON.stringify(s));
      return s;
    };
    let baseline=[];
    for (let i=0;i<12;i++) {baseline.push(...pair('idle')); await delay(10);}
    await waitAll(baseline);
    stat('idle',baseline);
    for (const mode of ['slow','gate']) {
      const c={arrived:deferred(),release:deferred()};
      control.set(mode,c);
      const httpStarted=ms();
      const http=request('/__proof/'+mode+'?name='+mode);
      try {
        await c.arrived.promise;
        const records=pair(mode);
        await delay(1200);
        const released=ms();
        assert(records.every(r=>mode==='slow' ? r.received < released : r.received===undefined),mode+' unexpected ordering');
        c.release.resolve();
        await http;
        await waitAll(records);
        assert(records.every(r=>mode==='slow' ? r.received < released : r.received >= released));
        stat(mode,records,{httpStarted,released,httpFinished:ms()});
      } finally {c.release.resolve();}
    }
    const work = async (name, simultaneous) => {
      const records = pair(name);
      const interval = setInterval(()=>records.push(...pair(name)),10);
      const httpStarted = ms();
      try {
        const results = await Promise.all(Array.from({length:simultaneous},(_,i)=>request('/v1/usage?proof='+name+'-'+i).then(response=>({http:response.http, received:ms(), leases:JSON.parse(response.text).usage.leases}))));
        assert(results.every(r=>r.leases === (name==='usage-empty'?1:count+1)));
        clearInterval(interval);
        records.push(...pair(name));
        await waitAll(records);
        stat(name,records,{httpStarted,httpFinished:Math.max(...results.map(r=>r.received)),results});
      } finally {clearInterval(interval);}
    };
    await work('usage-empty',1);
    const seedStarted = ms();
    const seedResults = [];
    for (let i=0;i<count;i+=4096) seedResults.push(await seed(i,Math.min(i+4096,count)));
    summarizeEvent('history-seeded', {count, padding, seedStarted, exampleJsonRowBytes:seedResults[0]?.exampleJsonRowBytes});
    console.log('seeded', count, 'terminal rows, sample row JSON bytes:', seedResults[0]?.exampleJsonRowBytes, 'ms:',(ms()-seedStarted).toFixed(1));
    for(let round=0;round<rounds;round++) await work('usage-full-'+round,1);
    await work('usage-queued',burst);
    if (failure) throw failure;
    await delay(100);
    console.log('durable markers:',durable.length,'timeline markers:',timeline.length);
    assert(durable.some(e=>e.event==='ws-enter') && durable.some(e=>e.event==='usage-lock-leave'),'runtime markers not captured');
    const spans = cases.filter(c=>c.name.startsWith('usage-full-')).map(c=>{
      const enter = durable.find(d=>d.name===c.name+'-0' && d.event==='usage-lock-enter');
      const leave = durable.find(d=>d.name===c.name+'-0' && d.event==='usage-lock-leave');
      assert(enter && leave && leave.rows===count+1,'expected full native scan');
      const overlap = [...inflight.values()].filter(f=>f.name===c.name && f.sent>=enter.receivedAt+5 && f.sent<leave.receivedAt-5);
      assert(overlap.length>=2, 'not enough live frames overlapped the scan');
      const forwarded = overlap.filter(f=>f.received<leave.receivedAt).map(f=>f.from);
      return {name:c.name, scanMs:leave.receivedAt-enter.receivedAt, sentDuring:overlap.length, forwardedBeforeScanFinished:forwarded.length, bothDirections:['host','client'].every(role=>forwarded.includes(role))};
    });
    for(const span of spans) console.log(JSON.stringify(span));
    if(process.env.CHECK_INTERLEAVING==='1') assert(spans.every(s=>s.bothDirections), 'egress did not forward in both directions while real usage scan was in progress');
  } finally {
    for(const ws of sockets) ws.terminate();
    await mf.dispose();
    writeFileSync(output,JSON.stringify({origin:t0, revision:execFileSync('git',['rev-parse','HEAD']).toString().trim(),node:process.version,workerd:execFileSync('worker/node_modules/.bin/workerd',['--version']).toString().trim(),miniflare:require('../../../worker/node_modules/miniflare/package.json').version,count,padding,cases,timeline,durable,frames:[...allFrames()]},null,2)+String.fromCharCode(10));
  }
  function* allFrames() {for(const {done,...entry} of globalThis.inflightForArtifact ?? []) yield entry;}
}

main().catch(error=>{console.error(error);process.exitCode=1;});
