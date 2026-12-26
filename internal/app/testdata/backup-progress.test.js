'use strict';
const assert=require('node:assert/strict'),fs=require('node:fs'),path=require('node:path'),vm=require('node:vm');
const {boot,dom,pageScript,catalogs,apiCatalog,root}=require('./i18n-test-helpers');
const app=boot(),ui=dom(app);
vm.runInContext(pageScript('index.html'),app.context);
ui.get('card-A').setAttribute('data-udid-card','A');
const initialKeys={'title':'progress.preparingTitle','subtitle':'progress.preparingSubtitle','status-title':'progress.preparingTitle','status-hint':'progress.preparingHint'};
Object.entries(initialKeys).forEach(([suffix,key])=>ui.get('bkprogress-'+suffix+'-A').setAttribute('data-i18n',key));
const writes=[];
for(const suffix of ['title','subtitle','status-title','status-hint','activity']) {
 const node=ui.get('bkprogress-'+suffix+'-A');let text=node.textContent;
 Object.defineProperty(node,'textContent',{get:()=>text,set:value=>{writes.push({suffix,value});text=value;}});
}
const status=ui.get('bkprogress-status-A');let statusClass='';
Object.defineProperty(status,'className',{get:()=>statusClass,set:value=>{writes.push({suffix:'class',value});statusClass=value;}});
const icon=ui.get('bkprogress-status-icon-A'),setAttribute=icon.setAttribute;
icon.setAttribute=function(key,value){writes.push({suffix:'icon',value});setAttribute.call(this,key,value);};
const base={udid:'A',name:'Phone',conn:'wifi',online:true,backing_up:true,active_operation:'backup',backup_job_active:true,backup_job_id:'job-a',backup_state:'running'};
function render(progress,extra={}) {const device={...base,...extra,backup_progress:progress};vm.runInContext('applyStatus('+JSON.stringify({devices:[device],backup_in_progress:device.backing_up?1:0,timezone:'Asia/Shanghai'})+')',app.context);return device;}
const receiving={state:'running',phase:'receiving',overall_percent:3,current_bytes:5,current_total_bytes:10,last_activity_at:'2026-11-02T12:00:01Z'};
render(receiving);
vm.runInContext('var progressRenderCount=0,originalProgressRenderer=renderBackupProgress;renderBackupProgress=function(d){progressRenderCount++;return originalProgressRenderer(d);}',app.context);
writes.length=0;
render({...receiving});
assert.equal(vm.runInContext('progressRenderCount',app.context),1,'each status snapshot renders progress once');
assert.deepEqual(writes,[],'identical snapshots must not rewrite progress copy, tone or icon');
render({...receiving,current_bytes:7,last_activity_at:'2026-11-02T12:00:20Z'});
assert.deepEqual(writes,[],'byte updates and activity within the displayed minute must not rewrite status');
assert.match(ui.get('bkprogress-current-value-A').textContent,/7 B/);
app.api.setLocale('zh-CN');
assert.equal(ui.get('bkprogress-status-title-A').textContent,catalogs['zh-CN']['progress.runningTitle']);
assert.ok(!writes.some(w=>w.value===catalogs['zh-CN']['progress.preparingTitle']),'language switch must not flash the initial preparing copy');
render({...receiving,phase:'waiting_device'});
assert.equal(ui.get('bkprogress-value-A').textContent,'3%','device waits keep the reported overall percentage');
assert.equal(ui.get('bkprogress-track-A').classList.contains('empty'),false,'device waits keep the measured progress bar');
assert.equal(ui.get('bkprogress-current-A').classList.contains('hidden'),false,'short protocol waits must keep the file row in the layout');
assert.doesNotMatch(ui.get('bkprogress-current-value-A').textContent,/5 B/,'waiting must not present stale file bytes as active transfer');
render({...receiving,phase:'receiving',current_bytes:null,current_total_bytes:null});
assert.equal(ui.get('bkprogress-current-A').classList.contains('hidden'),false,'file boundaries retain the established slot');
render({...receiving,phase:'sending'});
assert.equal(ui.get('bkprogress-status-title-A').textContent,catalogs['zh-CN']['progress.sendingTitle']);
for(const phase of ['preparing','waiting_authorization','waiting_device']) {
 render({state:'running',phase},{backup_job_id:'job-'+phase});
 assert.equal(ui.get('bkprogress-value-A').textContent,'','unknown progress must not show a dash or a made-up percent');
 assert.equal(ui.get('bkprogress-track-A').getAttribute('aria-valuenow'),null);
 assert.equal(ui.get('bkprogress-track-A').classList.contains('empty'),false,'active waiting must retain a visible track even before the first percentage');
 assert.equal(ui.get('bkprogress-track-A').getAttribute('aria-hidden'),null);
 if(phase==='waiting_device')assert.equal(ui.get('bkprogress-track-A').classList.contains('indeterminate'),true,'waiting for the first measurement uses an indeterminate track');
 if(phase==='waiting_authorization')assert.equal(ui.get('bkprogress-track-A').classList.contains('indeterminate'),false);
}
for(const percent of [0,3]) {
 render({...receiving,overall_percent:percent});
 assert.equal(ui.get('bkprogress-value-A').textContent,percent+'%');
 assert.equal(ui.get('bkprogress-track-A').getAttribute('aria-valuenow'),String(percent));
}
const local={state:'preparing',phase:'local_copying',local:{phase:'copying',bytes:50,total_bytes:100,totals_known:true}};
render(local,{backup_job_id:'job-local'});
assert.equal(ui.get('bkprogress-value-A').textContent,'50%');
assert.equal(ui.get('bkprogress-track-A').getAttribute('aria-label'),catalogs['zh-CN']['progress.localAria']);
assert.equal(ui.get('bkprogress-status-hint-A').textContent,catalogs['zh-CN']['progress.localHint']);
assert.equal(ui.get('bkprogress-current-A').classList.contains('hidden'),true,'new tasks must not inherit the previous file slot');
for(const state of ['stopping','stopped','failed','interrupted','completed']) {
 render({...receiving,state},{backup_state:state,backing_up:state==='stopping'});
 assert.equal(ui.get('bkbar-A').getAttribute('data-progress-mode'),state,'terminal/stop state is immediate');
}
for(const state of ['stopped','failed','interrupted']) {
 render({...local,state,phase:state},{backup_state:state,backing_up:false,backup_job_active:false});
 assert.equal(ui.get('bkprogress-value-A').textContent,'50%','ending during local copying must retain the last measured local progress');
 assert.equal(ui.get('bkprogress-track-A').getAttribute('aria-label'),catalogs['zh-CN']['progress.localAria'],'local progress must not become phone progress after stopping');
 assert.equal(ui.get('bkprogress-track-A').classList.contains('indeterminate'),false,'terminal progress must never animate');
 assert.equal(ui.get('bkprogress-current-A').classList.contains('hidden'),true,'terminal summaries do not retain an empty current-file slot');
 render({state},{backup_state:state,backing_up:false,backup_job_active:false});
 assert.equal(ui.get('bkprogress-subtitle-A').classList.contains('hidden'),true,'without a reported percentage the terminal summary must not retain a progress subtitle');
 assert.equal(ui.get('bkprogress-activity-A').classList.contains('hidden'),true,'terminal summaries omit an empty activity placeholder');
 render({...receiving,state,phase:state},{backup_state:state,backing_up:false,backup_job_active:false});
 assert.equal(ui.get('bkprogress-value-A').textContent,'3%','terminal phone progress remains the measured value, not 100%');
 assert.equal(ui.get('bkprogress-track-A').classList.contains('empty'),false,'a known terminal percentage keeps its track');
 assert.equal(ui.get('bkprogress-subtitle-A').textContent,catalogs['zh-CN']['progress.endedOverallSubtitle']);
}
render(receiving);
assert.equal(ui.get('bkbar-A').getAttribute('data-progress-terminal'),null,'a new active snapshot restores the live layout');
assert.equal(ui.get('bkprogress-subtitle-A').classList.contains('hidden'),false);
render({state:'interrupted'},{backup_state:'stopped',backing_up:false,backup_job_active:false,auto_backup_hold:true});
assert.equal(ui.get('bkbar-A').classList.contains('hidden'),true,'the hold notice replaces the redundant stopped panel without measured progress');
render({...receiving,state:'interrupted'},{backup_state:'stopped',backing_up:false,backup_job_active:false,auto_backup_hold:true});
assert.equal(ui.get('bkbar-A').classList.contains('hidden'),false,'measured progress remains available after stopping');
assert.equal(ui.get('bkprogress-status-A').classList.contains('hidden'),true,'manual stop must not show a second yellow notice');
render({...receiving,state:'failed'},{backup_state:'failed',backing_up:false,backup_job_active:false,auto_backup_hold:true});
assert.equal(ui.get('bkprogress-status-A').classList.contains('hidden'),false,'actual failures must remain visible even while held');
console.log('progress snapshots update only changed values; waits, locale changes and local/phone scopes remain distinct');

// ---- Onboarding wizard step 4 backup progress behavior ----
const guideApp=boot({stored:{iosbk_guide_wifi:'done',iosbk_guide_udid:'U-1',iosbk_guide_step:'3'},timezone:'Asia/Shanghai'}),guideUI=dom(guideApp);
guideApp.api.register(apiCatalog);
guideApp.api.setLocale('en');
guideApp.document.querySelector=selector=>guideUI.get(selector);
const guideEvents=[];
guideApp.context.EventSource=class{constructor(){guideEvents.push(this);}close(){}};
vm.runInContext(fs.readFileSync(path.join(root,'static/backup-progress.js'),'utf8'),guideApp.context);
guideApp.context.IOSBKBackupProgress=guideApp.window.IOSBKBackupProgress;
vm.runInContext(fs.readFileSync(path.join(root,'static/onboarding.js'),'utf8'),guideApp.context);

function pushGuide(device,extraDevices=[]) {
 const payload={devices:[device,...extraDevices],backup_in_progress:device.backing_up?1:0,timezone:'Asia/Shanghai'};
 guideEvents.at(-1).onmessage({data:JSON.stringify(payload)});
}
const guideBase={udid:'U-1',name:'My iPhone',device_type:'iPhone',conn:'usb',online:true,battery:88,pairing_state:'paired',backing_up:true,backup_job_id:'job-1',backup_state:'starting'};

// 1) Starting without progress falls back to indeterminate track and no fake percentage.
pushGuide({...guideBase,backup_progress:null});
assert.equal(guideUI.get('backupBox').getAttribute('data-progress-mode'),'preparing');
assert.equal(guideUI.get('backupTitle').textContent,catalogs.en['progress.preparingTitle']);
assert.equal(guideUI.get('backupDetail').textContent,catalogs.en['progress.preparingSubtitle']);
assert.equal(guideUI.get('backupProgressValue').hidden,true);
assert.equal(guideUI.get('backupMotion').hidden,false);
assert.equal(guideUI.get('backupMotion').classList.contains('indeterminate'),true);
assert.equal(guideUI.get('backupMotion').getAttribute('aria-valuenow'),null);
assert.equal(guideUI.get('backupCurrentFile').hidden,true);
assert.equal(guideUI.get('backupProgressMeta').hidden,false);
assert.equal(guideUI.get('backupProgressActivity').textContent,catalogs.en['progress.noActivity']);
assert.equal(guideUI.get('backupAuth').hidden,false);

// 2) Starting ignores stale terminal progress from a previous run.
pushGuide({...guideBase,backup_state:'starting',backup_progress:{state:'completed',phase:'completed',overall_percent:100}});
assert.equal(guideUI.get('backupBox').getAttribute('data-progress-mode'),'preparing');
assert.equal(guideUI.get('backupProgressValue').hidden,true);
assert.equal(guideUI.get('backupMotion').classList.contains('indeterminate'),true);

// 3) Running with determinate overall percent, current file transfer, and last activity time.
const guideTransfer={state:'running',phase:'receiving',overall_percent:42.3,current_bytes:14400000000,current_total_bytes:25900000000,current_file_percent:55.6,last_activity_at:'2026-12-15T05:30:00+08:00'};
pushGuide({...guideBase,backup_state:'running',backup_progress:guideTransfer});
assert.equal(guideUI.get('backupBox').getAttribute('data-progress-mode'),'transferring');
assert.equal(guideUI.get('backupTitle').textContent,catalogs.en['progress.runningTitle']);
assert.equal(guideUI.get('backupDetail').textContent,catalogs.en['progress.overallSubtitle']);
assert.equal(guideUI.get('backupProgressValue').hidden,false);
assert.equal(guideUI.get('backupProgressValue').textContent,'42.3%');
assert.equal(guideUI.get('backupMotion').hidden,false);
assert.equal(guideUI.get('backupMotion').classList.contains('indeterminate'),false);
assert.equal(guideUI.get('backupMotion').getAttribute('aria-valuenow'),'42.3');
assert.equal(guideUI.get('backupProgressFill').style.width,'42.3%');
assert.equal(guideUI.get('backupCurrentFile').hidden,false);
assert.equal(guideUI.get('backupCurrentFileValue').textContent,'14.4 GB / 25.9 GB · 55.6%');
assert.equal(guideUI.get('backupProgressHint').textContent,catalogs.en['progress.runningHint']);
assert.ok(guideUI.get('backupProgressActivity').textContent.startsWith(catalogs.en['progress.lastActivity']));
assert.ok(guideUI.get('backupProgressActivity').textContent.includes('05:30'));
assert.equal(guideUI.get('backupAuth').hidden,false);

// 4) Brief device wait keeps overall percent and file row slot without stale byte counts.
pushGuide({...guideBase,backup_state:'running',backup_progress:{...guideTransfer,phase:'waiting_device'}});
assert.equal(guideUI.get('backupBox').getAttribute('data-progress-mode'),'waiting-device');
assert.equal(guideUI.get('backupProgressValue').textContent,'42.3%');
assert.equal(guideUI.get('backupCurrentFile').hidden,false);
assert.equal(guideUI.get('backupCurrentFileValue').textContent,catalogs.en['progress.fileWaiting']);

// 5) Waiting for authorization uses warning tone and avoids duplicate amber auth callout.
pushGuide({...guideBase,backup_job_id:'job-auth',backup_state:'running',backup_progress:{state:'running',phase:'waiting_authorization'}});
assert.equal(guideUI.get('backupBox').getAttribute('data-progress-mode'),'waiting-authorization');
assert.equal(guideUI.get('backupMotion').classList.contains('indeterminate'),false);
assert.equal(guideUI.get('backupProgressMeta').className,'backup-progress-meta warning');
assert.equal(guideUI.get('backupProgressHint').textContent,catalogs.en['progress.waitingAuthorizationHint']);
assert.equal(guideUI.get('backupCurrentFile').hidden,true,'new job must not inherit previous file slot');
assert.equal(guideUI.get('backupAuth').hidden,true,'authorization phase avoids duplicate amber callout');

// 6) Local preparation stage shows local progress and hides phone authorization callout.
pushGuide({...guideBase,backup_job_id:'job-local',backup_state:'running',backup_progress:{state:'preparing',phase:'local_copying',local:{phase:'copying',bytes:500000000,total_bytes:1000000000,totals_known:true,mode:'copy'}}});
assert.equal(guideUI.get('backupBox').getAttribute('data-progress-mode'),'local-copying');
assert.equal(guideUI.get('backupProgressValue').textContent,'50%');
assert.equal(guideUI.get('backupMotion').getAttribute('aria-label'),catalogs.en['progress.localAria']);
assert.ok(guideUI.get('backupProgressActivity').textContent.includes('500 MB / 1 GB'));
assert.equal(guideUI.get('backupAuth').hidden,true);

// 6b) Local preparation failure/cancellation keeps local scope and never resurfaces phone authorization.
for(const [phase,tone,hintKey] of [['failed','error','progress.localFailedHint'],['cancelled','warning','progress.localCancelledHint']]) {
 pushGuide({...guideBase,backup_job_id:'job-local-'+phase,backup_state:'starting',backup_progress:{state:'preparing',phase:'local_'+phase,local:{phase,bytes:500000000,total_bytes:1000000000,totals_known:true,mode:'copy'}}});
 assert.equal(guideUI.get('backupBox').getAttribute('data-progress-mode'),'local-'+phase);
 assert.equal(guideUI.get('backupTitle').textContent,catalogs.en['progress.local.'+phase]);
 assert.equal(guideUI.get('backupDetail').textContent,catalogs.en['progress.localSubtitle']);
 assert.equal(guideUI.get('backupProgressHint').textContent,catalogs.en[hintKey]);
 assert.equal(guideUI.get('backupMotion').classList.contains('indeterminate'),false);
 assert.equal(guideUI.get('backupProgressMeta').className,'backup-progress-meta '+tone);
 assert.equal(guideUI.get('backupAuth').hidden,true);
}

// 6c) Stopping preserves progress scope subtitle without duplicating control.stoppingHint.
pushGuide({...guideBase,backup_job_id:'job-stop-local',backup_state:'stopping',backup_progress:{state:'preparing',phase:'local_copying',local:{phase:'copying',bytes:2000,total_bytes:8000,totals_known:true,mode:'copy'}}});
assert.equal(guideUI.get('backupBox').getAttribute('data-progress-mode'),'stopping');
assert.equal(guideUI.get('backupTitle').textContent,catalogs.en['control.stopping']);
assert.equal(guideUI.get('backupDetail').hidden,false);
assert.equal(guideUI.get('backupDetail').textContent,catalogs.en['progress.localSubtitle']);
assert.equal(guideUI.get('backupProgressValue').textContent,'25%');
assert.equal(guideUI.get('backupProgressHint').textContent,catalogs.en['control.stoppingHint']);
assert.ok(guideUI.get('backupProgressActivity').textContent.includes('2 kB / 8 kB'));
assert.equal(guideUI.get('startBackup').disabled,true);

pushGuide({...guideBase,backup_job_id:'job-stop-phone',backup_state:'stopping',backup_progress:{state:'running',phase:'receiving',overall_percent:34.5,last_activity_at:'2026-12-15T05:30:00+08:00'}});
assert.equal(guideUI.get('backupDetail').hidden,false);
assert.equal(guideUI.get('backupDetail').textContent,catalogs.en['progress.overallSubtitle']);
assert.equal(guideUI.get('backupProgressValue').textContent,'34.5%');
assert.equal(guideUI.get('backupProgressHint').textContent,catalogs.en['control.stoppingHint']);

pushGuide({...guideBase,backup_job_id:'job-stop-none',backup_state:'stopping',backup_progress:{state:'preparing',phase:'preparing'}});
assert.equal(guideUI.get('backupDetail').hidden,true,'stopping without measured progress must not duplicate stoppingHint');
assert.equal(guideUI.get('backupMotion').hidden,true);
assert.equal(guideUI.get('backupProgressHint').textContent,catalogs.en['control.stoppingHint']);

// 7) Live language switch relocalizes active progress labels, hints, and activity text.
pushGuide({...guideBase,backup_job_id:'job-1',backup_state:'running',backup_progress:guideTransfer});
guideApp.api.setLocale('zh-CN');
assert.equal(guideUI.get('backupTitle').textContent,catalogs['zh-CN']['progress.runningTitle']);
assert.equal(guideUI.get('backupDetail').textContent,catalogs['zh-CN']['progress.overallSubtitle']);
assert.equal(guideUI.get('backupProgressHint').textContent,catalogs['zh-CN']['progress.runningHint']);
assert.ok(guideUI.get('backupProgressActivity').textContent.startsWith(catalogs['zh-CN']['progress.lastActivity']));
assert.equal(guideUI.get('backupCurrentFileValue').textContent,'14.4 GB / 25.9 GB · 55.6%');

// 8) Terminal states hide active progress controls and reset file slot tracking.
pushGuide({...guideBase,backup_state:'succeeded',backing_up:false,last_backup:'2026-12-15 05:35',last_backup_at:'2026-12-15T05:35:00+08:00',backup_progress:{state:'completed',phase:'completed',overall_percent:100}});
assert.equal(guideUI.get('backupBox').getAttribute('data-progress-mode'),null);
assert.equal(guideUI.get('backupProgressValue').hidden,true);
assert.equal(guideUI.get('backupMotion').hidden,true);
assert.equal(guideUI.get('backupCurrentFile').hidden,true);

// 9) Waiting authorization takes precedence even when completed local snapshot is retained, and ETA renders in local copying.
app.api.setLocale('en');
render({state:'preparing',phase:'local_copying',local:{phase:'copying',mode:'clone',bytes:500000000,total_bytes:1000000000,totals_known:true,eta_seconds:135}},{backup_job_id:'job-eta'});
assert.ok(ui.get('bkprogress-activity-A').textContent.includes('~2m 15s left'),'local copying shows formatted ETA');

// 9a) Stopping during local copying hides ETA while keeping copied bytes and percentage.
render({state:'preparing',phase:'local_copying',local:{phase:'copying',mode:'copy',bytes:500000000,total_bytes:1000000000,totals_known:true,eta_seconds:135}},{backup_job_id:'job-eta',backup_state:'stopping'});
assert.ok(!ui.get('bkprogress-activity-A').textContent.includes('~2m 15s left'),'stopping must hide local copy ETA');
assert.ok(ui.get('bkprogress-activity-A').textContent.includes('500 MB / 1 GB'),'stopping keeps copied bytes');

// 9b) Slow-path verifying keeps indeterminate progress (no 100% -> 0% drop).
render({state:'preparing',phase:'local_verifying',local:{phase:'verifying',mode:'copy',scanned_files:10,total_files:100,totals_known:true}},{backup_job_id:'job-eta'});
assert.equal(ui.get('bkbar-A').getAttribute('data-progress-mode'),'local-verifying');
assert.equal(ui.get('bkprogress-value-A').textContent,'','verifying must not drop bar from 100% to 0%');

// 9c) Post-copy connect phase (state=preparing, phase=preparing, local.phase=completed) shows phone preparing, not local-completed.
render({state:'preparing',phase:'preparing',last_activity_at:'2026-12-19T12:00:00Z',local:{phase:'completed',mode:'clone',bytes:1000000000,total_bytes:1000000000,totals_known:true}},{backup_job_id:'job-eta'});
assert.equal(ui.get('bkbar-A').getAttribute('data-progress-mode'),'preparing');

// 9d) Stopping or failing after local copy completed must NOT attribute failure/stop to local preparation.
render({state:'running',phase:'waiting_authorization',last_activity_at:'2026-12-19T12:00:00Z',local:{phase:'completed',mode:'clone',bytes:1000000000,total_bytes:1000000000,totals_known:true}},{backup_job_id:'job-eta',backup_state:'stopping'});
assert.equal(ui.get('bkbar-A').getAttribute('data-progress-mode'),'stopping');
assert.equal(ui.get('bkprogress-subtitle-A').textContent,catalogs.en['progress.overallSubtitle'],'stopping phone auth must use overallSubtitle');
render({state:'failed',phase:'failed',last_activity_at:'2026-12-19T12:00:00Z',local:{phase:'completed',mode:'clone',bytes:1000000000,total_bytes:1000000000,totals_known:true}},{backing_up:false,backup_job_id:'job-eta',backup_state:'failed',last_backup_error_code:'backup_stalled'});
assert.equal(ui.get('bkprogress-subtitle-A').textContent,catalogs.en['progress.endedOverallSubtitle'],'auth timeout failure must use endedOverallSubtitle, not endedLocalSubtitle');

render({state:'running',phase:'waiting_authorization',last_activity_at:'2026-12-19T12:00:00Z',local:{phase:'completed',mode:'clone',bytes:1000000000,total_bytes:1000000000,totals_known:true}},{backup_job_id:'job-eta'});
assert.equal(ui.get('bkbar-A').getAttribute('data-progress-mode'),'waiting-authorization','running waiting_authorization must take precedence over local-completed');
assert.ok(ui.get('bkprogress-activity-A').textContent.startsWith(catalogs.en['progress.lastActivity']),'waiting_authorization with timestamp must not fall back to progress.noActivity');
assert.equal(guideUI.get('backupProgressMeta').hidden,true);
assert.equal(guideUI.get('backupSuccess').hidden,false);

pushGuide({...guideBase,backup_job_id:'job-2',backup_state:'running',backup_progress:{state:'running',phase:'receiving',overall_percent:12}});
assert.equal(guideUI.get('backupBox').getAttribute('data-progress-mode'),'overall-only');

// 10) Device-set change deferred by busyUI still updates 🔐 auth window title and survives locale switch.
app.api.setLocale('en');
app.context.document.title=catalogs.en['page.console'];
render({state:'running',phase:'waiting_authorization'},{backup_job_id:'job-auth-title',backup_state:'running',backing_up:true});
assert.equal(app.context.document.title,'🔐 '+catalogs.en['page.console'],'auth waiting sets 🔐 prefix');
vm.runInContext('busyUI=function(){return true;};',app.context);
const deviceADone={...base,udid:'A',backing_up:false,backup_state:'succeeded',backup_progress:{state:'completed',phase:'completed',overall_percent:100}};
const deviceB={...base,udid:'B',name:'iPad',backing_up:false,backup_state:'idle',backup_progress:null};
vm.runInContext('applyStatus('+JSON.stringify({devices:[deviceADone,deviceB],backup_in_progress:0,timezone:'Asia/Shanghai'})+')',app.context);
assert.equal(app.context.document.title,catalogs.en['page.console'],'setChanged clearing auth must remove 🔐 immediately');
app.api.setLocale('zh-CN');
assert.equal(app.context.document.title,catalogs['zh-CN']['page.console'],'locale switch during pendingReload keeps cleared title');
const deviceBAuth={...deviceB,backing_up:true,backup_state:'running',backup_progress:{state:'running',phase:'waiting_authorization'}};
vm.runInContext('applyStatus('+JSON.stringify({devices:[deviceADone,deviceBAuth],backup_in_progress:1,timezone:'Asia/Shanghai'})+')',app.context);
assert.equal(app.context.document.title,'🔐 '+catalogs['zh-CN']['page.console'],'setChanged with new device awaiting auth adds 🔐 immediately');
app.api.setLocale('en');
assert.equal(app.context.document.title,'🔐 '+catalogs.en['page.console'],'locale switch during pendingReload preserves 🔐 on newly added device');
assert.equal(guideUI.get('backupCurrentFile').hidden,true,'next backup starts without stale file progress row');
assert.equal(guideUI.get('backupProgressValue').textContent,'12%');
console.log('onboarding wizard step 4 displays shared backup progress, current file, activity time, and locale updates');

const wifiProgress={state:'running',phase:'receiving',receive_bytes_per_second:2500000,last_activity_at:'2026-12-23T13:00:02Z'};
const wifiView=p=>app.context.IOSBKBackupProgress.resolve({...base,backup_progress:p},p,{});
assert.match(wifiView(wifiProgress).activityText,/2[.,]5 MB\/s/);
const stoppingWifi=app.context.IOSBKBackupProgress.resolve({...base,backup_state:'stopping',backup_progress:wifiProgress},wifiProgress,{});
assert.equal(stoppingWifi.mode,'stopping');
assert.doesNotMatch(stoppingWifi.activityText,/MB\/s/);
for(const phase of ['waiting_device','waiting_authorization']) {
 const waiting=wifiView({...wifiProgress,phase,overall_percent:0});
 assert.equal(waiting.percentText,'');
 assert.doesNotMatch(waiting.activityText,/MB\/s/);
 assert.equal(wifiView({...wifiProgress,phase,overall_percent:19}).percentText,'19%');
}
