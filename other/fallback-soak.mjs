// Local paired soak. Inject only TCP and WebSocket adapters, no external traffic.
import net from 'node:net';
import {Readable, Writable} from 'node:stream';
import {readFileSync} from 'node:fs';
import {setTimeout as sleep} from 'node:timers/promises';
import {once} from 'node:events';
const servers = [];
for (let i=0;i<3;i++) {
  const server=net.createServer(s=>{
    s.on('error',()=>{});
    s.once('data',async data=>{
      const n=data[6];
      if (n===70) await sleep(70000);
      for(let k=0;k<(n===16?256:1)&&!s.destroyed;k++) {
        if(n===16) await sleep(12);
        s.write(Buffer.alloc(n===16?65536:512,42));
      }
      s.end();
    });
  });
  server.listen(0,'127.0.0.1');
  await once(server,'listening');
  servers.push(server);
}
let wave=0;
const build=path=>{
  const source=readFileSync(path,'utf8').replace("import { connect } from 'cloudflare:sockets';",'').replace('export default {','const worker = {');
  return new Function('connect',source+'\nreturn handleSession;');
};
const current=build(new URL('_worker.js',import.meta.url));
const old=process.argv[2] ? build(process.argv[2]) : current;
const start=Date.now(), jobs=[];
function trial(factory,version,kind,index) {
  const i=wave, attempts=[];
  const connect=({hostname})=>{
    if(hostname==='origin') throw Error('cannot connect');
    const id=hostname==='b.test'?1:hostname==='c.test'?2:0;
    attempts.push(id);
    if(kind===1 && ((id===0 && [2,3,9,17,18,24].includes(i)) || (id===1 && i===17)))
      throw Error('connection refused');
    const s=net.connect(servers[id].address().port,'127.0.0.1');
    s.on('error',()=>{});
    return {opened:once(s,'connect'),readable:Readable.toWeb(s),writable:Writable.toWeb(s),close:async()=>s.destroy()};
  };
  const session=factory(connect);
  return new Promise((resolve,reject)=>{
    let size=0, valid=true, route='';
    const events={}, timer=setTimeout(()=>reject(Error('timeout')),85000);
    const ws={readyState:1,addEventListener:(k,f)=>events[k]=f,send:v=>{
      if(typeof v==='string'){
        if(v.startsWith('CONNECTED')){
          route=v;
          events.message({data:Uint8Array.of(22,3,3,0,2,1,kind).buffer});
        }
      }else{
        size+=v.length;
        valid &&= Buffer.from(v).equals(Buffer.alloc(v.length,42));
        queueMicrotask(()=>events.message({data:'ACK:'+v.length}));
      }
    },close(){
      clearTimeout(timer);
      console.log(JSON.stringify({i,index,version,kind,attempts,route,size,ok:valid&&size===(kind===16?16777216:512),ms:Date.now()-start}));
      resolve();
    }};
    session(ws,true,false,true,version==='pool'?'a.test,b.test,c.test':undefined);
    events.message({data:'CONNECT:origin:443|'});
  });
}
for(;wave<31;wave++){
  await sleep(Math.max(0,start+wave*60000-Date.now()));
  const kinds=[1,1,1,1,1,1];
  if(wave%3===0) kinds.push(16);
  if(wave%5===0&&wave<30) kinds.push(70);
  for(const [k,kind] of kinds.entries()){
    for(const [fac,v] of [[old,'base'],[current,'pool']]) jobs.push(trial(fac,v,kind,k));
    await sleep(80);
  }
}
await Promise.all(jobs);
servers.forEach(s=>s.close());
