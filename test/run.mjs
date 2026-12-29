// Runs fulcrum against the sandbox Chrome, 4 cases at a time. After each group the set of open tabs must be unchanged.
import {spawn, spawnSync} from 'node:child_process';
import fs from 'node:fs'; import os from 'node:os'; import path from 'node:path'; import {fileURLToPath} from 'node:url';
const WIN = process.platform === 'win32', FF = fileURLToPath(new URL('../bin/fulcrum' + (process.platform === 'win32' ? '.exe' : ''), import.meta.url)), B = 'http://127.0.0.1:8377', P = ['--port', '9377'];
const exec = (bin, a, input) => new Promise(done => { const t = performance.now(), o = [], e = [], p = spawn(bin, a); p.stdin.end(input); p.stdout.on('data', d => o.push(d)); p.stderr.on('data', d => e.push(d)); p.on('close', c => done({c, o: Buffer.concat(o) + '', e: Buffer.concat(e) + '', ms: performance.now() - t})); });
const run = (...a) => exec(FF, [...P, ...a]), raw = (...a) => exec(FF, a);
const tabs = async () => (await (await fetch('http://127.0.0.1:9377/json/list')).json()).filter(t => t.type === 'page').map(t => t.id).sort().join();
let ok = 0, bad = 0; const before = await tabs();
let jobs = [];
const t = (name, f) => { jobs.push([name, f]); };
const flush = async (group, n = 4) => { const todo = jobs; jobs = [];
  await Promise.all(Array.from({length: n}, async () => { for (let j; j = todo.shift();) { let m; try { m = await j[1](); } catch (e) { m = e.message; } if (m) { bad++; console.log('FAIL', j[0], '-', m); } else { ok++; console.log('ok  ', j[0]); } } }));
  let now; for (let i = 0; i < 30 && (now = await tabs()) !== before; i++) await new Promise(r => setTimeout(r, 100));   // Chrome closes tabs a moment after confirming
  if (now !== before) { bad++; console.log('FAIL', group, '- tabs left open or lost'); } else { ok++; console.log('ok  ', group, 'left no tabs'); } };
const background = async url => { const w = new WebSocket((await (await fetch('http://127.0.0.1:9377/json/version')).json()).webSocketDebuggerUrl); await new Promise(r => w.onopen = r);
  return new Promise(r => { w.onmessage = e => { w.close(); r(JSON.parse(e.data).result.targetId); }; w.send(JSON.stringify({id: 1, method: 'Target.createTarget', params: {url, background: true}})); }); };
const want = (r, c, ...s) => r.c !== c ? `exit ${r.c}, wanted ${c}: ${(r.e + r.o).slice(0, 300)}` : s.find(x => !(r.o + r.e).includes(x)) && `missing ${s}: ${(r.o + r.e).slice(0, 200)}`;
const u = p => B + p, rd = (...a) => run('read', ...a);

for (const [p, s] of Object.entries({static: 'SENTINEL-STATIC', article: 'SENTINEL-ARTICLE', spa: 'SENTINEL-API', chain: 'chained SENTINEL-API', raf: 'SENTINEL-RAF', onload: 'SENTINEL-API', refresh: 'SENTINEL-API', sse: 'SENTINEL-SSE', big: 'SENTINEL-BIG', alert: 'SENTINEL-ALERT', unload: 'SENTINEL-UNLOAD', json: 'SENTINEL-JSON', redirect: 'SENTINEL-STATIC', jsredirect: 'SENTINEL-STATIC', emoji: '👩‍👩‍👧 café 日本語 مرحبا'}))
  t('read /' + p, async () => want(await rd(u('/' + p)), 0, s));
t('late stylesheet respected', async () => { const r = await rd(u('/lazycss')); return want(r, 0, 'shown') || (r.o.includes('HIDDEN') && 'hidden text shown'); });
t('404 is labelled', async () => want(await rd(u('/404')), 0, 'SENTINEL-404', 'HTTP 404'));
t('long poll returns with a note', async () => want(await rd(u('/poll')), 3, 'SENTINEL-POLL', 'still open'));
t('ever-changing page returns with a note', async () => want(await rd(u('/ticker')), 3, 'SENTINEL-TICK', 'keeps changing'));
t('--wait-for catches timer content', async () => want(await run('--wait-for', '#late', 'read', u('/late')), 0, 'SENTINEL-LATE'));
t('--wait-for never appearing is partial', async () => want(await run('--timeout', '1500', '--wait-for', '#nope', 'read', u('/static')), 3, 'SENTINEL-STATIC', 'partial'));
t('--wait-for bad selector errors fast', async () => { const r = await run('--wait-for', 'a[', 'read', u('/static')); return want(r, 1, 'not a valid selector') || (r.ms > 3000 && 'slow'); });
t('data slower than 3 s is flagged, never passed off as complete', async () => want(await rd(u('/slowapi')), 3, 'still open'));
t('--wait-for gets data slower than 3 s', async () => want(await run('--wait-for', '#ok', 'read', u('/slowapi')), 0, 'SENTINEL-API'));
t('body the page ignores: quick when the length is known', async () => { const r = await rd(u('/chain')); return want(r, 0, 'chained') || (r.ms > 1500 && 'slow ' + r.ms); });
t('body the page ignores: flagged after 1 s when unknown', async () => { const r = await rd(u('/unread')); return want(r, 3, 'SENTINEL-UNREAD') || (r.ms > 2500 && 'slow ' + r.ms); });
t('--select', async () => { const r = await run('--select', 'h1', 'read', u('/static')); return want(r, 0, 'Hello') || (r.o.includes('SENTINEL') && 'not narrowed'); });
t('--select none is an error', async () => want(await run('--select', '.zz', 'read', u('/static')), 1, 'nothing matches'));
t('--select cannot inject script', async () => want(await run('--select', '");document.title="PWN";("', 'read', u('/static')), 1, 'not a valid selector'));
t('--max cuts and says so', async () => want(await run('--max', '50', 'read', u('/big')), 0, 'cut at 50 of'));
t('--lite', async () => want(await run('--lite', 'read', u('/article')), 0, 'SENTINEL-ARTICLE'));
t('--json is valid', async () => { const r = await run('--json', 'read', u('/evil'), u('/static')); const l = r.o.trim().split('\n').map(JSON.parse); return want(r, 0) || (l.length !== 2 && 'wrong count') || (l.some(x => !x.text) && 'no text'); });
t('endless script times out and closes', async () => { const r = await run('--timeout', '1500', 'read', u('/loop')); return want(r, 1, 'timed out') || (r.ms > 5000 && 'slow ' + r.ms); });
t('server never answers', async () => want(await run('--timeout', '1000', 'read', u('/never')), 1, 'timed out'));
t('connection reset', async () => want(await rd(u('/reset')), 1, 'ERR_'));
t('unknown host', async () => want(await rd('http://nope.invalid/'), 1, 'ERR_NAME_NOT_RESOLVED'));
t('one bad URL does not spoil the others', async () => { const r = await rd(u('/reset'), u('/static'), u('/spa')); return want(r, 1, 'SENTINEL-STATIC', 'SENTINEL-API', 'ERR_'); });
t('20 URLs at once', async () => { const r = await rd(...Array.from({length: 20}, (_, i) => u('/spa?' + i))); return want(r, 0) || (r.o.split('SENTINEL-API').length !== 21 && 'missing pages'); });
t('8 copies at the same time', async () => { const c = await Promise.all(Array.from({length: 8}, () => new Promise(r => { let o = ''; const p = spawn(FF, [...P, 'read', u('/spa')]); p.stdout.on('data', d => o += d); p.on('close', () => r(o)); }))); return c.some(o => !o.includes('SENTINEL-API')) && 'a copy failed'; });

await flush('page reads');

// security
t('terminal escapes, bidi, tag characters removed', async () => { const r = await rd(u('/evil')); return want(r, 0, 'A[31mBC') || (/[\u0000-\u0008\u000b-\u001f\u007f-\u009f\u202a-\u202e\u2066-\u2069]|[\u{E0000}-\u{E007F}]/u.test(r.o) && 'control characters leaked'); });
t('page cannot fake the end mark', async () => { const m = (await rd(u('/evil'))).o.match(/^--- (\w{8}) /)[1]; return m === '00000000' && 'guessable'; });
for (const x of ['file:///etc/passwd', 'chrome://settings', 'javascript:alert(1)', 'data:text/html,hi', 'view-source:http://a.b', 'ftp://a.b/c', 'http://', 'devtools://x/y'])
  t('refuses ' + x, async () => { const r = await rd(x); return r.c === 0 ? 'accepted' : /only http|neither/.test(r.e) ? '' : r.e; });
const dl = path.join(os.homedir(), 'Downloads'), ls = () => { try { return fs.readdirSync(dl).filter(f => f.includes('ff-test-evil')).length; } catch { return 0; } };
t('download refused, nothing written', async () => { const r = await rd(u('/download')); await new Promise(r => setTimeout(r, 500)); return want(r, 1, 'file download') || (ls() && 'file saved'); });
for (const p of ['dl-anchor', 'dl-blob', 'dl-frame', 'dl-nav']) t('page forcing a download: ' + p, async () => { const r = await run('--wait-for', '#never', '--timeout', '1500', 'read', u('/' + p)); return !r.o.includes('SENTINEL-DL') ? r.e : ls() && 'file saved'; });
t('page replacing built-in functions cannot change the text', async () => want(await rd(u('/tamper')), 0, 'SENTINEL-TAMPER'));
t('logins still work: cookies sent back, storage and origin intact', async () => { await rd(u('/cookie')); return want(await rd(u('/cookie')), 0, 'cookie:', 'sid=abc') || want(await rd(u('/store')), 0, 'STORE v true ' + B); });
for (const [p, w] of Object.entries({latin1: 'café SENTINEL', metacharset: 'café SENTINEL', gzip: 'zipped café SENTINEL', br: 'zipped café SENTINEL', empty: '| '})) t('page body /' + p, async () => want(await rd(u('/' + p)), 0, w));
t('download from a frame of another site', async () => { const r = await run('--wait-for', '#never', '--timeout', '1500', 'read', u('/framed')); return want(r, 3, 'SENTINEL-FRAMED') || (ls() && 'file saved'); });
t('popups leave no tab', async () => want(await rd(u('/popup')), 0, 'SENTINEL-POPUP'));
t('js cleans every kind of result', async () => { for (const j of ['Symbol("\u001b[31mX")', 'Object.assign(()=>1,{})', 'throw "\u001b[31mX"', 'new Error("\u001b[31mX")', '({"\u001b[31m":"\u001b[31m"})']) { const r = await run('js', '~static', j); if ((r.o + r.e).includes('\u001b')) return 'escape leaked: ' + j; } });
t('zip refused', async () => want(await rd(u('/zip')), 1, 'not a text page'));
await flush('refusals');
t('other tabs can still download while fulcrum runs', async () => { const slow = run('--wait-for', '#never', '--timeout', '2000', 'read', u('/static')); await new Promise(r => setTimeout(r, 400));
  const id = await background(u('/dl?n=bystander')); await new Promise(r => setTimeout(r, 1000)); await fetch('http://127.0.0.1:9377/json/close/' + id); await slow;
  const f = path.join(dl, 'ff-test-evil-bystander.bin'), there = fs.existsSync(f); if (there) fs.unlinkSync(f); return !there && 'the other tab was blocked'; });
await flush('bystander');
// Node can only end a Windows process by force, so interrupts are tested on macOS and Linux.
if (!WIN) for (const sig of ['SIGINT', 'SIGTERM', 'SIGHUP']) for (const ms of [15, 60, 250])
  t(`${sig} after ${ms} ms closes the tabs`, () => new Promise(r => { const p = spawn(FF, [...P, 'read', u('/never'), u('/never'), u('/never')]); setTimeout(() => p.kill(sig), ms); p.on('close', () => r()); }));
if (process.platform === 'darwin') t('no network but localhost, no file writes (macOS sandbox)', () => { const r = spawnSync('/usr/bin/sandbox-exec', ['-p', '(version 1)(allow default)(deny network*)(allow network-outbound (remote ip "localhost:9377"))(deny file-write* (require-not (literal "/dev/null")))(deny process-exec*)(allow process-exec (literal "' + FF + '"))(deny process-fork)', FF, ...P, 'read', u('/spa')], {encoding: 'utf8'}); return want({c: r.status, o: r.stdout, e: r.stderr}, 0, 'SENTINEL-API'); });

if (!WIN) t('output closed early (as with | head) still closes the tabs', () => new Promise(r => { const p = spawn(FF, [...P, 'read', u('/big'), u('/spa'), u('/big?2'), u('/article')]); p.stdout.once('data', () => p.stdout.destroy()); p.on('close', () => r()); }));
if (!WIN) t('SIGINT at 40 random moments', async () => { await Promise.all(Array.from({length: 4}, async () => { for (let i = 0; i < 10; i++) await new Promise(r => { const p = spawn(FF, [...P, 'read', u('/spa'), u('/article')]); setTimeout(() => p.kill('SIGINT'), Math.random() * 300); p.on('close', r); }); })); });
await flush('interrupts');
t('no crash and no miss in 240 loads (regression: focus emulation sent with navigate)', async () => { let miss = 0; await Promise.all(Array.from({length: 4}, async () => { for (let i = 0; i < 15; i++) { const r = await rd(u('/static'), u('/raf'), u('/static?2'), u('/raf?2')); if (r.c || r.o.split('SENTINEL-').length !== 5) miss++; } })); return miss && miss + ' runs failed'; });
t('60 redirecting pages are never flagged as incomplete', async () => { const seen = []; for (let i = 0; i < 10; i++) { const r = await rd(...[0, 1, 2].flatMap(k => [u(`/refresh?${i}${k}`), u(`/jsredirect?${i}${k}`)])); if (r.c) seen.push((r.e + r.o).match(/\[.*?\]|fulcrum:.*/g)?.join() ?? r.c); } return seen.join(' | '); });
await flush('repeat loads', 1);

// open tabs
t('read ~tab', async () => want(await rd('~static'), 0, 'SENTINEL-STATIC'));
t('js returns value', async () => { const r = await run('js', '~static', '({a:[1,2],b:"x"})'); return r.o.trim() !== '{"a":[1,2],"b":"x"}' && r.o + r.e; });
for (const [js, w] of [['1+1', '2'], ['"s"', 's'], ['null', 'null'], ['undefined', 'undefined'], ['true', 'true'], ['NaN', 'NaN'], ['Promise.resolve(5)', '5'], ['10n', '10n'], ['"--x"', '--x'], ['"é".repeat(300000).length', '300000']])
  t('js ' + js, async () => { const r = await run('js', '~static', js); return r.o.trim() !== w && `got ${r.o}${r.e}`; });
t('js long script and 5 MB result', async () => { const r = await exec(FF, [...P, 'js', '~static', '-'], '/*' + 'x'.repeat(200000) + '*/"y".repeat(5e6)'); return r.o.length !== 5000001 && 'got ' + r.o.length + r.e; });
t('js throws', async () => want(await run('js', '~static', 'throw new Error("boom")'), 1, 'boom'));
t('js lone surrogate gives an answer, not a hang', async () => { const r = await run('js', '~static', '"a\\ud83d"'); return r.ms > 2000 && 'hang'; });
t('js endless promise times out', async () => want(await run('--timeout', '500', 'js', '~static', 'new Promise(()=>{})'), 1, 'timed out'));
t('unknown tab', async () => want(await rd('~zzz'), 1, 'no tab'));
t('short id refused', async () => want(await rd('ab'), 1, 'neither'));
t('dead port', async () => want(await raw('--port', '9399', 'ls'), 1, 'no browser'));
t('port that is not Chrome', async () => want(await raw('--port', '8377', 'ls'), 1, 'not a debug Chrome'));
t('bad options', async () => (await Promise.all(['--port 80 ls', '--port x ls', '--nope ls', 'read', 'js a', '--timeout', 'fly'].map(a => raw(...a.split(' '))))).map(r => r.c).some(c => c !== 2) && 'accepted');
await flush('open tab commands');
console.log(`\n${ok} passed, ${bad} failed`); process.exit(bad ? 1 : 0);
