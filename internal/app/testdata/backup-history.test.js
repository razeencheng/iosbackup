'use strict';
const assert=require('node:assert/strict'),fs=require('node:fs'),path=require('node:path'),vm=require('node:vm');
const window={document:{addEventListener(){}},addEventListener(){}};
vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/backup-history.js'),'utf8'),{window,AbortController,console});
const api=window.IOSBKHistory;
window.IOSBKI18n={t:key=>key,has:()=>true};
assert.match(api.policyNotice({policy_operation:{state:'failed',phase:'import',error_code:'api.history_storage_permission'}}),/console\.historyPhase\.import.*api\.history_storage_permission/);
assert.equal(typeof api.policyNeedsConfirmation,'function');
assert.equal(api.policyNeedsConfirmation({preview:{previous:{enabled:true},policy:{enabled:true}},affected_count:0}),false);
assert.equal(api.policyNeedsConfirmation({preview:{previous:{enabled:false},policy:{enabled:true}},affected_count:0}),true);
assert.equal(api.policyNeedsConfirmation({preview:{previous:{enabled:true},policy:{enabled:true}},affected_count:1}),true);
assert.equal(api.policyNeedsConfirmation({}),true,'missing impact data must not skip confirmation');
(async()=>{
 for(const leave of [false,true]){
  const listeners={},calls=[],closed=[];let resolveSave;
  const host={document:{addEventListener:(name,fn)=>listeners[name]=fn,getElementById:()=>null,querySelector:()=>null},addEventListener(){},setTimeout(){return 1},clearTimeout(){},toast(){},IOSBKI18n:{t:key=>key,has:()=>true,message:()=>''},IOSBKConsole:{updateHistory(){},policyAccepted:u=>closed.push(u)},csrfFetch:async(url,options)=>{
   calls.push([url,options]);if(options.method==='PUT')return new Promise(resolve=>{resolveSave=resolve});
   return {ok:true,json:async()=>url.endsWith('/policy-preview')?{token:'confirmed-preview',affected_count:0,preview:{previous:{enabled:true},policy:{enabled:true},stores:{}}}:{policy:{enabled:true,count:3},points:[],unavailable_stores:[],total:0}};
  }};
  vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/backup-history.js'),'utf8'),{window:host,AbortController,console});
  host.IOSBKHistory.section('A','settings');await host.IOSBKHistory.refresh();
  listeners.click({target:{closest:()=>({dataset:{historyAction:'policy'}})}});
  await new Promise(setImmediate);assert.equal(closed.length,0,'editing stays open until server acceptance');
  const save=calls.find(([,options])=>options.method==='PUT');assert.equal(JSON.parse(save[1].body).token,'confirmed-preview','skipping a dialog must still send the server preview token');
  if(leave)host.IOSBKHistory.section('B','settings');
  resolveSave({ok:true,json:async()=>({operation:{id:'policy-A',state:'running'}})});
  await new Promise(setImmediate);assert.deepEqual(closed,leave?[]:['A'],'acceptance may only close its originating settings window');host.IOSBKHistory.hide();
 }
 console.log('no-impact policy save preserves preview validation and origin-specific acceptance');
})().catch(e=>{console.error(e);process.exitCode=1});
assert.equal(typeof api.pointChecks,'function','history checks need separate completed and attempted results');
const passed={scope:'manifest',state:'passed',checked_at:'2026-10-30T01:00:00Z'},cancelled={scope:'manifest',state:'unavailable',reason:'cancelled',checked_at:'2026-10-31T01:00:00Z'};
assert.equal(api.pointChecks({review:passed,review_attempt:cancelled}).primary,passed);
assert.equal(api.pointChecks({review:passed,review_attempt:cancelled}).attempt,cancelled);
const issues={...cancelled,state:'issues',reason:'missing_objects'};
assert.equal(api.pointChecks({review:passed,review_attempt:issues}).primary,issues,'new completed issues must override an older pass');
(async()=>{
 for(const [canDownload,leave] of [[true,false],[false,false],[true,true]]){
  const listeners={},frame={src:''},point='a'.repeat(32),requests=[];let finishExport;
  const host={document:{activeElement:{isConnected:true},addEventListener(type,fn){listeners[type]=fn;},getElementById:id=>id==='historyDownloadFrame'?frame:null,querySelector(){return null;}},addEventListener(){},setTimeout(){return 1;},clearTimeout(){},IOSBKI18n:{t:key=>key,has:()=>true,message:()=>''},IOSBKConsole:{updateHistory(){},pointDrawer(){}},csrfFetch:async(url,options)=>{requests.push(url);if(leave&&url.endsWith('/exports'))await new Promise(resolve=>{finishExport=resolve;});return {ok:true,json:async()=>url.endsWith('/exports')?{id:'export-1',point_id:point,state:'ready',can_download:canDownload}:{policy:{enabled:true,count:3},points:[{id:point,can_export:true}],unavailable_stores:[],total:1}};}};
  vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/backup-history.js'),'utf8'),{window:host,AbortController,console});
  host.IOSBKHistory.section('A','backups');await host.IOSBKHistory.refresh();
  listeners.click({target:{closest(){return {dataset:{historyAction:'select',point}};}}});
  listeners.click({target:{closest(){return {dataset:{historyAction:'export'}};}}});
  if(leave){host.IOSBKHistory.hide();finishExport();}
  await new Promise(setImmediate);
  assert.ok(requests.includes('/api/backup-point/'+point+'/exports'));
  assert.equal(frame.src,'','preparing a detail export never starts an invisible row download');
  host.IOSBKHistory.hide();
 }
 console.log('detail exports prepare sessions without an invisible row download');
})().catch(e=>{console.error(e);process.exitCode=1});
(async()=>{
 const listeners={},notices=[];let state='interrupted';
 const host={document:{addEventListener(type,fn){listeners[type]=fn;},getElementById(){return null;},querySelector(){return null;}},addEventListener(){},setTimeout(){return 1;},clearTimeout(){},toast:key=>notices.push(key),IOSBKI18n:{t:key=>key,has:()=>true,message:()=>''},csrfFetch:async(url)=>({ok:true,json:async()=>url.endsWith('/policy-retry')?{operation:{id:'policy-1',state:'running'}}:{policy:{enabled:true,count:3},policy_operation:{id:'policy-1',state},can_retry_policy:state==='interrupted',points:[],unavailable_stores:[],total:0}})};
 vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/backup-history.js'),'utf8'),{window:host,AbortController,console});
 host.IOSBKHistory.section('A','settings');await host.IOSBKHistory.refresh();
 listeners.click({target:{closest(){return {dataset:{historyAction:'retryPolicy'}};}}});
 await new Promise(setImmediate);state='succeeded';await host.IOSBKHistory.refresh();await host.IOSBKHistory.refresh();
 assert.equal(notices.filter(key=>key==='bset.saved').length,1,'completion must be acknowledged once, not just task acceptance');
 host.IOSBKHistory.hide();
 console.log('history policy reports saved after background completion');
})().catch(e=>{console.error(e);process.exitCode=1});
(async()=>{
 const listeners={},requests=[];
 const host={document:{addEventListener(type,listener){listeners[type]=listener;},getElementById(){return null;},querySelector(){return null;}},addEventListener(){},setTimeout(){return 1;},clearTimeout(){},
  IOSBKI18n:{t:key=>key,has:()=>true,message:()=>''},
  csrfFetch(url,options){requests.push([url,options.method,options.body]);return Promise.resolve({ok:true,json:async()=>({policy:{enabled:true,count:3},policy_operation:{state:'interrupted'},can_retry_policy:true,points:[],unavailable_stores:[],total:0})});}
 };
 vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/backup-history.js'),'utf8'),{window:host,AbortController,console});
 host.IOSBKHistory.section('A','settings');await host.IOSBKHistory.refresh();
 listeners.click({target:{closest(){return {dataset:{historyAction:'retryPolicy'}};}}});
 await new Promise(setImmediate);
 assert.ok(requests.some(([url,method,body])=>url==='/api/backup-history/A/policy-retry'&&method==='POST'&&body==='{}'),'retry resumes the saved policy without creating a new preview');
 host.IOSBKHistory.hide();
 console.log('history policy retry resumes only saved settings');
})().catch(e=>{console.error(e);process.exitCode=1});
(async()=>{
 async function deleteAfterNavigation(destination){
  const listeners={},closed=[],dialogs=[],first='a'.repeat(32),second='b'.repeat(32);
  let resolveDelete,deleted=false;
  const document={
   activeElement:{isConnected:true,focus(){}},
   addEventListener(type,listener){listeners[type]=listener;},
   getElementById(){return null;},querySelector(){return null;},
   createElement(tag){return {tag,dataset:{},children:[],classList:{add(){}},setAttribute(){},addEventListener(){},appendChild(child){this.children.push(child);},showModal(){dialogs.push(this);},close(){},remove(){},focus(){}};},
   body:{appendChild(){}}
  };
  const host={document,addEventListener(){},setTimeout(){return 1;},clearTimeout(){},
   IOSBKI18n:{t:key=>key,has:()=>true,message:()=>'',formatDate:value=>value},
   IOSBKConsole:{updateHistory(){},pointDrawer(){},closePoint(u){closed.push(['point',u]);},closeLayers(){closed.push(['all']);}},
   csrfFetch(url,options){
    if(options.method==='DELETE')return new Promise(resolve=>{resolveDelete=resolve;});
    return Promise.resolve({ok:true,json:async()=>({policy:{enabled:true,count:3},points:(deleted?[second]:[first,second]).map(id=>({id,revision:1})),unavailable_stores:[],logical_bytes:0,bytes_known:true,total:deleted?1:2})});
   }
  };
  vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/backup-history.js'),'utf8'),{window:host,AbortController,console});
  const history=host.IOSBKHistory;
  function click(action,point){const button={dataset:{historyAction:action,point},closest(){return this;}};listeners.click({target:button});}
  history.section('A','backups');await history.refresh();await history.navigate('A',first);
  click('delete');
  const confirmation=dialogs.at(-1);
  assert.ok(confirmation,'deletion must require confirmation');
  confirmation.children.at(-1).children.find(button=>button.dataset.historyAction==='dialogConfirm').onclick();
  await new Promise(setImmediate);
  assert.equal(typeof resolveDelete,'function','deletion must still be in flight while navigating');
  history.back();
  if(destination==='settings')history.section('A','settings');
  else click('select',second);
  deleted=true;resolveDelete({ok:true,json:async()=>({})});
  await new Promise(setImmediate);
  assert.deepEqual(closed,[],destination==='settings'?'a late deletion cannot close a settings window':'a late deletion cannot close another point on the same device');
  assert.equal(history.isPending(),false);
  history.hide();
 }
 await deleteAfterNavigation('settings');
 console.log('late deletion preserves the new settings window');
 await deleteAfterNavigation('point');
 console.log('late deletion preserves another point on the same device');
})().catch(e=>{console.error(e);process.exitCode=1});
(async()=>{
 const pending=[],drawers=[];
 const host={document:{addEventListener(){},getElementById(){return null}},addEventListener(){},setTimeout(){return 1},clearTimeout(){},IOSBKI18n:{t:k=>k,has:()=>true,message:()=>''},IOSBKConsole:{updateHistory(){},pointDrawer(u){drawers.push(u)}},csrfFetch(url,opts){return new Promise((resolve,reject)=>{pending.push({url,resolve});opts.signal.addEventListener('abort',()=>reject(Object.assign(Error('aborted'),{name:'AbortError'})),{once:true})})}};
 vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/backup-history.js'),'utf8'),{window:host,AbortController,console});
 host.IOSBKHistory.section('A','backups');const nav=host.IOSBKHistory.navigate('A','target');
 host.IOSBKHistory.section('A','settings');await new Promise(setImmediate);
 pending.at(-1).resolve({ok:true,json:async()=>({policy:{enabled:true,count:3},points:[{id:'target'}],unavailable_stores:[],logical_bytes:0,bytes_known:true,total:1})});
 await nav;assert.deepEqual(drawers,[],'late navigation cannot open a backup drawer over settings');
 console.log('same-device cross-section navigation remains cancelled');
})().catch(e=>{console.error(e);process.exitCode=1});
(async()=>{
 const views=[];const c=api.createController({get(){return Promise.resolve({policy:{enabled:true,count:3},points:[]})},render(v){views.push(v)},error(e){throw e}});
 await c.open('A');c.edit({enabled:false,count:12});c.discard('A');
 assert.equal(views.at(-1).draft.count,3);assert.equal(views.at(-1).draft.enabled,true);assert.equal(c.hasDirty(),false,'cancel discards the unsaved policy without changing the saved policy');
 c.close();console.log('history settings cancellation restores saved policy');
})().catch(e=>{console.error(e);process.exitCode=1});
(async()=>{
 let resolveA,calls=0;const views=[],errors=[];
 const c=api.createController({get(url){calls++;if(url.endsWith('/A'))return new Promise(r=>{resolveA=r});return Promise.resolve({udid:'B',policy:{enabled:true,count:3},points:[{id:'b'.repeat(32)},{id:'c'.repeat(32)}],total:2})},render(v){views.push(v)},error(e){errors.push(e)}});
 const old=c.open('A');c.refresh();assert.equal(calls,1,'deduplicate concurrent reads');await c.open('B');resolveA({udid:'A',policy:{count:1},points:[]});await old;assert.equal(views.at(-1).udid,'B');
 c.select('c'.repeat(32));c.edit({enabled:true,count:12});c.repaint();assert.equal(views.at(-1).selected,'c'.repeat(32));assert.equal(views.at(-1).draft.count,12);
 await c.refresh();assert.equal(views.at(-1).draft.count,12,'refresh cannot discard unsaved policy');c.close();await c.open('B');assert.equal(views.at(-1).selected,'c'.repeat(32));assert.equal(views.at(-1).draft.count,12,'return keeps draft');
 assert.equal(errors.length,0);console.log('history navigation ignores late results, deduplicates, preserves selection and unsaved edits');
})().catch(e=>{console.error(e);process.exitCode=1});
(async()=>{
 const views=[];const c=api.createController({get(url){return Promise.resolve({udid:url.split('/').pop(),policy:{enabled:true,count:3},points:[],next_offset:0})},render(v){views.push(v)},error(e){throw e}});
 await c.open('A');c.edit({enabled:true,count:7});await c.open('B');c.edit({enabled:true,count:12});c.saved('A');await c.refresh();assert.equal(views.at(-1).draft.count,12,'saving A cannot clear B draft');assert.equal(views.at(-1).dirty,true);await c.open('A');assert.equal(views.at(-1).dirty,false);console.log('policy completion is bound to the originating device');
})().catch(e=>{console.error(e);process.exitCode=1});
(async()=>{
 let shifted=false;const views=[],target='a'.repeat(32),first='b'.repeat(32);
 const c=api.createController({get(url){if(url.startsWith('/api/backup-point/'))return Promise.resolve({id:target});return Promise.resolve({policy:{count:3},points:shifted?[{id:first}]:[{id:target}],next_offset:0})},render(v){views.push(v)},error(e){throw e}});
 await c.open('A');c.select(target);shifted=true;await c.refresh();assert.equal(views.at(-1).selected,target,'new points cannot evict the selected point');console.log('selected point survives changes to the list window');
})().catch(e=>{console.error(e);process.exitCode=1});
(async()=>{
 for(const confirm of [true,false]){
  const listeners={},dialogs=[],requests=[],point='a'.repeat(32);
  const document={activeElement:{isConnected:true,focus(){}},addEventListener(k,fn){listeners[k]=fn;},getElementById(){return null;},querySelector(){return null;},createElement(tag){return {tag,dataset:{},children:[],classList:{add(){}},setAttribute(){},addEventListener(){},appendChild(child){this.children.push(child);},showModal(){dialogs.push(this);},close(){},remove(){},focus(){}};},body:{appendChild(){}}};
  const host={document,addEventListener(){},setTimeout(){return 1;},clearTimeout(){},IOSBKI18n:{t:(key,p)=>key+(p?' '+JSON.stringify(p):''),has:()=>true,message:()=>'',formatDate:x=>x},IOSBKConsole:{updateHistory(){},pointDrawer(){}},csrfFetch:async(url,options)=>{
   requests.push([url,options]);return {ok:true,json:async()=>url.includes('/pin-preview')?{token:'unpin-token',affected_count:1,points:[{id:point,completed_at:'2026-10-31T10:00:00Z'}]}:{policy:{enabled:true,count:2},points:[{id:point,revision:5,pinned:true}],unavailable_stores:[],total:1}};
  }};
  vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/backup-history.js'),'utf8'),{window:host,AbortController,console});
  host.IOSBKHistory.section('A','backups');await host.IOSBKHistory.refresh();await host.IOSBKHistory.navigate('A',point);
  listeners.click({target:{closest:()=>({dataset:{historyAction:'pin'}})}});
  await new Promise(setImmediate);
  const dialog=dialogs.at(-1);assert.ok(dialog,'unpin waits for an impact preview');
  assert.match(dialog.children[1].textContent,/2026-10-31/);assert.match(dialog.children[1].textContent,/"count":1/);
  dialog.children.at(-1).children.find(b=>b.dataset.historyAction===(confirm?'dialogConfirm':'dialogCancel')).onclick();
  await new Promise(setImmediate);
  const submitted=requests.find(([url])=>url.includes('/pin?'));assert.equal(!!submitted,confirm);
  if(submitted)assert.deepEqual(JSON.parse(submitted[1].body),{revision:5,pinned:false,token:'unpin-token'});
  host.IOSBKHistory.hide();
 }
 console.log('unpin confirms actual cleanup candidates and submits the matching preview token');
})().catch(e=>{console.error(e);process.exitCode=1});

// PR 2 封存状态文案、折叠清理渲染与二次确认请求验证
assert.equal(api.sealingNotice({sealing_operation:{state:'queued'}}),'history.sealing.queued');
assert.equal(api.sealingNotice({sealing_operation:{state:'running',phase:'syncing',scanned_files:120,synced_files:40}}),'history.sealing.syncing');
assert.equal(api.sealingNotice({sealing_operation:{state:'running',phase:'verifying',scanned_files:120,synced_files:80}}),'history.sealing.verifying');
assert.equal(api.sealingNotice({sealing_operation:{state:'running',phase:'publishing'}}),'history.sealing.publishing');
assert.equal(api.sealingNotice({sealing_operation:{state:'stopping'}}),'history.sealing.stopping');
assert.equal(api.sealingNotice({sealing_operation:{state:'paused'}}),'history.sealing.paused');
assert.equal(api.sealingNotice({sealing_operation:{state:'data_suspect'}}),'history.sealing.dataSuspect');
assert.equal(api.sealingNotice({sealing_operation:{state:'discarding'}}),'history.sealing.discarding');
assert.match(api.sealingNotice({sealing_operation:{state:'failed',error_code:'api.history_capacity'}}),/history\.sealing\.failed.*api\.history_capacity/);

(async()=>{
 function makeNode(tag){
  const node={tag,dataset:{},children:[],className:'',textContent:'',open:false,disabled:false,
   classList:{classes:new Set(),add(...c){c.forEach(x=>this.classes.add(x));},remove(...c){c.forEach(x=>this.classes.delete(x));},toggle(x,f){if(f===undefined){if(this.classes.has(x))this.classes.delete(x);else this.classes.add(x);}else if(f)this.classes.add(x);else this.classes.delete(x);},contains(x){return this.classes.has(x);}},
   setAttribute(){},addEventListener(){},appendChild(child){this.children.push(child);return child;},replaceChildren(){this.children=[];},
   querySelector(sel){
    if(sel==='details'){return this.children.find(c=>c.tag==='details')||null;}
    if(sel&&sel.startsWith('.')){
     const cls=sel.slice(1);
     const queue=this.children.slice();
     while(queue.length){const cur=queue.shift();if((cur.className||'').split(/\s+/).includes(cls))return cur;(cur.children||[]).forEach(c=>queue.push(c));}
    }
    return null;
   },
   showModal(){dialogs.push(this);},close(){},remove(){},focus(){}
  };
  return node;
 }
 function flatten(node){
  let out=[node];(node.children||[]).forEach(c=>{out=out.concat(flatten(c));});return out;
 }
 const listeners={},dialogs=[],requests=[],workId='b'.repeat(32);
 const sealingHost=makeNode('div');sealingHost.id='historySealing-A';
 let serverPayload={policy:{enabled:true,count:2},points:[],unavailable_stores:[],total:0,sealing_operation:{state:'running',phase:'syncing',work_id:workId,attempt_id:'att-1',scanned_files:50,synced_files:20,can_pause:true},can_pause_sealing:true,can_retry_sealing:false};
 const document={
  activeElement:{isConnected:true,focus(){}},
  addEventListener(k,fn){listeners[k]=fn;},
  getElementById(id){return id==='historySealing-A'?sealingHost:null;},
  querySelector(){return null;},
  createElement:makeNode,
  body:{appendChild(){}}
 };
 const host={document,addEventListener(){},setTimeout(){return 1;},clearTimeout(){},toast(){},
  IOSBKI18n:{t:(key,params)=>params?key+':'+JSON.stringify(params):key,has:()=>true,message:()=>'',getLocale:()=>'zh-CN',formatDate:x=>x},
  IOSBKConsole:{updateHistory(){}},
  csrfFetch:async(url,options)=>{requests.push([url,options&&options.method||'GET',options&&options.body||'']);return {ok:true,json:async()=>serverPayload};}
 };
 vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/backup-history.js'),'utf8'),{window:host,AbortController,console});

 // 1. running 态：只允许暂停，绝不展示清理按钮或折叠区；进度刷新原地更新文案，保留暂停按钮 DOM 引用（不丢焦点）。
 host.IOSBKHistory.section('A','backups');await host.IOSBKHistory.refresh();
 let nodes=flatten(sealingHost);
 const pauseBtnBefore=nodes.find(n=>n.dataset&&n.dataset.historyAction==='sealingPause');
 assert.ok(pauseBtnBefore,'running state shows pause button');
 assert.ok(!nodes.some(n=>n.dataset&&n.dataset.historyAction==='sealingDiscard'),'running state must never show discard');
 assert.ok(!nodes.some(n=>n.tag==='details'),'running state must not render fallback details');
 host.IOSBKHistory.syncSealing('A',{state:'running',phase:'syncing',work_id:workId,attempt_id:'att-1',scanned_files:50,synced_files:45,can_pause:true});
 const pauseBtnAfter=flatten(sealingHost).find(n=>n.dataset&&n.dataset.historyAction==='sealingPause');
 assert.strictEqual(pauseBtnAfter,pauseBtnBefore,'progress tick updates text in place without rebuilding pause button');
 assert.match(sealingHost.querySelector('.history-sealing-text').textContent,/45/,'progress text updates in place');

 // 2. paused 态：只有继续整理按钮，绝不展示清理按钮。
 host.IOSBKHistory.syncSealing('A',{state:'paused',work_id:workId,can_retry:true,can_discard:false});
 nodes=flatten(sealingHost);
 assert.ok(nodes.some(n=>n.dataset&&n.dataset.historyAction==='sealingRetry'),'paused state shows resume/retry button');
 assert.ok(!nodes.some(n=>n.dataset&&n.dataset.historyAction==='sealingDiscard'),'paused state must never show discard');

 // 3. failed 态：主按钮重试整理 + 折叠区兜底清理，同 work_id 重绘保留 <details open>，换 work_id 重新折叠。
 host.IOSBKHistory.syncSealing('A',{state:'failed',work_id:workId,error_code:'api.history_capacity',can_retry:true,can_discard:true});
 nodes=flatten(sealingHost);
 assert.ok(nodes.some(n=>n.dataset&&n.dataset.historyAction==='sealingRetry'),'failed state shows retry button');
 const details=nodes.find(n=>n.tag==='details');
 assert.ok(details,'failed state renders collapsed fallback details');
 assert.equal(details.open,false,'fallback starts collapsed');
 details.open=true;
 host.IOSBKHistory.syncSealing('A',{state:'failed',work_id:workId,error_code:'api.history_unavailable',can_retry:true,can_discard:true});
 assert.equal(flatten(sealingHost).find(n=>n.tag==='details').open,true,'re-render preserves open fallback details for same work_id');
 host.IOSBKHistory.syncSealing('A',{state:'failed',work_id:'c'.repeat(32),error_code:'api.history_unavailable',can_retry:true,can_discard:true});
 assert.equal(flatten(sealingHost).find(n=>n.tag==='details').open,false,'new work_id starts with collapsed fallback details');

 // 3b. 历史接口返回 busy=true 且省略 discardable_work_id 时，绝不能从 op.can_discard 复活清理/重试按钮；
 // SSE 收到解忙后的 can_discard=true / can_retry=true 时必须立即恢复按钮，不依赖下一次轮询。
 serverPayload={policy:{enabled:true,count:2},points:[],unavailable_stores:[],total:0,busy:true,sealing_operation:{state:'failed',work_id:workId,error_code:'api.history_unavailable',can_retry:true,can_discard:true},can_pause_sealing:false,can_retry_sealing:false};
 await host.IOSBKHistory.refresh();
 nodes=flatten(sealingHost);
 assert.ok(!nodes.some(n=>n.dataset&&n.dataset.historyAction==='sealingDiscard'),'busy history response hides discard button');
 assert.ok(!nodes.some(n=>n.dataset&&n.dataset.historyAction==='sealingRetry'),'busy history response hides retry button');
 host.IOSBKHistory.syncSealing('A',{state:'failed',work_id:workId,error_code:'api.history_unavailable',can_retry:true,can_discard:true});
 nodes=flatten(sealingHost);
 assert.ok(nodes.some(n=>n.dataset&&n.dataset.historyAction==='sealingDiscard'),'SSE unbusy immediately restores discard button');
 assert.ok(nodes.some(n=>n.dataset&&n.dataset.historyAction==='sealingRetry'),'SSE unbusy immediately restores retry button');
 serverPayload={policy:{enabled:true,count:2},points:[],unavailable_stores:[],total:0,busy:false,sealing_operation:{state:'data_suspect',work_id:workId,error_code:'api.history_sealing_writeback_failed',can_retry:false,can_discard:true},can_pause_sealing:false,can_retry_sealing:false,discardable_work_id:workId};
 await host.IOSBKHistory.refresh();

 // 4. data_suspect 态（方案 B）：无重试按钮，仅展示主清理按钮并走二次确认 DELETE。
 host.IOSBKHistory.syncSealing('A',{state:'data_suspect',work_id:workId,error_code:'api.history_sealing_writeback_failed',can_retry:false,can_discard:true});
 nodes=flatten(sealingHost);
 assert.ok(!nodes.some(n=>n.dataset&&n.dataset.historyAction==='sealingRetry'),'data_suspect must not show retry');
 assert.ok(!nodes.some(n=>n.tag==='details'),'data_suspect elevates discard directly without hidden fallback');
 const discardBtn=nodes.find(n=>n.dataset&&n.dataset.historyAction==='sealingDiscard');
 assert.ok(discardBtn,'data_suspect shows discard button');

 listeners.click({target:{closest:()=>discardBtn}});
 await new Promise(setImmediate);
 const confirmDialog=dialogs.at(-1);
 assert.ok(confirmDialog,'discard requires confirmation dialog');
 confirmDialog.children.at(-1).children.find(b=>b.dataset.historyAction==='dialogConfirm').onclick();
 await new Promise(setImmediate);
 const delReq=requests.find(([url,method])=>method==='DELETE'&&url.endsWith('/sealing/'+workId));
 assert.ok(delReq,'confirmed discard sends DELETE /sealing/{work_id}');
 assert.deepEqual(JSON.parse(delReq[2]),{confirm:workId});

 host.IOSBKHistory.hide();
 console.log('sealing banner enforces zero-choice normal flow, collapsed failure fallback, and Plan B data_suspect discard');
})().catch(e=>{console.error(e);process.exitCode=1});
