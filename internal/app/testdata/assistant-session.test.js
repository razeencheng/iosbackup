'use strict';
const assert = require('node:assert/strict');
const {test} = require('node:test');
const {boot,dom,pageScript} = require('./i18n-test-helpers');
const vm = require('node:vm');

// 回归：SSE 快照的 assistant_session 不含配对码（服务端不下发明文），
// 它曾把本地带 code 的会话整体覆盖，导致命令里的配对码退回占位符。
function page(){
  const app=boot(),nodes=dom(app);
  app.api.setLocale('en');
  vm.runInContext(pageScript('index.html'),app.context);
  return {app,nodes,run:c=>vm.runInContext(c,app.context),get:id=>app.document.getElementById(id)};
}

test('assistant SSE status keeps the local pairing code',()=>{
  const p=page();
  // 模拟页面建会话成功后的本地状态（带 code）。
  p.run("assistantSessionState={state:'waiting',code:'ABCD2345',session_id:'s1'};assistantSelectedPlatform='linux';renderAssistantModalState();");
  assert.equal(p.get('assistantCommandText').textContent,'curl -fsSL <NAS>/static/assistant/install.sh | sh -s -- --server <NAS> --code ABCD2345');
  // SSE 推送同会话的状态（无 code）→ 必须保留 code，只合并状态。
  p.run("window.IOSBKAssistant.onStatus({session_id:'s1',state:'connected',udid:'',error:''});");
  assert.equal(p.get('assistantCommandText').textContent,'curl -fsSL <NAS>/static/assistant/install.sh | sh -s -- --server <NAS> --code ABCD2345');
  assert.equal(p.run('assistantSessionState.state'),'connected');
  // 推送别的会话（服务端残留）→ 必须忽略，不能覆盖当前会话。
  p.run("window.IOSBKAssistant.onStatus({session_id:'other',state:'failed',udid:'',error:'stale'});");
  assert.equal(p.run('assistantSessionState.session_id'),'s1');
  assert.equal(p.run('assistantSessionState.code'),'ABCD2345');
  // paired 推送携带 udid → 合并并进入结果步骤。
  p.run("window.IOSBKAssistant.onStatus({session_id:'s1',state:'paired',udid:'00008030- DEADBEEF',error:''});");
  assert.equal(p.run('assistantSessionState.udid'),'00008030- DEADBEEF');
  assert.equal(p.run('assistantCurrentStep'),3);
});

test('assistant command shows a placeholder instead of a fake code before the session exists',()=>{
  const p=page();
  p.run("assistantSessionState=null;assistantSelectedPlatform='linux';renderAssistantModalState();");
  assert.match(p.get('assistantCommandText').textContent,/--code <CODE>/);
  assert.doesNotMatch(p.get('assistantCommandText').textContent,/XXXXXXXX/);
});
