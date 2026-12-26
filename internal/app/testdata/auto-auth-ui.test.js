'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const {boot, dom, catalogs, apiCatalog, root} = require('./i18n-test-helpers');

function setupAutoAuth(locale = 'en') {
  const app = boot({stored: {iosbk_lang: locale}});
  const nodes = dom(app);
  app.api.register(apiCatalog);
  app.document.querySelector = selector => {
    if (selector === 'meta[name="iosbk-csrf"]') return {content: 'csrf-token'};
    return null;
  };
  const requests = [];
  let nextHandler = () => ({ok: true, text: async () => JSON.stringify({secret_store_available: true, allow_cidrs: [], devices: []})});
  app.window.fetch = (url, options) => {
    requests.push({url, options});
    return Promise.resolve(nextHandler(url, options));
  };
  app.context.confirm = () => true;

  const manualInput = nodes.get('manualCopyInput');
  let selected = false;
  manualInput.select = () => { selected = true; };
  nodes.get('manualCopyBox').classList.add('hidden');
  nodes.get('bindModal').classList.add('hidden');
  nodes.get('settingsModal').classList.add('hidden');
  nodes.get('allowHttpWrap').classList.add('hidden');
  nodes.get('bundleStatus').classList.add('hidden');
  nodes.get('toast').classList.add('hidden');

  const script = fs.readFileSync(path.join(root, 'static/auto-auth.js'), 'utf8');
  vm.runInContext(script, app.context);
  return {
    app,
    nodes,
    requests,
    setFetch(fn) { nextHandler = fn; },
    wasSelected() { return selected; },
    api: app.window.IOSBKAutoAuth,
  };
}

async function run() {
  const DEMO_HASH = 'sha256:c4f95092cdbff9b7535d3842db929eb711cf6d0f79643acca42dd91c56c75c72';

  // 1. loadState renders unbound, bound, and fuse-locked devices and updates on locale switch.
  {
    const s = setupAutoAuth('en');
    s.setFetch(() => ({
      ok: true,
      text: async () => JSON.stringify({
        secret_store_available: true,
        allow_cidrs: ['192.0.2.42/32'],
        devices: [
          {udid: 'DEV-1', name: 'iPhone 16', device_id_hash: DEMO_HASH, configured: false},
          {udid: 'DEV-2', name: 'iPhone 15', device_id_hash: 'sha256:aaaa', configured: true, enabled: true, endpoint: 'https://192.0.2.42:8443', spki_sha256: 'sha256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=', allowed_sources: ['automatic'], pre_unlock_delay_sec: 5, fuse_count: 0, fuse_max: 2, fuse_locked: false},
          {udid: 'DEV-3', name: 'iPhone 14', device_id_hash: 'sha256:bbbb', configured: true, enabled: true, endpoint: 'https://192.0.2.44:8443', fuse_count: 2, fuse_max: 2, fuse_locked: true}
        ]
      })
    }));
    await s.api.loadState();
    assert.equal(s.nodes.get('boundBadge').textContent, '2 / 3 configured');
    assert.match(s.nodes.get('deviceList').innerHTML, /iPhone 16/);
    assert.match(s.nodes.get('deviceList').innerHTML, /Fuse locked/);
    assert.match(s.nodes.get('allowCidrsNote').textContent, /192\.0\.2\.42\/32/);

    s.app.api.setLocale('zh-CN');
    assert.equal(s.nodes.get('boundBadge').textContent, '已配置 2 / 3');
    assert.match(s.nodes.get('deviceList').innerHTML, /已熔断锁定/);

    // 2. Plain HTTP copyDeviceID falls back to manualCopyBox + select.
    s.api.copyDeviceID('DEV-1');
    assert.equal(s.nodes.get('manualCopyBox').classList.contains('hidden'), false);
    assert.equal(s.nodes.get('manualCopyInput').value, DEMO_HASH);
    assert.equal(s.wasSelected(), true);

    // 3. Bind modal blocks forbidden secret keys & device mismatch, then accepts valid bundle + ack.
    s.api.openBindModal('DEV-1');
    s.nodes.get('bundleText').value = JSON.stringify({schema_version: 1, endpoint: 'https://192.0.2.42:8443', device_id_hash: DEMO_HASH, passcode: '246810'});
    s.api.onBundleInput();
    assert.equal(s.nodes.get('bindSubmitBtn').disabled, true);
    assert.match(s.nodes.get('bundleStatus').innerHTML, /passcode/);

    s.nodes.get('bundleText').value = JSON.stringify({
      schema_version: 1, endpoint: 'https://192.0.2.42:8443', device_id_hash: 'sha256:wrong',
      share_b: 'ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8=', hmac_secret: 'whsec_QEFCQ0RFRkdISUpLTE1OT1BRUlNUVVZXWFlaW1xdXl8='
    });
    s.api.onBundleInput();
    assert.equal(s.nodes.get('bindSubmitBtn').disabled, true);

    s.nodes.get('bundleText').value = JSON.stringify({
      schema_version: 1, endpoint: 'https://192.0.2.42:8443', device_id_hash: DEMO_HASH,
      key_id: 'k1', spki_sha256: 'sha256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=',
      share_b: 'ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8=', hmac_secret: 'whsec_QEFCQ0RFRkdISUpLTE1OT1BRUlNUVVZXWFlaW1xdXl8='
    });
    s.api.onBundleInput();
    assert.equal(s.nodes.get('bindSubmitBtn').disabled, true, 'must stay disabled until riskAck checked');
    s.nodes.get('riskAck').checked = true;
    s.app.window.syncBindBtn();
    assert.equal(s.nodes.get('bindSubmitBtn').disabled, false);

    s.setFetch((url, opts) => {
      assert.equal(url, '/api/auto-auth/devices/DEV-1/import');
      assert.equal(opts.method, 'POST');
      assert.equal(new Headers(opts.headers).get('X-IOSBK-CSRF'), 'csrf-token');
      return {ok: true, text: async () => JSON.stringify({ok: true, code: 'api.auto_auth_bound', device: {udid: 'DEV-1', name: 'iPhone 16', device_id_hash: DEMO_HASH, configured: true, enabled: true, endpoint: 'https://192.0.2.42:8443', fuse_count: 0, fuse_max: 2}})};
    });
    await s.api.submitBind();
    assert.equal(s.nodes.get('bindModal').classList.contains('hidden'), true);
    assert.equal(s.nodes.get('bundleText').value, '', 'bundleText must be wiped on close');
    assert.equal(s.nodes.get('boundBadge').textContent, '已配置 3 / 3');

    // 4. Probe calls POST .../probe with CSRF and displays RTT + BLE encrypted.
    s.setFetch((url, opts) => {
      assert.equal(url, '/api/auto-auth/devices/DEV-2/probe');
      assert.equal(opts.method, 'POST');
      return {ok: true, text: async () => JSON.stringify({ok: true, probe: {rtt_ms: 28, ble_encrypted: true}, device: {udid: 'DEV-2', name: 'iPhone 15', configured: true, enabled: true, fuse_count: 0, fuse_max: 2, fuse_locked: false}})};
    });
    await s.api.probeDevice('DEV-2', null);
    assert.match(s.nodes.get('toastMsg').textContent, /28 ms/);
    assert.match(s.nodes.get('toastMsg').textContent, /蓝牙已加密/);

    // 5. HTTPS pinned_spki without SPKI fingerprint is blocked; system_ca without SPKI shows system CA copy.
    s.api.openBindModal('DEV-1');
    s.nodes.get('bundleText').value = JSON.stringify({
      schema_version: 1, endpoint: 'https://192.168.1.42:8443', device_id_hash: DEMO_HASH,
      tls_mode: 'pinned_spki', share_b: 'ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8=', hmac_secret: 'whsec_QEFCQ0RFRkdISUpLTE1OT1BRUlNUVVZXWFlaW1xdXl8='
    });
    s.api.onBundleInput();
    assert.equal(s.nodes.get('bindSubmitBtn').disabled, true);
    assert.match(s.nodes.get('bundleStatus').innerHTML, /SPKI/);

    s.nodes.get('bundleText').value = JSON.stringify({
      schema_version: 1, endpoint: 'https://192.168.1.42:8443', device_id_hash: DEMO_HASH,
      tls_mode: 'system_ca', share_b: 'ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8=', hmac_secret: 'whsec_QEFCQ0RFRkdISUpLTE1OT1BRUlNUVVZXWFlaW1xdXl8='
    });
    s.api.onBundleInput();
    assert.match(s.nodes.get('bundleStatus').innerHTML, /系统 CA/);

    // 6. Settings modal preserves custom allowed_sources (e.g. ["automatic","manual"]) and non-preset delay (20s).
    s.setFetch(() => ({
      ok: true,
      text: async () => JSON.stringify({
        secret_store_available: true,
        allow_cidrs: [],
        devices: [
          {udid: 'DEV-C', name: 'Custom iPhone', device_id_hash: DEMO_HASH, configured: true, enabled: true, endpoint: 'https://192.168.1.42:8443', allowed_sources: ['automatic', 'manual'], pre_unlock_delay_sec: 20, fuse_count: 0, fuse_max: 2}
        ]
      })
    }));
    await s.api.loadState();
    s.api.openSettingsModal('DEV-C');
    assert.match(s.nodes.get('settingsBody').innerHTML, /value="20" selected>20s/);
    s.nodes.get('setAutoOnly').checked = false;
    s.nodes.get('setDelay').value = '20';
    let savedBody = null;
    s.setFetch((url, opts) => {
      savedBody = JSON.parse(opts.body);
      return {ok: true, text: async () => JSON.stringify({ok: true, device: {udid: 'DEV-C', name: 'Custom iPhone', device_id_hash: DEMO_HASH, configured: true, enabled: true, endpoint: 'https://192.168.1.42:8443', allowed_sources: savedBody.allowed_sources, pre_unlock_delay_sec: savedBody.pre_unlock_delay_sec}})};
    });
    await s.api.saveSettings();
    assert.deepEqual(savedBody.allowed_sources, ['automatic', 'manual']);
    assert.equal(savedBody.pre_unlock_delay_sec, 20);
  }

  console.log('unlock companion UI bundle guard, bind, probe, and i18n checks passed');
}

module.exports = run;
if (require.main === module) run().catch(err => { console.error(err); process.exitCode = 1; });
