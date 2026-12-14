'use strict';
const assert = require('node:assert/strict');
const {test} = require('node:test');
const {boot,dom,pageScript,apiCatalog} = require('./i18n-test-helpers');
const vm = require('node:vm');

function page({meta={},origin=''}={}){
  const app=boot(),nodes=dom(app);
  app.api.register(apiCatalog);
  app.api.setLocale('en');
  if(origin){
    app.window.location={origin,host:origin.replace(/^https?:\/\//,''),protocol:origin.startsWith('https:')?'https:':'http:'};
  }
  app.document.querySelector=(sel)=>{
    const m=sel.match(/^meta\[name="([^"]+)"\]$/);
    if(m && Object.hasOwn(meta,m[1])) return {content:meta[m[1]]};
    return null;
  };
  vm.runInContext(pageScript('index.html'),app.context);
  return {app,nodes,run:c=>vm.runInContext(c,app.context),get:id=>app.document.getElementById(id)};
}

test('connector SSE status preserves local pairing code and shows permission warning',()=>{
  const p=page({meta:{'iosbk-version':'v1.5.7'}});
  p.run("connectorSessionState={state:'waiting',code:'ABCD2345',session_id:'s1',version:'v1.5.7'};connectorSelectedPlatform='linux';renderConnectorModalState();");
  assert.equal(p.get('connectorCommandText').textContent,"curl -fsSL '<NAS>/static/connector/install.sh' | sh -s -- --server '<NAS>' --code 'ABCD2345' --version 'v1.5.7'");

  p.run("window.IOSBKConnector.onStatus({session_id:'s1',state:'connected',udid:''});");
  assert.equal(p.get('connectorCommandText').textContent,"curl -fsSL '<NAS>/static/connector/install.sh' | sh -s -- --server '<NAS>' --code 'ABCD2345' --version 'v1.5.7'");
  assert.equal(p.run('connectorSessionState.state'),'connected');

  p.run("window.IOSBKConnector.onStatus({session_id:'other',state:'failed',udid:'',error_code:'api.connector_disconnected'});");
  assert.equal(p.run('connectorSessionState.session_id'),'s1');
  assert.equal(p.run('connectorSessionState.code'),'ABCD2345');

  p.run("window.IOSBKConnector.onStatus({session_id:'s1',state:'paired',udid:'00008030-DEADBEEF',warning_code:'api.connector_pair_record_permission',warning_detail:'sudo /usr/local/bin/iosbk-connector connect --server <URL> --code <NEW_CODE>'});");
  assert.equal(p.run('connectorSessionState.udid'),'00008030-DEADBEEF');
  assert.equal(p.run('connectorCurrentStep'),3);
  assert.equal(p.get('connectorWarningBox').classList.contains('hidden'),false);
  assert.match(p.get('connectorWarningDetail').textContent,/sudo .*iosbk-connector connect/);
});

test('connector command quotes IPv6 origins and handles dev version fallback and custom download base',()=>{
  const pDev=page({meta:{'iosbk-version':'dev','iosbk-connector-download-base':'https://mirror.example.com/connector'},origin:'http://[::1]:9000'});
  pDev.run("connectorSessionState=null;connectorSelectedPlatform='macos';renderConnectorModalState();");
  const sh=pDev.get('connectorCommandText').textContent;
  assert.equal(sh,"curl -fsSL 'http://[::1]:9000/static/connector/install.sh' | sh -s -- --server 'http://[::1]:9000' --code '<CODE>' --download-base 'https://mirror.example.com/connector'");
  assert.doesNotMatch(sh,/--version /);

  pDev.run("connectorSelectedPlatform='windows';connectorSessionState={state:'waiting',code:'ABCD2345',session_id:'s1',version:'v1.5.8',download_base_url:'https://mirror.example.com/connector'};renderConnectorModalState();");
  const ps=pDev.get('connectorCommandText').textContent;
  assert.match(ps,/-Version 'v1\.5\.8'/);
  assert.match(ps,/-DownloadBase 'https:\/\/mirror\.example\.com\/connector'/);
});

test('stale terminal SSE snapshot does not hijack Step 1, Retry, or in-flight session creation',async()=>{
  const p=page();
  let resolveFetch;
  p.app.window.fetch=()=>new Promise((resolve)=>{ resolveFetch=resolve; });

  // 在 Step 1 收到服务端残留的旧 failed/paired 快照不应跳转到 Step 3。
  p.run("resetConnectorStep1();window.IOSBKConnector.onStatus({session_id:'old-failed',state:'failed',error_code:'api.connector_disconnected'});");
  assert.equal(p.run('connectorCurrentStep'),1);
  assert.equal(p.run('connectorSessionState'),null);

  p.run("window.IOSBKConnector.onStatus({session_id:'old-paired',state:'paired',udid:'OLD-UDID'});");
  assert.equal(p.run('connectorCurrentStep'),1);
  assert.equal(p.run('connectorSessionState'),null);

  // 点击选择平台发起 POST 期间，旧快照也不能劫持到 Step 3。
  p.run("selectConnectorPlatform('macos');");
  assert.equal(p.run('connectorCurrentStep'),2);
  p.run("window.IOSBKConnector.onStatus({session_id:'old-failed',state:'failed',error_code:'api.connector_disconnected'});");
  assert.equal(p.run('connectorCurrentStep'),2);

  resolveFetch({
    ok:true,
    status:201,
    json:()=>Promise.resolve({session_id:'new-s2',code:'WXYZ2345',expires_at:new Date(Date.now()+600000).toISOString(),version:'v1.5.8'}),
  });
  await new Promise(r=>setImmediate(r));
  await new Promise(r=>setImmediate(r));
  assert.equal(p.run('connectorCurrentStep'),2);
  assert.equal(p.run('connectorSessionState.session_id'),'new-s2');
  assert.equal(p.run('connectorSessionState.code'),'WXYZ2345');
});

test('expired cached waiting session regenerates a fresh pairing code',async()=>{
  const p=page();
  let calls=0;
  p.app.window.fetch=()=>{
    calls++;
    return Promise.resolve({
      ok:true,
      status:201,
      json:()=>Promise.resolve({session_id:'fresh-1',code:'NEWC2345',expires_at:new Date(Date.now()+600000).toISOString(),version:'v1.5.8'}),
    });
  };
  p.run("connectorSessionState={state:'waiting',code:'OLDC2345',session_id:'expired-1',expires_at:'2020-01-01T00:00:00Z'};selectConnectorPlatform('linux');");
  await new Promise(r=>setImmediate(r));
  await new Promise(r=>setImmediate(r));
  assert.equal(calls,1);
  assert.equal(p.run('connectorSessionState.session_id'),'fresh-1');
  assert.equal(p.run('connectorSessionState.code'),'NEWC2345');
  assert.equal(p.run('connectorCurrentStep'),2);
});

test('connector session API error is not treated as pairing code and switches to failed step',async()=>{
  const p=page();
  p.app.window.fetch=()=>Promise.resolve({
    ok:false,
    status:403,
    json:()=>Promise.resolve({code:'api.connector_disabled',message_code:'api.connector_disabled',error:'Remote USB connector is disabled.'}),
  });
  p.run("selectConnectorPlatform('linux');");
  await new Promise(r=>setImmediate(r));
  await new Promise(r=>setImmediate(r));
  assert.equal(p.run('connectorSessionState.state'),'failed');
  assert.equal(p.run('connectorCurrentStep'),3);
  assert.doesNotMatch(p.get('connectorCommandText').textContent,/api\.connector_disabled/);
  assert.match(p.get('connectorErrorText').textContent,/IOSBK_CONNECTOR_ENABLED=true/);
});

test('connector session network failure switches modal to failed step',async()=>{
  const p=page();
  p.app.window.fetch=()=>Promise.reject(new Error('network down'));
  p.run("selectConnectorPlatform('macos');");
  await new Promise(r=>setImmediate(r));
  await new Promise(r=>setImmediate(r));
  assert.equal(p.run('connectorSessionState.state'),'failed');
  assert.equal(p.run('connectorCurrentStep'),3);
});

test('connector modal renders platform-specific prerequisites for windows, linux, and macos',()=>{
  const p=page();
  p.run("connectorSelectedPlatform='windows';renderConnectorModalState();");
  assert.equal(p.get('connectorPrereqBox').classList.contains('hidden'),false);
  assert.match(p.get('connectorPrereqText').textContent,/Apple Devices/);
  assert.match(p.get('connectorPrereqText').textContent,/iTunes/);
  assert.match(p.get('connectorPrereqText').textContent,/PowerShell/);
  assert.match(p.get('connectorCommandLabel').textContent,/PowerShell/);

  p.run("connectorSelectedPlatform='linux';renderConnectorModalState();");
  assert.match(p.get('connectorPrereqText').textContent,/usbmuxd/);
  assert.match(p.get('connectorCommandLabel').textContent,/terminal/i);

  p.run("connectorSelectedPlatform='macos';renderConnectorModalState();");
  assert.match(p.get('connectorPrereqText').textContent,/sudo/);
  assert.match(p.get('connectorCommandLabel').textContent,/Terminal/);

  p.app.api.setLocale('zh-CN');
  p.run("connectorSelectedPlatform='windows';renderConnectorModalState();");
  assert.match(p.get('connectorPrereqText').textContent,/iTunes/);
  assert.match(p.get('connectorPrereqText').textContent,/Apple Devices/);
  assert.match(p.get('connectorPrereqText').textContent,/PowerShell/);
  assert.match(p.get('connectorCommandLabel').textContent,/PowerShell/);
});

test('connector modal renders active connectors list and calls disconnect endpoint',async()=>{
  const p=page();
  p.run("renderConnectorModalState();");
  assert.equal(p.get('connectorActiveCount').textContent,'0');
  assert.equal(p.get('connectorActiveEmpty').classList.contains('hidden'),false);
  assert.equal(p.get('connectorActiveList').classList.contains('hidden'),true);

  p.run("window.IOSBKConnector.onActiveConnectors([{session_id:'s1',hostname:'WIN-TEST',os:'windows',arch:'amd64',version:'v1.5.7',remote_addr:'192.0.2.8',connected_at:'2026-12-09T15:53:53Z',device_count:1,devices:['TestPhone']}]);");
  assert.equal(p.get('connectorActiveCount').textContent,'1');
  assert.equal(p.get('connectorActiveEmpty').classList.contains('hidden'),true);
  assert.equal(p.get('connectorActiveList').classList.contains('hidden'),false);
  assert.equal(p.get('connectorActiveHint').classList.contains('hidden'),false);
  const rows=p.get('connectorActiveList').children.list||[];
  assert.equal(rows.length,1);

  const calls=[];
  p.app.window.fetch=(url,opts)=>{
    calls.push({url,opts});
    return Promise.resolve({ok:true,status:200,json:()=>Promise.resolve({disconnected:true})});
  };
  const disconnectBtn=rows[0].children.list[1];
  assert.equal(disconnectBtn.textContent,'Disconnect');
  disconnectBtn.handlers.click();
  await new Promise(r=>setImmediate(r));
  await new Promise(r=>setImmediate(r));
  assert.equal(calls.length,1);
  assert.equal(calls[0].url,'/api/connector/disconnect');
  assert.equal(calls[0].opts.method,'POST');

  p.run("window.IOSBKConnector.onActiveConnectors([]);");
  assert.equal(p.get('connectorActiveCount').textContent,'0');
  assert.equal(p.get('connectorActiveEmpty').classList.contains('hidden'),false);
});

test('consumed waiting session is not reused and Step 2 regenerate button requests a fresh code',async()=>{
  const p=page();
  let seq=0;
  p.app.window.fetch=(url,opts)=>{
    if(url==='/api/connector/session' && opts && opts.method==='POST'){
      seq++;
      return Promise.resolve({
        ok:true,
        status:201,
        json:()=>Promise.resolve({
          session_id:'sess-'+seq,
          code:'CODE000'+seq,
          expires_at:new Date(Date.now()+600000).toISOString(),
          version:'v1.5.8',
        }),
      });
    }
    return Promise.resolve({ok:true,status:200,json:()=>Promise.resolve({disconnected:true})});
  };

  p.run("selectConnectorPlatform('windows');");
  await new Promise(r=>setImmediate(r));
  await new Promise(r=>setImmediate(r));
  assert.equal(p.run('connectorSessionState.code'),'CODE0001');
  assert.equal(p.get('connectorRegenerateBtn').classList.contains('hidden'),false);

  // 模拟 /exchange 消费配对码后 WS 升级遇到 409：服务端状态仍为 waiting 但 code_used=true。
  p.run("window.IOSBKConnector.onStatus({session_id:'sess-1',state:'waiting',code_used:true,udid:''});");
  assert.equal(p.run('connectorSessionState.code_used'),true);

  // 回到 Step 1 再重选平台，不能复用已消费的 CODE0001，必须重新生成新会话。
  p.run("resetConnectorStep1();selectConnectorPlatform('windows');");
  await new Promise(r=>setImmediate(r));
  await new Promise(r=>setImmediate(r));
  assert.equal(seq,2);
  assert.equal(p.run('connectorSessionState.code'),'CODE0002');

  // 直接点 Step 2 的「重新生成」按钮也要立刻生成新配对码。
  p.run("regenerateConnectorCode();");
  await new Promise(r=>setImmediate(r));
  await new Promise(r=>setImmediate(r));
  assert.equal(seq,3);
  assert.equal(p.run('connectorSessionState.code'),'CODE0003');

  // 连接器连上后隐藏「重新生成」按钮。
  p.run("window.IOSBKConnector.onStatus({session_id:'sess-3',state:'connected',code_used:true,udid:''});");
  assert.equal(p.get('connectorRegenerateBtn').classList.contains('hidden'),true);
});

test('open connector modal polls session endpoint by id and stops on terminal state',async()=>{
  const p=page();
  const polled=[];
  p.app.window.fetch=(url)=>{
    polled.push(url);
    if(url==='/api/connector/session/s-poll'){
      return Promise.resolve({
        ok:true,
        status:200,
        json:()=>Promise.resolve({session_id:'s-poll',state:'paired',code_used:true,udid:'POLL-UDID-1'}),
      });
    }
    return Promise.resolve({ok:false,status:404,json:()=>Promise.resolve({})});
  };
  p.run("openConnectorModal();connectorSelectedPlatform='macos';connectorSessionState={session_id:'s-poll',state:'waiting',code:'POLL2345',expires_at:new Date(Date.now()+600000).toISOString()};syncConnectorSessionPoll();");
  assert.notEqual(p.run('connectorSessionPollTimer'),null);

  p.run("pollConnectorSessionOnce();");
  await new Promise(r=>setImmediate(r));
  await new Promise(r=>setImmediate(r));
  assert.deepEqual(polled,['/api/connector/session/s-poll']);
  assert.equal(p.run('connectorSessionState.state'),'paired');
  assert.equal(p.run('connectorSessionState.udid'),'POLL-UDID-1');
  assert.equal(p.run('connectorCurrentStep'),3);
  assert.equal(p.run('connectorSessionPollTimer'),null);
  p.run("closeConnectorModal();");
});

test('copyConnectorCommand verifies clipboard and fallback result before marking copied',async()=>{
  const p=page();
  p.run("connectorSelectedPlatform='linux';connectorSessionState={state:'waiting',code:'COPY2345',session_id:'s-copy'};renderConnectorModalState();");

  // 1) Clipboard API 被拒绝但 execCommand('copy') 返回 true -> 成功标记已复制。
  let execResult=true;
  const toasts=[];
  p.app.window.navigator={clipboard:{writeText:()=>Promise.reject(new Error('not secure context'))}};
  p.app.document.execCommand=(cmd)=>cmd==='copy'?execResult:false;
  p.app.context.toast=(key,isErr)=>toasts.push({key,isErr});

  p.run("copyConnectorCommand();");
  await new Promise(r=>setImmediate(r));
  await new Promise(r=>setImmediate(r));
  assert.equal(p.run('connectorIsCopied'),true);
  assert.equal(p.get('connectorCopyLabel').textContent,'Copied');
  assert.equal(toasts.length,0);

  // 2) Clipboard API 与 execCommand('copy') 均失败 -> 不得假报已复制，且弹出手动复制提示。
  execResult=false;
  p.run("connectorIsCopied=false;renderConnectorCopyButton();copyConnectorCommand();");
  await new Promise(r=>setImmediate(r));
  await new Promise(r=>setImmediate(r));
  assert.equal(p.run('connectorIsCopied'),false);
  assert.equal(p.get('connectorCopyLabel').textContent,'Copy');
  assert.deepEqual(toasts,[{key:'connector.copyFailed',isErr:true}]);
  p.run("if(connectorCopiedTimer){clearTimeout(connectorCopiedTimer);connectorCopiedTimer=null;}");
});

test('connected session without code shows connected label, disables copy without code, handles 404, and ignores stale downgrade',async()=>{
  const p=page();
  // 1) 已连接的 SSE 快照（无 code）不能误标为「正在生成配对码…」，且隐藏空白配对码。
  p.run("window.IOSBKConnector.onStatus({session_id:'s-conn',state:'connected',udid:''});");
  assert.equal(p.get('connectorSessionStateText').getAttribute('data-i18n'),'connector.sessionConnected');
  assert.equal(p.get('connectorSessionCodeWrap').classList.contains('hidden'),true);
  assert.equal(p.get('connectorCopyBtn').disabled,true);

  // 2) 未生成/过期配对码时 copyConnectorCommand 不执行复制。
  let copied=0;
  p.app.window.navigator={clipboard:{writeText:()=>{ copied++; return Promise.resolve(); }}};
  p.run("connectorSessionState=null;connectorSelectedPlatform='linux';renderConnectorModalState();copyConnectorCommand();");
  assert.equal(p.get('connectorCopyBtn').disabled,true);
  assert.equal(copied,0);

  // 3) connected 会话遇到 404 时清空会话并恢复重新生成按钮。
  p.app.window.fetch=()=>Promise.resolve({ok:false,status:404,json:()=>Promise.resolve({})});
  p.run("openConnectorModal();connectorSelectedPlatform='linux';connectorSessionState={session_id:'s-gone',state:'connected',code_used:true};renderConnectorModalState();");
  assert.equal(p.get('connectorRegenerateBtn').classList.contains('hidden'),true);
  p.run("pollConnectorSessionOnce();");
  await new Promise(r=>setImmediate(r));
  await new Promise(r=>setImmediate(r));
  assert.equal(p.run('connectorSessionState'),null);
  assert.equal(p.get('connectorRegenerateBtn').classList.contains('hidden'),false);

  // 4) 已到达 paired 终态的会话不会被迟到的 waiting 轮询降级回 Step 2。
  p.run("connectorSessionState={session_id:'s-term',state:'waiting',code:'TERM2345'};connectorCurrentStep=2;");
  p.run("window.IOSBKConnector.onStatus({session_id:'s-term',state:'paired',udid:'U-1'});");
  assert.equal(p.run('connectorCurrentStep'),3);
  p.run("window.IOSBKConnector.onStatus({session_id:'s-term',state:'waiting',code_used:false,udid:''});");
  assert.equal(p.run('connectorSessionState.state'),'paired');
  assert.equal(p.run('connectorCurrentStep'),3);

  // 5) 断开按钮携带 session_id，成功返回后立即从列表移除对应行。
  const calls=[];
  p.app.window.fetch=(url,opts)=>{ calls.push({url,opts}); return Promise.resolve({ok:true,status:200,json:()=>Promise.resolve({disconnected:true})}); };
  p.run("window.IOSBKConnector.onActiveConnectors([{session_id:'s-a',hostname:'MAC-A',os:'darwin',arch:'arm64'}]);");
  const btn=p.get('connectorActiveList').children.list[0].children.list[1];
  btn.handlers.click();
  await new Promise(r=>setImmediate(r));
  await new Promise(r=>setImmediate(r));
  assert.equal(calls.length,1);
  assert.deepEqual(JSON.parse(calls[0].opts.body),{session_id:'s-a'});
  assert.equal(p.get('connectorActiveCount').textContent,'0');
  p.run("closeConnectorModal();");
});
