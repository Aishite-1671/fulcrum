#!/bin/zsh
# Throwaway Chrome (port 9377, its own empty profile) and the test site (port 8377). sandbox.sh up | down
S=${0:A:h:h}/state; mkdir -p $S/profile $S/old
case $1 in
up)
  node ${0:A:h}/server.mjs 8377 >$S/server.log 2>&1 &! ; echo $! > $S/server.pid
  "${CHROME:-/Applications/Google Chrome.app/Contents/MacOS/Google Chrome}" --no-startup-window --remote-debugging-port=9377 \
    --user-data-dir=$S/profile --no-first-run --no-default-browser-check --disable-backgrounding-occluded-windows \
    --disable-renderer-backgrounding --disable-background-timer-throttling >$S/chrome.log 2>&1 &! ; echo $! > $S/chrome.pid
  for i in {1..40}; do curl -sf -m 1 127.0.0.1:9377/json/version >/dev/null && break; sleep 0.25; done
  node --input-type=module -e 'const v=await(await fetch("http://127.0.0.1:9377/json/version")).json();const w=new WebSocket(v.webSocketDebuggerUrl);w.onopen=()=>w.send(JSON.stringify({id:1,method:"Target.createTarget",params:{url:"http://127.0.0.1:8377/static",newWindow:true,background:true}}));w.onmessage=()=>process.exit()'
  sleep 1 ;;
down) for p in chrome server; do [[ -f $S/$p.pid ]] && kill $(<$S/$p.pid) 2>/dev/null; done ;;
*) echo "usage: sandbox.sh up | down"; exit 2 ;;
esac
