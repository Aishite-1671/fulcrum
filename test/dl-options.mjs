// Which way of refusing downloads works on our tab and leaves other tabs alone? A fresh tab for every measurement.
import fs from 'node:fs'; import os from 'node:os'; import path from 'node:path'; import {fileURLToPath} from 'node:url';
const v=await(await fetch('http://127.0.0.1:9377/json/version')).json(), w=new WebSocket(v.webSocketDebuggerUrl), D=path.join(os.homedir(),'Downloads')+path.sep; let n=0; const wait={}, mode={};
await new Promise(r=>w.onopen=r); const sleep=ms=>new Promise(r=>setTimeout(r,ms));
const call=(method,params={},sessionId)=>new Promise(r=>{const id=++n;wait[id]=r;w.send(JSON.stringify({id,method,params,sessionId}))});
const rule={name:'Content-Security-Policy',value:'sandbox allow-scripts allow-same-origin allow-forms'};
w.onmessage=async e=>{const m=JSON.parse(e.data); if(m.id)return wait[m.id]?.(m); if(m.method!=='Fetch.requestPaused')return; const p=m.params,s=m.sessionId,h=[...p.responseHeaders,rule];
 if(mode[s]==='continueResponse'){const r=await call('Fetch.continueResponse',{requestId:p.requestId,responseCode:200,responseHeaders:h},s);if(r.error)console.log(r.error.message);}
 else{const b=(await call('Fetch.getResponseBody',{requestId:p.requestId},s)).result;const r=await call('Fetch.fulfillRequest',{requestId:p.requestId,responseCode:200,responseHeaders:h,body:b.base64Encoded?b.body:btoa(b.body)},s);if(r.error)console.log(r.error.message);}};
const tab=async(url,setup)=>{const t=(await call('Target.createTarget',{url:'about:blank',background:true})).result.targetId,s=(await call('Target.attachToTarget',{targetId:t,flatten:true})).result.sessionId;await setup?.(s);await call('Page.navigate',{url},s);return t;};
const got=k=>{const f=fs.readdirSync(D).filter(x=>x.startsWith('ff-test-evil-'+k));for(const x of f)fs.renameSync(D+x,fileURLToPath(new URL('../state/old/'+x,import.meta.url)));return f.length?'SAVED':'blocked';};
const U='http://127.0.0.1:8377/dl?n=', opt={none:null,'server header':null,
 'setDownloadBehavior':s=>call('Page.setDownloadBehavior',{behavior:'deny'},s),
 continueResponse:async s=>{mode[s]='continueResponse';await call('Fetch.enable',{patterns:[{resourceType:'Document',requestStage:'Response'}]},s);},
 fulfillRequest:async s=>{mode[s]='fulfill';await call('Fetch.enable',{patterns:[{resourceType:'Document',requestStage:'Response'}]},s);}};
let i=0; for(const [k,f] of Object.entries(opt)){const a='a'+process.pid+i,b='b'+process.pid+i,c='c'+process.pid+i;i++;
 const t1=await tab(U+a+(k==='server header'?'&csp':''),f);await sleep(900);const t2=await tab(U+b);await sleep(900);const r1=got(a),r2=got(b);await call('Target.closeTarget',{targetId:t1});const t3=await tab(U+c);await sleep(900);
 console.log(k.padEnd(20),'our tab:',r1.padEnd(8),'| another tab meanwhile:',r2.padEnd(8),'| another tab after:',got(c));for(const t of [t2,t3])await call('Target.closeTarget',{targetId:t});}
process.exit();
