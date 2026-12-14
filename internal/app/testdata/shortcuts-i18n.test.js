'use strict';
const assert = require('node:assert/strict');
const vm = require('node:vm');
const {boot, dom, pageScript, catalogs, apiCatalog} = require('./i18n-test-helpers');

function setupShortcuts(locale = 'en') {
  const app = boot({stored: {iosbk_lang: locale}});
  const nodes = dom(app);
  app.api.register(apiCatalog);
  app.document.querySelector = selector => {
    if (selector === 'meta[name="iosbk-csrf"]') return {content: 'csrf-token'};
    if (selector === 'meta[name="iosbk-hook-token"]') return {content: 'secret-hook-token'};
    return null;
  };
  const requests = [];
  let nextResponse = {ok: true, text: async () => JSON.stringify({ok: true})};
  app.window.fetch = (url, options) => {
    requests.push({url, options});
    return Promise.resolve(nextResponse);
  };
  let reloaded = false;
  app.window.location = {reload() { reloaded = true; }};
  app.context.confirm = () => true;

  const rotated = nodes.get('rotatedCount');
  rotated.dataset.count = '2';
  const online = nodes.get('onlineCount');
  online.dataset.online = '1';
  online.dataset.total = '3';
  const loopback = nodes.get('loopbackWarn');
  loopback.dataset.host = '127.0.0.1:9000';
  const copyBtn = nodes.get('copyBtn-device1');
  copyBtn.setAttribute('data-aria-key', 'shortcuts.copyDeviceAria');
  copyBtn.dataset.ariaKey = 'shortcuts.copyDeviceAria';
  copyBtn.dataset.deviceName = 'My iPhone';
  copyBtn.dataset.url = 'http://10.0.1.5:9000/hooks/backup/2fd4e1c67a2d28fced849ee1bb76e7391b93eb12?token=secret-hook-token';

  const result = nodes.get('result');
  result.classList.add('hidden');
  const manualBox = nodes.get('manualCopyBox');
  manualBox.classList.add('hidden');
  const manualInput = nodes.get('manualCopyInput');
  let selected = false;
  manualInput.select = () => { selected = true; };

  vm.runInContext(pageScript('shortcuts.html'), app.context);
  return {
    app,
    nodes,
    requests,
    setResponse(resp) { nextResponse = resp; },
    wasReloaded() { return reloaded; },
    wasSelected() { return selected; },
    evaluate(code) { return vm.runInContext(code, app.context); },
  };
}

async function run() {
  // 1. Dynamic counters and device aria-labels re-render with parameters on DOMContentLoaded and locale changes (never literal {count}/{online}/{total}).
  {
    const s = setupShortcuts('en');
    s.evaluate('renderLocale()');
    assert.equal(s.nodes.get('rotatedCount').textContent, 'Regenerated 2 time(s)');
    assert.equal(s.nodes.get('onlineCount').textContent, '1 of 3 online');
    assert.equal(s.nodes.get('loopbackWarn').textContent, catalogs.en['shortcuts.loopbackWarn'].replace('{host}', '127.0.0.1:9000'));
    assert.equal(s.nodes.get('copyBtn-device1').getAttribute('aria-label'), 'Copy trigger URL for My iPhone');

    s.app.api.setLocale('zh-CN');
    assert.equal(s.nodes.get('rotatedCount').textContent, '已重新生成 2 次');
    assert.equal(s.nodes.get('onlineCount').textContent, '1 / 3 台在线');
    assert.equal(s.nodes.get('loopbackWarn').textContent, catalogs['zh-CN']['shortcuts.loopbackWarn'].replace('{host}', '127.0.0.1:9000'));
    assert.equal(s.nodes.get('copyBtn-device1').getAttribute('aria-label'), '复制 My iPhone 的触发链接');
  }

  // 2. act('enable') failure displays localized message_code and re-translates when locale changes; does not send forbidden Sec-Fetch-Site.
  {
    const s = setupShortcuts('en');
    s.setResponse({
      ok: false,
      text: async () => JSON.stringify({error: 'stale', message_code: 'api.hook_unavailable', params: {}}),
    });
    const btn = s.nodes.get('enableBtn');
    await s.evaluate("act('enable', document.getElementById('enableBtn'))");
    assert.equal(s.wasReloaded(), false);
    assert.equal(btn.disabled, false);
    assert.equal(s.nodes.get('result').classList.contains('hidden'), false);
    assert.equal(s.nodes.get('result').textContent, apiCatalog.en['api.hook_unavailable']);
    const reqHeaders = new Headers(s.requests[0].options.headers);
    assert.equal(reqHeaders.get('X-IOSBK-CSRF'), 'csrf-token');
    assert.equal(reqHeaders.get('Accept-Language'), 'en');
    assert.equal(reqHeaders.get('Sec-Fetch-Site'), null, 'browser script must not set forbidden Sec-Fetch-Site header');

    s.app.api.setLocale('zh-CN');
    assert.equal(s.nodes.get('result').textContent, apiCatalog['zh-CN']['api.hook_unavailable'], 'error feedback must re-translate on locale change');
  }

  // 3. testNow() sends POST to same-origin relative path with X-IOSBK-Hook-Token header and re-translates response.
  {
    const s = setupShortcuts('en');
    const btn = s.nodes.get('testBtn-device1');
    btn.dataset.path = '/hooks/backup/2fd4e1c67a2d28fced849ee1bb76e7391b93eb12';
    s.setResponse({
      ok: true,
      text: async () => JSON.stringify({ok: true, message_code: 'api.backup_started', params: {}, device: {name: 'My iPhone'}}),
    });
    await s.evaluate("testNow(document.getElementById('testBtn-device1'))");
    assert.equal(s.requests[0].url, '/hooks/backup/2fd4e1c67a2d28fced849ee1bb76e7391b93eb12');
    assert.equal(s.requests[0].options.method, 'POST');
    const headers = new Headers(s.requests[0].options.headers);
    assert.equal(headers.get('X-IOSBK-Hook-Token'), 'secret-hook-token');
    assert.equal(s.nodes.get('result').textContent, 'My iPhone · ' + apiCatalog.en['api.backup_started']);
    s.app.api.setLocale('zh-CN');
    assert.equal(s.nodes.get('result').textContent, 'My iPhone · ' + apiCatalog['zh-CN']['api.backup_started']);
  }

  // 4. Plain HTTP copyUrl fallback shows selectable manualCopyInput and localized guidance (not fake green Copied).
  {
    const s = setupShortcuts('en');
    s.evaluate("copyUrl(document.getElementById('copyBtn-device1'))");
    assert.equal(s.nodes.get('manualCopyBox').classList.contains('hidden'), false);
    assert.equal(s.nodes.get('manualCopyInput').value, 'http://10.0.1.5:9000/hooks/backup/2fd4e1c67a2d28fced849ee1bb76e7391b93eb12?token=secret-hook-token');
    assert.equal(s.wasSelected(), true);
    assert.equal(s.nodes.get('result').classList.contains('ok'), false, 'unavailable clipboard must not render as copied success');
    assert.equal(s.nodes.get('result').textContent, catalogs.en['shortcuts.copyManual']);
    s.app.api.setLocale('zh-CN');
    assert.equal(s.nodes.get('result').textContent, catalogs['zh-CN']['shortcuts.copyManual']);
  }

  // 5. Shortcut job source is localized in both locales.
  assert.equal(catalogs.en['jobs.source.shortcut'], 'Shortcut backup');
  assert.equal(catalogs['zh-CN']['jobs.source.shortcut'], '快捷指令备份');

  // 6. hook_confirm.html re-translates server notices & status results on live locale switch, and marks failed status as bad.
  {
    const app = boot({stored: {iosbk_lang: 'en'}});
    const nodes = dom(app);
    app.api.register(apiCatalog);
    const notice = nodes.get('gateNotice');
    notice.setAttribute('data-api-code', 'api.low_battery');
    notice.setAttribute('data-api-params', JSON.stringify({battery: 12, min_battery: 20}));
    const btnA = nodes.get('btnA');
    btnA.dataset.path = '/hooks/backup/aaa';
    btnA.dataset.statusPath = '/hooks/status/aaa';
    const btnB = nodes.get('btnB');
    btnB.dataset.path = '/hooks/backup/bbb';
    btnB.dataset.statusPath = '/hooks/status/bbb';
    app.document.querySelector = sel => sel === 'meta[name="iosbk-hook-token"]' ? {content: 'tok'} : null;
    app.document.querySelectorAll = sel => {
      if (sel === '[data-api-code]') return [notice];
      if (sel === '.js-hook-trigger') return [btnA, btnB];
      return [];
    };
    const requests = [];
    let nextResp = null;
    app.window.fetch = (url, opts) => {
      requests.push({url, opts});
      return Promise.resolve(nextResp);
    };
    vm.runInContext(pageScript('hook_confirm.html'), app.context);
    vm.runInContext('renderLocale()', app.context);
    assert.match(notice.textContent, /12%/);
    app.api.setLocale('zh-CN');
    assert.match(notice.textContent, /12%/);
    assert.notEqual(notice.textContent, apiCatalog.en['api.low_battery'].replace('{battery}', '12').replace('{min_battery}', '20'));

    nextResp = {ok: true, text: async () => JSON.stringify({ok: true, message_code: 'api.backup_started', device: {name: 'My iPhone'}, backup_job_id: 'job-1'})};
    await vm.runInContext("triggerBackup(document.getElementById('btnA'))", app.context);
    assert.equal(btnA.disabled, false);
    assert.equal(btnB.disabled, false);

    nextResp = {ok: true, text: async () => JSON.stringify({ok: true, message_code: 'api.storage_unavailable', message: 'disk full', device: {name: 'My iPhone', state: 'failed'}})};
    await vm.runInContext('checkStatus()', app.context);
    assert.equal(requests.at(-1).url, '/hooks/status/aaa');
    const box = nodes.get('confirmResult');
    assert.equal(box.classList.contains('bad'), true, 'failed backup status must not render as green ok');
    assert.equal(box.textContent, 'My iPhone · ' + apiCatalog['zh-CN']['api.storage_unavailable']);
    app.api.setLocale('en');
    assert.equal(box.textContent, 'My iPhone · ' + apiCatalog.en['api.storage_unavailable'], 'status feedback must re-translate on live locale switch');
  }

  console.log('shortcuts page localization, POST trigger, error display and HTTP copy fallback checks passed');
}

module.exports = run;
if (require.main === module) run().catch(error => { console.error(error); process.exitCode = 1; });
