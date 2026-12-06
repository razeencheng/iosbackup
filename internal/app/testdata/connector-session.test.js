'use strict';
const assert = require('node:assert/strict');
const {test} = require('node:test');
const {boot,dom,pageScript,apiCatalog} = require('./i18n-test-helpers');
const vm = require('node:vm');

function page({meta={}}={}){
  const app=boot(),nodes=dom(app);
  app.api.register(apiCatalog);
  app.api.setLocale('en');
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
  assert.equal(p.get('connectorCommandText').textContent,'curl -fsSL <NAS>/static/connector/install.sh | sh -s -- --server <NAS> --code ABCD2345 --version v1.5.7');

  p.run("window.IOSBKConnector.onStatus({session_id:'s1',state:'connected',udid:''});");
  assert.equal(p.get('connectorCommandText').textContent,'curl -fsSL <NAS>/static/connector/install.sh | sh -s -- --server <NAS> --code ABCD2345 --version v1.5.7');
  assert.equal(p.run('connectorSessionState.state'),'connected');

  p.run("window.IOSBKConnector.onStatus({session_id:'other',state:'failed',udid:'',error_code:'api.connector_disconnected'});");
  assert.equal(p.run('connectorSessionState.session_id'),'s1');
  assert.equal(p.run('connectorSessionState.code'),'ABCD2345');

  p.run("window.IOSBKConnector.onStatus({session_id:'s1',state:'paired',udid:'00008030-DEADBEEF',warning_code:'api.connector_pair_record_permission',warning_detail:'sudo iosbk-connector connect --server <URL> --code <NEW_CODE>'});");
  assert.equal(p.run('connectorSessionState.udid'),'00008030-DEADBEEF');
  assert.equal(p.run('connectorCurrentStep'),3);
  assert.equal(p.get('connectorWarningBox').classList.contains('hidden'),false);
  assert.match(p.get('connectorWarningDetail').textContent,/sudo iosbk-connector connect/);
});

test('connector command handles dev version fallback and custom download base',()=>{
  const pDev=page({meta:{'iosbk-version':'dev','iosbk-connector-download-base':'https://mirror.example.com/connector'}});
  pDev.run("connectorSessionState=null;connectorSelectedPlatform='linux';renderConnectorModalState();");
  const sh=pDev.get('connectorCommandText').textContent;
  assert.match(sh,/--code <CODE>/);
  assert.doesNotMatch(sh,/--version /);
  assert.match(sh,/--download-base https:\/\/mirror\.example\.com\/connector/);

  pDev.run("connectorSelectedPlatform='windows';connectorSessionState={state:'waiting',code:'ABCD2345',session_id:'s1',version:'v1.5.8',download_base_url:'https://mirror.example.com/connector'};renderConnectorModalState();");
  const ps=pDev.get('connectorCommandText').textContent;
  assert.match(ps,/-Version 'v1\.5\.8'/);
  assert.match(ps,/-DownloadBase 'https:\/\/mirror\.example\.com\/connector'/);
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

  p.run("connectorSelectedPlatform='linux';renderConnectorModalState();");
  assert.match(p.get('connectorPrereqText').textContent,/usbmuxd/);

  p.run("connectorSelectedPlatform='macos';renderConnectorModalState();");
  assert.match(p.get('connectorPrereqText').textContent,/sudo/);

  p.app.api.setLocale('zh-CN');
  p.run("connectorSelectedPlatform='windows';renderConnectorModalState();");
  assert.match(p.get('connectorPrereqText').textContent,/iTunes/);
  assert.match(p.get('connectorPrereqText').textContent,/Apple Devices/);
});
