import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { setImmediate as tick } from 'node:timers/promises';

// Inject only the Cloudflare TCP socket. Run the actual Worker session body.
const source = readFileSync(new URL('_worker.js', import.meta.url), 'utf8')
  .replace("import { connect } from 'cloudflare:sockets';", '')
  .replace('export default {', 'const worker = {');
const session = new Function('connect', source + '\nreturn handleSession;');

function peer({flow = true, opened, write, read, readAtLeast, byob = false} = {}) {
  const events = {}, sent = [], writes = [];
  let closed = false;
  const socket = {
    opened: opened ?? Promise.resolve(),
    writable: {getWriter: () => ({
      write: async b => { writes.push(b); await write?.(b); },
      releaseLock() {}
    })},
    readable: {getReader: options => {
      if (options && !byob) throw new TypeError();
      return {readAtLeast, read: read ?? (() => new Promise(() => {})), releaseLock() {}};
    }},
    close: async () => {closed = true;}
  };
  const ws = {
    readyState: 1,
    send: value => sent.push(value instanceof Uint8Array ? value.slice() : value),
    addEventListener: (type, fn) => { events[type] = fn; },
    close: () => {ws.readyState = 3;}
  };
  session(() => socket)(ws, flow);
  return {send: data => events.message({data}), sent, writes, closed: () => closed};
}

test('legacy first frame and DATA', async () => {
  const p = peer({flow:false});
  p.send('CONNECT:example.org:80|GET / HTTP/1.0\r\n\r\n');
  await tick();
  p.send('DATA:test');
  await tick();
  assert.deepEqual(p.sent, ['CONNECTED']);
  assert.deepEqual(p.writes.map(b => new TextDecoder().decode(b)), ['GET / HTTP/1.0\r\n\r\n','test']);
  p.send('CLOSE');
  assert.ok(p.closed());
});

test('ordered writes, ACK only after delivery', async () => {
  let resume;
  const gate = new Promise(resolve => {resume = resolve;});
  const p = peer({write: () => gate});
  p.send('CONNECT:[::1]:443|base64:');
  await tick();
  p.send(new ArrayBuffer(512*1024));
  p.send(new Uint8Array([255]).buffer);
  await tick();
  assert.equal(p.writes.length, 1);
  assert.deepEqual(p.sent, ['CONNECTED']);
  resume();
  await tick();
  assert.equal(p.writes[1][0], 255);
  assert.equal(p.sent[1], 'ACK:524288');
  p.send('CLOSE');
});

test('download pauses at 4 MiB and resumes with credit', async () => {
  let reads = 0;
  const p = peer({read: async () => ++reads === 1
    ? {value:new Uint8Array(5*1024*1024)} : {done:true}});
  p.send('CONNECT:example.org:443|');
  await tick();
  assert.equal(p.sent.length, 65);
  p.send('ACK:1048576');
  await tick();
  assert.equal(p.sent.length, 82);
  assert.equal(p.sent.at(-1), 'CLOSE');
});

test('bounded queue and duplicate CONNECT', async () => {
  for (const frame of [new ArrayBuffer(9*1024*1024),'CONNECT:example.org:443|','ACK:1']) {
    const p = peer();
    p.send('CONNECT:example.org:443|');
    await tick();
    p.send(frame);
    assert.ok(p.closed());
    assert.match(p.sent.at(-1), /^ERROR:/);
  }
});

test('disconnect while opening', async () => {
  let resolve;
  const p = peer({opened:new Promise(r => {resolve=r;})});
  p.send('CONNECT:example.org:443|');
  p.send('CLOSE');
  resolve();
  await tick();
  assert.ok(p.closed());
  assert.deepEqual(p.sent,['CLOSE']);
});

test('BYOB forwards short reads immediately and reuses returned storage', async () => {
  let previous, calls = 0;
  const p = peer({byob:true, read: async view => {
    assert.equal(view.length, 65536);
    if (previous) assert.equal(view.buffer, previous);
    if (++calls === 3) return {done:true};
    previous = structuredClone(view.buffer, {transfer:[view.buffer]});
    return {value:new Uint8Array(previous, 0, calls)};
  }});
  p.send('CONNECT:example.org:443|');
  await tick();
  assert.deepEqual(p.sent.map(x=>x.byteLength ?? x), ['CONNECTED',1,2,'CLOSE']);
});

test('BYOB preserves payload through repeated transfers and a window stall', async () => {
  let reads = 0;
  const p = peer({byob:true, read: async view => {
    if (++reads === 67) return {done:true};
    view.fill(reads);
    return {value:structuredClone(view, {transfer:[view.buffer]})};
  }});
  p.send('CONNECT:example.org:443|');
  await tick();
  assert.equal(reads, 65);
  assert.equal(p.sent.length, 65);
  p.send('ACK:524288');
  await tick();
  assert.equal(p.sent.at(-1), 'CLOSE');
  for (let i=1; i<=66; i++) {
    assert.deepEqual(p.sent[i], new Uint8Array(65536).fill(i));
  }
});

test('full BYOB reads reuse storage even if the input was detached', async () => {
  let last, calls = 0;
  const p = peer({byob:true, read: async view => {
    if (last) assert.equal(view.buffer, last.buffer);
    if (++calls === 4) return {done:true};
    view.fill(calls);
    last = structuredClone(view, {transfer:[view.buffer]});
    return {value:last};
  }});
  p.send('CONNECT:example.org:443|');
  await tick();
  assert.deepEqual(p.sent.slice(1,4).map(v=>v[0]), [1,2,3]);
  assert.equal(p.sent.at(-1), 'CLOSE');
});

test('record hints never cross a record boundary, including split headers', () => {
  const make = new Function(source+'\nreturn recordHint;')();
  const record = Uint8Array.of(23,3,3,0,4,7,8,9,10);
  for (let i=0; i<=record.length; i++) {
    const hint = make();
    assert.equal(hint(record.slice(0,i)),i<5 ? 1 : Math.max(1,record.length-i));
    assert.equal(hint(record.slice(i)),1);
  }
  for (const bad of [[1],[23,3,3,255,255]]) {
    const hint = make();
    assert.equal(hint(bad),1);
    assert.equal(hint(record.slice(0,5)),1);
  }
});

test('fragmented TLS is byte exact, including partial EOF and short replies', async () => {
  const data = Buffer.concat([Buffer.from([22,3,3,0,1,2]),
    ...Array.from({length:64},()=>Buffer.concat([Buffer.from([23,3,3,64,0]),Buffer.alloc(16384,9)])),
    Buffer.from([23,3,3,0,30,1,2])]);
  for (const tls of [false,true]) {
    let pos=0, calls=0;
    function take(min,view) {
      calls++;
      if(pos===data.length)return {done:true};
      const n=data.copy(view,0,pos,pos+Math.max(min,1460));
      pos+=n;
      return {value:view.subarray(0,n)};
    }
    let resume;
    const gate = new Promise(resolve => {resume=resolve;});
    const p=peer({byob:true,read:async v=>{await gate;return take(1,v);},readAtLeast:take});
    p.send('CONNECT:example.org:8443|');
    await tick();
    p.send(tls ? Uint8Array.of(22,3,1,0,1,1).buffer : Uint8Array.of(65).buffer);
    resume();
    await tick();
    assert.equal(p.sent.at(-1),'CLOSE');
    assert.deepEqual(Buffer.concat(p.sent.slice(1,-1)),data);
    assert.ok(tls ? calls<140 : calls>700);
    console.log({tls,calls});
  }
});

test('strict mode never dials the fallback after a rejected target', async () => {
  for (const strict of [true,false]) {
    const calls=[], events={};
    const ws={readyState:1,send(){},close(){},addEventListener:(k,f)=>events[k]=f};
    await session(({hostname})=>{calls.push(hostname);throw new Error('cannot connect')})(ws,true,strict);
    events.message({data:'CONNECT:example.org:443|'});
    await tick();
    assert.equal(calls[0],'example.org');
    assert.equal(calls.length,strict?1:2);
  }
});

test('bounded fallback retry before application data, opt-in route and legacy replies', async () => {
  for (const mode of ['origin','fallback','retry','exhausted','legacy','denied']) {
    let calls=0;
    const events={}, writes=[], sent=[];
    const ws={readyState:1,send:v=>sent.push(v),close(){},addEventListener:(k,f)=>events[k]=f};
    const connect=()=>{
      calls++;
      if(calls===1 && mode!=='origin')throw new Error('cannot connect');
      if(mode==='denied')throw new Error('permission denied');
      if(mode==='exhausted'||(mode==='retry'&&calls===2)) throw new Error('connection reset');
      return {opened:Promise.resolve(),close:async()=>{},
        writable:{getWriter:()=>({write:async b=>writes.push(b),releaseLock(){}})},
        readable:{getReader:()=>({read:async()=>({done:true}),releaseLock(){}})}};
    };
    await session(connect)(ws,true,false,mode!=='legacy');
    events.message({data:'CONNECT:example.org:443|hello'});
    await tick();
    assert.equal(calls,mode==='origin'?1:['retry','exhausted'].includes(mode)?3:2);
    if (['denied','exhausted'].includes(mode)) {
      assert.match(sent[0],/^ERROR:/);
      assert.equal(writes.length,0);
    } else {
      assert.equal(sent[0],mode==='legacy'?'CONNECTED':'CONNECTED:'+(mode==='retry'?'fallback-retry':mode));
      assert.equal(writes.length,1);
    }
  }
});

test('fallback respects the shared deadline and cancellation during socket.opened', async () => {
  for (const cancel of [false, true]) {
    let now = 0, calls = 0, closed = 0, rejectOpen;
    const events = {}, sent = [];
    const ws = {
      readyState: 1, send: value => sent.push(value), close() {},
      addEventListener: (name, fn) => { events[name] = fn; }
    };
    const connect = () => {
      if (++calls === 1) throw new Error('cannot connect');
      return {
        opened: new Promise((_, reject) => { rejectOpen = reject; }),
        close: async () => { closed++; }
      };
    };
    const start = new Function('connect', 'Date', source + '\nreturn handleSession;');
    await start(connect, {now: () => now})(ws, true, false, true);
    events.message({data: 'CONNECT:example.org:443|hello'});
    if (cancel) events.message({data: 'CLOSE'});
    else now = 8550;
    rejectOpen(new Error('connection reset'));
    await tick();
    assert.equal(calls, 2);
    assert.equal(closed, 1);
    assert.deepEqual(sent, [cancel ? 'CLOSE' : 'ERROR:connection reset']);
  }
});

test('configured pool cools failed hosts per port and retries them after recovery', async () => {
  let now = 0, failure = true;
  const calls = [];
  const connect = ({hostname}) => {
    calls.push(hostname);
    if (hostname === 'target') throw new Error('cannot connect');
    if (hostname !== 'c.test' && failure) throw new Error('connection refused');
    return {
      opened: Promise.resolve(), close: async () => {},
      writable: {getWriter: () => ({releaseLock(){}})},
      readable: {getReader: () => ({read: async () => ({done:true}), releaseLock(){}})}
    };
  };
  const start = new Function('connect', 'Date', source + '\nreturn handleSession;')(connect,{now:()=>now});
  async function run(port,strict=false,config='A.test, a.test,b.test,c.test') {
    calls.length = 0;
    const events = {}, sent = [];
    await start({readyState:1,send:v=>sent.push(v),close(){},addEventListener:(k,f)=>events[k]=f},
      true,strict,true,config);
    events.message({data:'CONNECT:target:'+port+'|'});
    await tick();
    return sent[0];
  }
  assert.equal(await run(443),'CONNECTED:fallback-retry');
  assert.deepEqual(calls,['target','a.test','b.test','c.test']);
  failure = false;
  await run(443);
  assert.deepEqual(calls,['target','c.test']);
  await run(80);
  assert.deepEqual(calls,['target','a.test']);
  now = 60000;
  await run(443);
  assert.deepEqual(calls,['target','a.test']);
  await run(443,true);
  assert.deepEqual(calls,['target']);
  assert.match(await run(443,false,'https://a.test'),/^ERROR:/);
  assert.deepEqual(calls,[]);
});

test('TLS first-response EOF affects the next session without replaying uploaded bytes', async () => {
  const calls = [], writes = [];
  let eof;
  const start = session(({hostname}) => {
    calls.push(hostname);
    if (hostname === 'target') throw new Error('cannot connect');
    return {
      opened: Promise.resolve(), close: async () => {},
      writable: {getWriter: () => ({write: async b => writes.push([...b]), releaseLock(){}})},
      readable: {getReader: () => ({read: () => new Promise(resolve => {eof = resolve;}), releaseLock(){}})}
    };
  });
  async function run() {
    const events = {};
    await start({readyState:1,send(){},close(){},addEventListener:(k,f)=>events[k]=f},
      true,false,true,'a.test,b.test');
    events.message({data:'CONNECT:target:443|'});
    await tick();
    return events;
  }
  const events = await run();
  const hello = [22,3,3,0,2,1,0];
  events.message({data:Uint8Array.from(hello).buffer});
  await tick();
  eof({done:true});
  await tick();
  assert.deepEqual(calls,['target','a.test']);
  const next = await run();
  assert.deepEqual(calls,['target','a.test','target','b.test']);
  assert.deepEqual(writes,[hello]);
  next.close();
});
