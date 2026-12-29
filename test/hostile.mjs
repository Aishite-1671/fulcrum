// A fake "browser" that answers fulcrum with garbage. It must exit by itself: no crash signal, no hang.
import net from 'node:net'; import {spawn} from 'node:child_process'; import {fileURLToPath} from 'node:url';
const FF = fileURLToPath(new URL('../bin/fulcrum' + (process.platform === 'win32' ? '.exe' : ''), import.meta.url)); let mode, seed = 1;
const rnd = n => { seed = (seed * 1103515245 + 12345) & 0x7fffffff; return seed % n; }, bytes = n => Buffer.from(Array.from({length: n}, () => rnd(256)));
const frame = (b, op = 1) => { b = Buffer.from(b); const h = b.length < 126 ? Buffer.from([128 | op, b.length]) : Buffer.from([128 | op, 126, b.length >> 8, b.length & 255]); return Buffer.concat([h, b]); };
const http = (b, len = Buffer.byteLength(b)) => `HTTP/1.1 200 OK\r\nContent-Length: ${len}\r\n\r\n${b}`;
const junk = [null, -1, 1e308, 9223372036854775807, '', 'x', [], {}, [[]], {a: null}, true, '\ud800', '../../x', '\u001b[2J'];
const evs = ['Network.requestWillBeSent', 'Network.responseReceived', 'Network.dataReceived', 'Network.loadingFinished', 'Page.frameNavigated', 'Fetch.requestPaused', 'Page.javascriptDialogOpening'];
const pick = a => a[rnd(a.length)], obj = () => Object.fromEntries(['requestId', 'type', 'frameId', 'response', 'frame', 'resourceType', 'responseStatusCode', 'responseHeaders', 'dataLength'].map(k => [k, rnd(3) ? pick(junk) : k === 'response' ? {headers: {'content-length': pick(['-5', '9223372036854775807', '99999999999999999999', 'x', '3'])}, mimeType: pick(junk), status: pick(junk)} : 'r']));
const reply = (m, s) => { const id = m.id, sessionId = m.sessionId;
  for (let i = 0; i < 3; i++) s.write(frame(JSON.stringify({method: pick(evs), params: obj(), sessionId: 'S'})));
  const ok = {'Target.createTarget': {targetId: 'r'}, 'Target.attachToTarget': {sessionId: 'S'}, 'Runtime.evaluate': {result: {value: pick([...junk, [true, '1:1', true], [true, 5, 'x'], {t: 5, n: -9, title: {}, url: []}])}}}[m.method] ?? {};
  s.write(frame(JSON.stringify(rnd(8) ? {id, sessionId, result: ok} : {id, result: pick(junk), error: pick(junk)}))); };
const srv = net.createServer(s => { s.on('error', () => {}); let up = false, buf = Buffer.alloc(0); s.on('data', d => { buf = Buffer.concat([buf, d]);
  if (!up) { const q = buf.toString('latin1'); if (!q.includes('\r\n\r\n')) return; buf = Buffer.alloc(0);
    if (mode === 'http') return s.end(pick([bytes(500), 'HTTP/1.1 200 OK\r\n\r\n', http('[', 1), http('{}', -5), http('{}', '99999999999999999999'), http('{}', 9e9), 'HTTP/1.1 200 OK\r\n' + 'a'.repeat(70000), http('['.repeat(5000)), http('[1,null,{"type":"page","id":5}]'), http('{"webSocketDebuggerUrl":"ws://evil.example/devtools/browser/x\\r\\nX: y"}'), http('{"webSocketDebuggerUrl":7}')]));
    if (q.includes('/json/list')) return s.write(http('[{"type":"page","id":"ABCDEF","title":"t","url":"u"},{"type":"page","id":"../../x\\r\\n"}]'));
    if (q.includes('/json/version')) return s.write(http('{"webSocketDebuggerUrl":"ws://evil.example/devtools/browser/x"}'));
    up = true; s.write('HTTP/1.1 101 X\r\n\r\n');
    if (mode === 'frames') s.write(pick([bytes(2000), Buffer.from([129, 127, 255, 255, 255, 255, 255, 255, 255, 255]), Buffer.from([129, 127, 0, 0, 0, 0, 3, 255, 255, 255]), Buffer.from([1, 1, 65, 0, 1, 66]), Buffer.from([129, 254, 1]), frame(bytes(300)), frame('null'), frame('['.repeat(3000)), frame('x', 9), frame('', 8)]));
    return; }
  while (buf.length >= 6) { let l = buf[1] & 127, o = 2; if (l === 126) { l = buf.readUInt16BE(2); o = 4; } else if (l === 127) { l = Number(buf.readBigUInt64BE(2)); o = 10; } if (buf.length < o + 4 + l) return;
    const k = buf.subarray(o, o + 4), b = Buffer.from(buf.subarray(o + 4, o + 4 + l)); for (let i = 0; i < l; i++) b[i] ^= k[i & 3]; buf = buf.subarray(o + 4 + l); if (mode === 'cdp') try { reply(JSON.parse(b), s); } catch {} } }); });
await new Promise(r => srv.listen(0, '127.0.0.1', r)); const port = String(srv.address().port); let n = 0, bad = 0; const codes = {};
for (mode of ['http', 'frames', 'cdp']) await Promise.all(Array.from({length: 6}, async () => { for (let i = 0; i < 100; i++) { const a = pick([['ls'], ['read', 'http://a.b/'], ['--json', 'read', 'http://a.b/', 'http://c.d/'], ['js', 'ABCDEF', '1'], ['read', 'ABCDEF']]);
  const t = performance.now(), [c, sig, o] = await new Promise(r => { let o = ''; const p = spawn(FF, ['--port', port, '--timeout', '300', ...a]); p.stdout.on('data', d => o += d); p.stderr.on('data', d => o += d); const k = setTimeout(() => p.kill('SIGKILL'), 8000); p.on('close', (c, s) => { clearTimeout(k); r([c, s, o]); }); });
  n++; codes[mode + ':' + (sig ?? c)] = (codes[mode + ':' + (sig ?? c)] ?? 0) + 1; if (sig || o.includes('\u001b')) { if (bad++ < 5) console.log('BAD', mode, a.join(' '), sig ?? 'escape leaked', Math.round(performance.now() - t) + 'ms', o.slice(0, 300)); } } }));
console.log(`${n} hostile runs, ${bad} bad`, JSON.stringify(codes)); process.exit(bad ? 1 : 0);
