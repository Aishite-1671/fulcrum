// Throwaway Chrome (port 9377, its own empty profile) and the test site (port 8377). node test/sandbox.mjs up | down
// Set CHROME to use another Chromium browser, CHROME_ARGS for extra switches.
import {spawn} from 'node:child_process'; import fs from 'node:fs'; import path from 'node:path'; import {fileURLToPath} from 'node:url';
const here = path.dirname(fileURLToPath(import.meta.url)), S = path.join(here, '..', 'state'), pids = path.join(S, 'pids.json'), sleep = ms => new Promise(r => setTimeout(r, ms));
const known = {darwin: ['/Applications/Google Chrome.app/Contents/MacOS/Google Chrome'], win32: ['C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe', 'C:\\Program Files (x86)\\Google\\Chrome\\Application\\chrome.exe'], linux: ['/usr/bin/google-chrome', '/usr/bin/google-chrome-stable', '/usr/bin/chromium', '/usr/bin/chromium-browser']}[process.platform] ?? [];
const start = (bin, args, log) => { const f = fs.openSync(path.join(S, log), 'w'), p = spawn(bin, args, {detached: true, stdio: ['ignore', f, f]}); p.unref(); return p.pid; };
if (process.argv[2] === 'up') {
  const chrome = process.env.CHROME ?? known.find(p => fs.existsSync(p)); if (!chrome) { console.error('Chrome not found, set CHROME'); process.exit(1); }
  fs.mkdirSync(path.join(S, 'profile'), {recursive: true}); fs.mkdirSync(path.join(S, 'old'), {recursive: true});
  const site = start(process.execPath, [path.join(here, 'server.mjs'), '8377'], 'server.log');
  const browser = start(chrome, ['--no-startup-window', '--remote-debugging-port=9377', '--user-data-dir=' + path.resolve(S, 'profile'), '--no-first-run', '--no-default-browser-check', '--disable-backgrounding-occluded-windows', '--disable-renderer-backgrounding', '--disable-background-timer-throttling', ...(process.env.CHROME_ARGS ?? '').split(' ').filter(Boolean)], 'chrome.log');
  fs.writeFileSync(pids, JSON.stringify([browser, site]));
  let v; for (let i = 0; i < 120 && !v; i++) { v = await fetch('http://127.0.0.1:9377/json/version').then(r => r.json(), () => null); if (!v) await sleep(250); }
  if (!v) { console.error('Chrome did not start'); process.exit(1); }
  const w = new WebSocket(v.webSocketDebuggerUrl); await new Promise(r => w.onopen = r);
  await new Promise(r => { w.onmessage = r; w.send(JSON.stringify({id: 1, method: 'Target.createTarget', params: {url: 'http://127.0.0.1:8377/static', newWindow: true, background: true}})); });
  await sleep(1000); console.log(v.Browser, 'ready'); process.exit();
} else if (process.argv[2] === 'down') { for (const p of JSON.parse(fs.readFileSync(pids))) try { process.kill(p); } catch {} fs.unlinkSync(pids); }
else { console.log('usage: sandbox.mjs up | down'); process.exit(2); }
