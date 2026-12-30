const WS_READY_STATE_OPEN = 1;
const CF_FALLBACK_IPS = ['ProxyIP.CMLiussss.net'];// cm维护

// 复用 TextEncoder，避免重复创建
const encoder = new TextEncoder();

import { connect } from 'cloudflare:sockets';

export default {
  async fetch(request, env, ctx) {
    try {
      const token = 'jmrx';
      const upgradeHeader = request.headers.get('Upgrade');

      if (!upgradeHeader || upgradeHeader.toLowerCase() !== 'websocket') {
        return new URL(request.url).pathname === '/'
          ? new Response('WebSocket Proxy Server', { status: 200 })
          : new Response('Expected WebSocket', { status: 426 });
      }

      if (token && request.headers.get('Sec-WebSocket-Protocol') !== token) {
        return new Response('Unauthorized', { status: 401 });
      }

      const [client, server] = Object.values(new WebSocketPair());
      server.binaryType = "arraybuffer";
      server.accept();
      const flow = request.headers.get("X-Ew-Flow") === "1";

      const noFallback = request.headers.get("X-Ew-No-Fallback") === "1";
      const report = request.headers.get("X-Ew-Route") === "1";
      handleSession(server, flow, noFallback, report, env?.EW_FALLBACK_HOSTS).catch(() => server.close());

      const responseInit = {
        status: 101,
        webSocket: client, headers: flow ? {"X-Ew-Flow": "1"} : {}
      };

      if (noFallback) responseInit.headers["X-Ew-No-Fallback"] = "1";
      if (token) {
        responseInit.headers['Sec-WebSocket-Protocol'] = token;
      }

      return new Response(null, responseInit);

    } catch (err) {
      return new Response(err.toString(), { status: 500 });
    }
  },
};

const WINDOW = 4 * 1024 * 1024;

async function bounded(promise, ms) {
  let timer;
  try {
    return await Promise.race([promise, new Promise((_, reject) => {
      timer = setTimeout(() => reject(new Error('timeout')), ms);
    })]);
  } finally {
    clearTimeout(timer);
  }
}

// Passive TCP health per isolate. Only operator-configured hosts are eligible.
const unhealthy = new Map();
function fallbackHosts(config, port) {
  if (!config?.trim()) return CF_FALLBACK_IPS;
  const hosts = [...new Set(config.toLowerCase().split(',').map(h => h.trim()).filter(Boolean))];
  if (!hosts.length || hosts.length > 3 || hosts.some(h => h.length > 253 ||
      h.split('.').some(label => !/^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(label))))
    throw new Error('invalid fallback configuration');
  const now = Date.now();
  const ready = hosts.filter(h => (unhealthy.get(h + ':' + port) || 0) <= now);
  // Keep one last-resort attempt when all hosts are cooling down.
  return ready.length ? ready : [hosts.reduce((a,b) =>
    unhealthy.get(a + ':' + port) <= unhealthy.get(b + ':' + port) ? a : b)];
}

function penalize(key) {
  if (!key) return;
  if (unhealthy.size >= 256) unhealthy.delete(unhealthy.keys().next().value);
  unhealthy.set(key, Date.now() + 60000);
}

async function handleSession(ws, flow, noFallback = false, report = false, config) {
  let healthKey;
  let state = 'init', socket, writer, reader;
  let pending = 0, delivered = 0, queued = 0, wake;
  let tail = Promise.resolve();
  let clientHello;

  function dispose() {
    try { reader?.releaseLock(); } catch {}
    try { writer?.releaseLock(); } catch {}
    try { socket?.close().catch(() => {}); } catch {}
    socket = writer = reader = null;
  }

  function finish(err) {
    if (state === 'closed') return;
    state = 'closed';
    wake?.();
    dispose();
    if (ws.readyState === WS_READY_STATE_OPEN) {
      try { ws.send(err ? 'ERROR:' + err.message : 'CLOSE'); } catch {}
    }
    try { ws.close(1000, 'Server closed'); } catch {}
  }

  async function download() {
    let view;
    try {
      reader = socket.readable.getReader({mode: 'byob'});
      view = new Uint8Array(65536);
    } catch {
      reader = socket.readable.getReader();
    }
    let hint;
    let firstRead = true;
    let minimum = 1;
    while (state === 'open') {
      const {done, value} = await (minimum > 1 ? reader.readAtLeast(minimum, view) : reader.read(view));
      if (done || state !== 'open') {
        if (firstRead && state === 'open' && clientHello) penalize(healthKey);
        return finish();
      }
      // send() snapshots the bytes. Reuse the returned (possibly transferred) buffer.
      if (firstRead) {
        firstRead = false;
        if (clientHello && view && typeof reader.readAtLeast === 'function' &&
            value.length >= 6 && value[0] === 22 && value[1] === 3 && value[5] === 2)
          hint = recordHint();
      }
      if (hint) minimum = hint(value);
      const size = value.byteLength;
      if (view) view = size === 65536 ? value : new Uint8Array(value.buffer);
      if (!flow || (size <= 65536 && pending + size <= WINDOW)) {
        if (flow) pending += size;
        ws.send(value);
        continue;
      }
      for (let pos = 0; pos < size;) {
        const chunk = size <= 65536 ? value : value.subarray(pos, pos + 65536);
        while (pending + chunk.byteLength > WINDOW) {
          await bounded(new Promise(resolve => { wake = resolve; }), 30000);
          if (state !== 'open') return;
        }
        pending += chunk.byteLength;
        ws.send(chunk);
        pos += chunk.byteLength;
      }
    }
  }

  async function open(data) {
    const sep = data.indexOf('|', 8);
    if (sep < 0) throw new Error('invalid CONNECT');
    const addr = data.slice(8, sep);
    const colon = addr.lastIndexOf(':');
    const host = addr.slice(0, colon).replace(/^\[|\]$/g, '');
    const port = Number(addr.slice(colon + 1));
    if (colon < 1 || !Number.isInteger(port) || port < 1 || port > 65535)
      throw new Error('invalid target');
    const pool = noFallback ? [] : fallbackHosts(config, port);
    const attempts = [host, ...pool];
    const deadline = Date.now() + 9000;
    let route = 'origin';
    for (let i = 0; i < attempts.length; i++) {
      const hostname = attempts[i];
      const remaining = deadline - Date.now();
      if (remaining <= 0) throw new Error('connect timeout');
      try {
        socket = connect({hostname, port});
        socket.closed?.catch(() => {});
        await bounded(socket.opened, Math.min(4500, remaining));
        if (state === 'closed') return;
        writer = socket.writable.getWriter();
        if (i && config?.trim()) healthKey = hostname + ':' + port;
        if (i) route = i === 1 ? 'fallback' : 'fallback-retry';
        break;
      } catch (err) {
        dispose();
        if (state === 'closed') return;
        if (i === 0) {
          if (attempts.length === 1 || !/proxy request|cannot connect|cloudflare/i.test(err.message))
            throw err;
        } else {
          if (!/timeout|reset|temporarily unavailable|connection refused/i.test(err.message))
            throw err;
          if (config?.trim()) penalize(hostname + ':' + port);
          if (Date.now() + 500 >= deadline) throw err;
          if (i === attempts.length - 1) {
            if (i !== 1 || config?.trim()) throw err;
            attempts.push(hostname);
          }
        }
      }
    }
    // Legacy clients may include the first request in CONNECT.
    const first = data.slice(sep + 1);
    if (first) {
      const bytes = first.startsWith('base64:')
        ? Uint8Array.from(atob(first.slice(7)), c => c.charCodeAt(0))
        : encoder.encode(first);
      if (bytes.length) await bounded(writer.write(bytes), 30000);
    }
    if (state === 'closed') return;
    state = 'open';
    ws.send(report ? 'CONNECTED:' + route : 'CONNECTED');
    download().catch(finish);
  }

  ws.addEventListener('message', ({data}) => {
    if (state === 'closed') return;
    if (data === 'CLOSE') return finish();
    if (state === 'init' && typeof data === 'string' && data.startsWith('CONNECT:')) {
      state = 'connecting';
      open(data).catch(finish);
      return;
    }
    if (state !== 'open') return finish(new Error('unexpected message'));
    if (flow && typeof data === 'string' && data.startsWith('ACK:')) {
      const n = Number(data.slice(4));
      if (!Number.isSafeInteger(n) || n <= 0 || n > pending)
        return finish(new Error('invalid ACK'));
      pending -= n;
      wake?.();
      wake = null;
      return;
    }
    const bytes = data instanceof ArrayBuffer ? new Uint8Array(data)
      : typeof data === 'string' && data.startsWith('DATA:') ? encoder.encode(data.slice(5)) : null;
    if (!bytes) return finish(new Error('invalid frame'));
    if (!bytes.length) return;
    if (clientHello === undefined) {
      clientHello = flow && bytes.length >= 6 && bytes[0] === 22 &&
        bytes[1] === 3 && bytes[2] <= 3 && bytes[5] === 1;
    }
    // Account for per-message overhead as well as payload bytes.
    const cost = bytes.length + 128;
    queued += cost;
    if (queued > WINDOW * 2) return finish(new Error('upload queue full'));
    tail = tail.then(async () => {
      if (state !== 'open') return;
      await bounded(writer.write(bytes), 30000);
      queued -= cost;
      if (flow && state === 'open') {
        delivered += bytes.length;
        if (delivered >= WINDOW / 8) {
          ws.send('ACK:' + delivered);
          delivered = 0;
        }
      }
    }).catch(finish);
  });
  ws.addEventListener('close', () => finish());
  ws.addEventListener('error', () => finish());
}

// Track only the public 5-byte TLS record header. Never wait for the next
// record: a complete short reply may be needed to unlock the next request.
function recordHint() {
  let left = 0, used = 0, high = 0, enabled = true;
  return bytes => {
    if (!enabled) return 1;
    for (let i = 0; i < bytes.length;) {
      if (left) {
        const n = Math.min(left, bytes.length - i);
        i += n;
        left -= n;
        continue;
      }
      const b = bytes[i++];
      if ((used === 0 && (b < 20 || b > 23)) ||
          (used === 1 && b !== 3) || (used === 2 && b > 3)) {
        enabled = false;
        return 1;
      }
      if (used === 3) high = b;
      if (++used === 5) {
        left = high * 256 + b;
        used = 0;
        if (left > 18432) {
          enabled = false;
          return 1;
        }
      }
    }
    return left || 1;
  };
}
