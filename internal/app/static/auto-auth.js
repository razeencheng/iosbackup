(function(){
  'use strict';

  var FORBIDDEN_KEYS = new Set([
    'passcode','pin','password','share_a','share_a_b64',
    'ct','ciphertext','ciphertext_b64','tag','tag_b64',
    'nonce','nonce_b64','salt','salt_b64',
    'wifi_pass','wifi_psk','psk','ble_passkey','private_key'
  ]);

  var csrfMeta = document.querySelector('meta[name="iosbk-csrf"]');
  var csrf = csrfMeta ? csrfMeta.content : '';
  var state = {secret_store_available: true, config_load_failed: false, allow_cidrs: [], devices: []};
  var activeUDID = '';
  var settingsInitAutoOnly = true;
  var settingsOrigSources = ['automatic'];
  var parsedBundle = null;
  var parsedAllowHTTP = false;
  var toastTimer = null;
  var toastState = null;
  var toastSeq = 0;

  function tr(key, params){ return IOSBKI18n.t(key, params); }
  function esc(s){
    return String(s == null ? '' : s).replace(/[&<>"']/g, function(m){
      return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[m];
    });
  }
  function shortSPKI(pin){
    if(!pin || pin.length <= 24){ return pin || ''; }
    return pin.slice(0, 16) + '…' + pin.slice(-7);
  }
  function findDevice(udid){
    for(var i = 0; i < state.devices.length; i++){
      if(state.devices[i].udid === udid){ return state.devices[i]; }
    }
    return null;
  }
  function formatAllowedSources(dev){
    var sources = Array.isArray(dev.allowed_sources) && dev.allowed_sources.length ? dev.allowed_sources : ['automatic'];
    if(sources.length === 1 && sources[0] === 'automatic'){ return tr('autoauth.modeAutoOnly'); }
    var labels = sources.map(function(s){
      if(s === 'automatic'){ return tr('autoauth.sourceAutomatic'); }
      if(s === 'manual'){ return tr('autoauth.sourceManual'); }
      if(s === 'shortcut'){ return tr('autoauth.sourceShortcut'); }
      return s;
    });
    return tr('autoauth.modeCustom', {sources: labels.join(' / ')});
  }

  function setLang(l){ IOSBKI18n.setLocale(l); }
  function toggleMenu(){
    var d = document.getElementById('menuDropdown'), btn = document.getElementById('menuBtn');
    if(!d){ return; }
    var open = d.classList.toggle('hidden') === false;
    if(btn){ btn.setAttribute('aria-expanded', String(open)); }
    if(!open && window.IOSBKTermHints){ window.IOSBKTermHints.close(d); }
  };
  function closeMenu(restoreFocus){
    var d = document.getElementById('menuDropdown'), btn = document.getElementById('menuBtn');
    var wasOpen = !!(d && !d.classList.contains('hidden'));
    if(d){ d.classList.add('hidden'); }
    if(btn){ btn.setAttribute('aria-expanded', 'false'); }
    if(window.IOSBKTermHints){ window.IOSBKTermHints.close(d); }
    if(restoreFocus && wasOpen && btn){ btn.focus(); }
  }
  document.addEventListener('click', function(e){
    var btn = document.getElementById('menuBtn'), d = document.getElementById('menuDropdown');
    if(window.IOSBKTermHints && window.IOSBKTermHints.isTooltipTarget && window.IOSBKTermHints.isTooltipTarget(e.target)){ return; }
    if(d && !d.classList.contains('hidden') && btn && !btn.contains(e.target) && !d.contains(e.target)){ closeMenu(); }
  });
  document.addEventListener('keydown', function(e){
    if(e.key !== 'Escape' || e.defaultPrevented){ return; }
    var bindModal = document.getElementById('bindModal');
    if(bindModal && !bindModal.classList.contains('hidden')){ e.preventDefault(); window.closeBindModal(); return; }
    var setModal = document.getElementById('settingsModal');
    if(setModal && !setModal.classList.contains('hidden')){ e.preventDefault(); window.closeSettingsModal(); return; }
    var d = document.getElementById('menuDropdown');
    if(d && !d.classList.contains('hidden')){ e.preventDefault(); closeMenu(true); }
  });

  function renderToast(){
    var box = document.getElementById('toast'), msg = document.getElementById('toastMsg');
    if(!box || !msg){ return; }
    if(!toastState || Date.now() >= toastState.expiresAt){ box.classList.add('hidden'); return; }
    msg.textContent = toastState.payload
      ? IOSBKI18n.message(toastState.payload, toastState.fallbackKey || 'autoauth.actionFailed')
      : tr(toastState.key, toastState.params);
    var icon = document.getElementById('toastIcon');
    if(icon){
      var use = typeof icon.querySelector === 'function' ? icon.querySelector('use') : null;
      if(use){ use.setAttribute('href', '/static/ui-icons.svg#icon-' + (toastState.isError ? 'alert' : 'check-circle')); }
      if(icon.style){ icon.style.color = toastState.isError ? '#FF8A80' : '#5FD0A0'; }
    }
    box.classList.remove('hidden');
  }
  function showToast(opts, isErr){
    var box = document.getElementById('toast');
    if(!box){ return; }
    var seq = ++toastSeq;
    toastState = Object.assign({fallbackKey: 'autoauth.actionFailed', isError: !!isErr, expiresAt: Date.now() + 2800, seq: seq}, opts || {});
    renderToast();
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function(){
      if(toastState && toastState.seq === seq){ toastState = null; box.classList.add('hidden'); }
    }, 2800);
  }

  async function parseJSONSafe(res){
    try {
      var raw = await res.text();
      return raw ? JSON.parse(raw) : null;
    } catch(_){ return null; }
  }

  async function loadState(){
    try {
      var res = await IOSBKI18n.fetch('/api/auto-auth/state', {headers: {'Accept': 'application/json'}});
      var data = await parseJSONSafe(res);
      if(!res.ok || !data){
        showToast(data ? {payload: data, fallbackKey: 'autoauth.loadFailed'} : {key: 'autoauth.loadFailed'}, true);
        return;
      }
      state = {
        secret_store_available: !!data.secret_store_available,
        config_load_failed: !!data.config_load_failed,
        allow_cidrs: Array.isArray(data.allow_cidrs) ? data.allow_cidrs : [],
        devices: Array.isArray(data.devices) ? data.devices : []
      };
      render();
    } catch(_){
      showToast({key: 'autoauth.loadFailed'}, true);
    }
  }

  function render(){
    IOSBKI18n.apply();
    var warn = document.getElementById('secretStoreWarn');
    if(warn){ warn.classList.toggle('hidden', state.secret_store_available); }
    var loadWarn = document.getElementById('configLoadWarn');
    if(loadWarn){ loadWarn.classList.toggle('hidden', !state.config_load_failed); }

    var cidrsNote = document.getElementById('allowCidrsNote');
    if(cidrsNote){
      if(state.allow_cidrs.length){
        cidrsNote.textContent = tr('autoauth.advCurrentCidrs', {cidrs: state.allow_cidrs.join(', ')});
        cidrsNote.classList.remove('hidden');
      } else {
        cidrsNote.classList.add('hidden');
      }
    }

    var badge = document.getElementById('boundBadge');
    if(badge){
      if(state.devices.length){
        var bound = state.devices.filter(function(d){ return d.configured; }).length;
        badge.textContent = tr('autoauth.boundCount', {bound: bound, total: state.devices.length});
        badge.classList.remove('hidden');
      } else {
        badge.classList.add('hidden');
      }
    }

    var list = document.getElementById('deviceList');
    if(!list){ return; }
    if(!state.devices.length){
      list.innerHTML = '<div class="aa-empty">' + esc(tr('autoauth.emptyDevices')) + '</div>';
      return;
    }
    var bindDisabled = (!state.secret_store_available || state.config_load_failed) ? ' disabled' : '';
    list.innerHTML = state.devices.map(function(d){
      var safeUdid = esc(d.udid);
      var safeName = esc(d.name || d.udid);
      if(!d.configured){
        return '<div class="aa-row">'
          + '<div class="aa-row-main">'
          + '<div class="aa-row-head"><span class="aa-dev-name">' + safeName + '</span>'
          + '<span class="iosbk-badge iosbk-badge-neutral">' + esc(tr('autoauth.statusUnbound')) + '</span></div>'
          + '<div class="aa-row-desc">' + esc(tr('autoauth.unboundDesc')) + '</div>'
          + '</div>'
          + '<div class="aa-row-actions">'
          + '<button type="button" class="iosbk-btn iosbk-btn-sm" data-action="copy" data-udid="' + safeUdid + '" aria-label="' + esc(tr('autoauth.copyIdAria', {name: d.name || d.udid})) + '">' + esc(tr('autoauth.copyId')) + '</button>'
          + '<button type="button" class="iosbk-btn iosbk-btn-sm iosbk-btn-primary" data-action="bind" data-udid="' + safeUdid + '"' + bindDisabled + '>' + esc(tr('autoauth.bindBtn')) + '</button>'
          + '</div></div>';
      }
      if(d.fuse_locked){
        return '<div class="aa-row is-locked">'
          + '<div class="aa-row-main">'
          + '<div class="aa-row-head"><span class="aa-dev-name">' + safeName + '</span>'
          + '<span class="iosbk-badge iosbk-badge-red"><svg class="ui-icon" style="width:13px;height:13px" aria-hidden="true"><use href="/static/ui-icons.svg#icon-lock"></use></svg>' + esc(tr('autoauth.statusLocked')) + '</span></div>'
          + '<div class="aa-row-desc">' + esc(tr('autoauth.lockedDesc')) + '</div>'
          + '</div>'
          + '<div class="aa-row-actions">'
          + '<button type="button" class="iosbk-btn iosbk-btn-sm iosbk-btn-danger" data-action="probe" data-udid="' + safeUdid + '">' + esc(tr('autoauth.recheckBtn')) + '</button>'
          + '<button type="button" class="iosbk-btn iosbk-btn-sm" data-action="settings" data-udid="' + safeUdid + '">' + esc(tr('autoauth.settingsBtn')) + '</button>'
          + '</div></div>';
      }
      var statusBadge = d.enabled
        ? '<span class="iosbk-badge iosbk-badge-teal">' + esc(tr('autoauth.statusReady')) + '</span>'
        : '<span class="iosbk-badge iosbk-badge-neutral">' + esc(tr('autoauth.statusPaused')) + '</span>';
      if(d.cooldown_until){
        statusBadge += '<span class="iosbk-badge iosbk-badge-amber">' + esc(tr('autoauth.statusCooldown')) + '</span>';
      }
      var desc = '';
      if(d.cooldown_until){
        desc = tr('autoauth.cooldownDesc', {until: IOSBKI18n.formatDate(d.cooldown_until)});
      } else if(d.enabled){
        desc = tr('autoauth.readyDesc', {mode: formatAllowedSources(d), count: d.fuse_count || 0, max: d.fuse_max || 2});
      } else {
        desc = tr('autoauth.pausedDesc');
      }
      return '<div class="aa-row">'
        + '<div class="aa-row-main">'
        + '<div class="aa-row-head"><span class="aa-dev-name">' + safeName + '</span>' + statusBadge + '</div>'
        + '<div class="aa-row-desc">' + esc(desc) + '</div>'
        + '</div>'
        + '<div class="aa-row-actions">'
        + '<button type="button" class="tgl b' + (d.enabled ? ' on' : '') + '" role="switch" aria-checked="' + String(!!d.enabled) + '" aria-label="' + esc(tr('autoauth.toggleAria', {name: d.name || d.udid})) + '" data-action="toggle" data-udid="' + safeUdid + '"><span class="tgl-knob"></span></button>'
        + '<button type="button" class="iosbk-btn iosbk-btn-sm" data-action="probe" data-udid="' + safeUdid + '">' + esc(tr('autoauth.testBtn')) + '</button>'
        + '<button type="button" class="iosbk-btn iosbk-btn-sm" data-action="settings" data-udid="' + safeUdid + '">' + esc(tr('autoauth.settingsBtn')) + '</button>'
        + '</div></div>';
    }).join('');
  }

  function hideManualCopy(){
    var box = document.getElementById('manualCopyBox');
    if(box){ box.classList.add('hidden'); }
  }
  function showManualCopy(text){
    var box = document.getElementById('manualCopyBox');
    var input = document.getElementById('manualCopyInput');
    if(box && input){
      input.value = text;
      box.classList.remove('hidden');
      if(typeof input.focus === 'function'){ input.focus(); }
      if(typeof input.select === 'function'){ input.select(); }
    }
    showToast({key: 'autoauth.copyManual'}, false);
  }
  function fallbackExecCopy(text){
    if(typeof document.execCommand !== 'function'){ return false; }
    var field = document.createElement('textarea');
    var prev = document.activeElement;
    field.value = text;
    field.setAttribute('readonly', '');
    field.style.cssText = 'position:fixed;left:0;top:0;opacity:0;width:1px;height:1px';
    document.body.appendChild(field);
    field.select();
    var ok = false;
    try { ok = !!document.execCommand('copy'); } catch(_){ ok = false; }
    field.remove();
    if(prev && prev.isConnected && typeof prev.focus === 'function'){ prev.focus(); }
    return ok;
  }
  function copyDeviceID(udid){
    var d = findDevice(udid);
    if(!d || !d.device_id_hash){ return; }
    hideManualCopy();
    var text = d.device_id_hash;
    if(navigator.clipboard && navigator.clipboard.writeText){
      navigator.clipboard.writeText(text).then(function(){
        showToast({key: 'autoauth.copied'}, false);
      }, function(){
        if(fallbackExecCopy(text)){ showToast({key: 'autoauth.copied'}, false); return; }
        showManualCopy(text);
      });
      return;
    }
    if(fallbackExecCopy(text)){
      showToast({key: 'autoauth.copied'}, false);
      return;
    }
    showManualCopy(text);
  }

  async function toggleDevice(udid, btn){
    var d = findDevice(udid);
    if(!d || d.fuse_locked){ return; }
    if(btn){ btn.disabled = true; }
    try {
      var res = await IOSBKI18n.fetch('/api/auto-auth/devices/' + encodeURIComponent(udid), {
        method: 'PATCH',
        headers: {'Content-Type': 'application/json', 'X-IOSBK-CSRF': csrf},
        body: JSON.stringify({enabled: !d.enabled})
      });
      var data = await parseJSONSafe(res);
      if(!res.ok){
        showToast(data ? {payload: data} : {key: 'autoauth.actionFailed'}, true);
        return;
      }
      if(data && data.device){ updateDeviceInState(data.device); }
      showToast(data ? {payload: data} : {key: 'autoauth.actionFailed'}, false);
    } catch(_){
      showToast({key: 'autoauth.actionFailed'}, true);
    } finally {
      if(btn){ btn.disabled = false; }
    }
  }

  async function probeDevice(udid, btn){
    var d = findDevice(udid);
    if(!d){ return; }
    var wasLocked = !!d.fuse_locked;
    if(btn){ btn.disabled = true; }
    try {
      var res = await IOSBKI18n.fetch('/api/auto-auth/devices/' + encodeURIComponent(udid) + '/probe', {
        method: 'POST',
        headers: {'X-IOSBK-CSRF': csrf}
      });
      var data = await parseJSONSafe(res);
      if(!res.ok){
        showToast(data ? {payload: data} : {key: 'autoauth.actionFailed'}, true);
        return;
      }
      var next = data && data.device ? data.device : d;
      if(data && data.device){ updateDeviceInState(data.device); }
      if(next.fuse_locked){
        showToast({key: 'autoauth.probeStillLocked', params: {count: next.fuse_count || 2, max: next.fuse_max || 2}}, true);
      } else if(wasLocked){
        showToast({key: 'autoauth.probeRecovered', params: {max: next.fuse_max || 2}}, false);
      } else {
        var tele = data && data.probe ? data.probe : {};
        var bleKey = tele.ble_encrypted ? 'autoauth.bleEncrypted' : (tele.ble_connected ? 'autoauth.bleConnected' : 'autoauth.bleStandby');
        showToast({key: 'autoauth.probeOk', params: {rtt: tele.rtt_ms || 0, ble: tr(bleKey)}}, false);
      }
    } catch(_){
      showToast({key: 'autoauth.actionFailed'}, true);
    } finally {
      if(btn){ btn.disabled = false; }
    }
  }

  function updateDeviceInState(dev){
    for(var i = 0; i < state.devices.length; i++){
      if(state.devices[i].udid === dev.udid){
        state.devices[i] = dev;
        render();
        return;
      }
    }
    state.devices.push(dev);
    render();
  }

  /* Bind Modal */
  function scanForbiddenKeys(obj, found){
    if(!obj || typeof obj !== 'object'){ return; }
    if(Array.isArray(obj)){
      for(var i = 0; i < obj.length; i++){ scanForbiddenKeys(obj[i], found); }
      return;
    }
    var keys = Object.keys(obj);
    for(var j = 0; j < keys.length; j++){
      var k = keys[j];
      if(FORBIDDEN_KEYS.has(k.toLowerCase()) && found.indexOf(k) < 0){ found.push(k); }
      if(obj[k] && typeof obj[k] === 'object'){ scanForbiddenKeys(obj[k], found); }
    }
  }

  function openBindModal(udid){
    var d = findDevice(udid);
    if(!d){ return; }
    activeUDID = udid;
    parsedBundle = null;
    parsedAllowHTTP = false;
    var title = document.getElementById('bindTitle');
    if(title){ title.textContent = tr(d.configured ? 'autoauth.setReplace' : 'autoauth.bindBtn'); }
    var sub = document.getElementById('bindSub');
    if(sub){ sub.textContent = d.name || d.udid; }
    var ta = document.getElementById('bundleText');
    if(ta){ ta.value = ''; }
    var st = document.getElementById('bundleStatus');
    if(st){ st.className = 'aa-status-line hidden'; st.textContent = ''; }
    var httpWrap = document.getElementById('allowHttpWrap');
    var httpCheck = document.getElementById('allowHttpCheck');
    if(httpWrap){ httpWrap.classList.add('hidden'); }
    if(httpCheck){ httpCheck.checked = false; }
    var ack = document.getElementById('riskAck');
    if(ack){ ack.checked = false; }
    syncBindBtn();
    var modal = document.getElementById('bindModal');
    if(modal){ modal.classList.remove('hidden'); }
  };

  function closeBindModal(){
    var ta = document.getElementById('bundleText');
    if(ta){ ta.value = ''; }
    parsedBundle = null;
    parsedAllowHTTP = false;
    var modal = document.getElementById('bindModal');
    if(modal){ modal.classList.add('hidden'); }
  };

  function setBundleStatus(cls, msg){
    var box = document.getElementById('bundleStatus');
    if(!box){ return; }
    if(!cls){
      box.className = 'aa-status-line hidden';
      box.textContent = '';
      return;
    }
    var icon = cls === 'ok' ? 'check-circle' : 'alert';
    box.className = 'aa-status-line ' + cls;
    box.innerHTML = '<svg class="ui-icon" style="margin-top:1px" aria-hidden="true"><use href="/static/ui-icons.svg#icon-' + icon + '"></use></svg><span>' + esc(msg) + '</span>';
  }

  function onBundleInput(){
    var ta = document.getElementById('bundleText');
    var httpWrap = document.getElementById('allowHttpWrap');
    var httpCheck = document.getElementById('allowHttpCheck');
    var raw = ta ? ta.value.trim() : '';
    parsedBundle = null;
    parsedAllowHTTP = false;
    if(httpWrap){ httpWrap.classList.add('hidden'); }
    if(!raw){
      setBundleStatus('', '');
      syncBindBtn();
      return;
    }
    var data;
    try { data = JSON.parse(raw); } catch(_){
      setBundleStatus('err', tr('autoauth.bundleInvalidJson'));
      syncBindBtn();
      return;
    }
    var bad = [];
    scanForbiddenKeys(data, bad);
    if(bad.length){
      setBundleStatus('err', tr('autoauth.bundleForbidden', {fields: bad.join(', ')}));
      syncBindBtn();
      return;
    }
    var b = (data && data.bundle && typeof data.bundle === 'object') ? data.bundle : data;
    var d = findDevice(activeUDID);
    if(!d || !b || b.device_id_hash !== d.device_id_hash){
      setBundleStatus('err', tr('autoauth.bundleMismatch'));
      syncBindBtn();
      return;
    }
    var ep = typeof b.endpoint === 'string' ? b.endpoint.trim() : '';
    var isHTTPS = /^https:\/\/[^/\s]+$/i.test(ep);
    var isHTTP = /^http:\/\/[^/\s]+$/i.test(ep);
    if((!isHTTPS && !isHTTP) || !b.share_b || !/^whsec_/.test(b.hmac_secret || '')){
      setBundleStatus('err', tr('autoauth.bundleIncomplete'));
      syncBindBtn();
      return;
    }
    var tlsMode = typeof b.tls_mode === 'string' ? b.tls_mode.trim() : '';
    var spki = typeof b.spki_sha256 === 'string' ? b.spki_sha256.trim() : '';
    if(!tlsMode){ tlsMode = isHTTP ? 'none' : 'pinned_spki'; }
    if(isHTTP){
      if(tlsMode !== 'none'){
        setBundleStatus('err', tr('autoauth.bundleIncomplete'));
        syncBindBtn();
        return;
      }
      if(httpWrap){ httpWrap.classList.remove('hidden'); }
      if(!httpCheck || !httpCheck.checked){
        setBundleStatus('warn', tr('autoauth.bundleHttpWarn', {endpoint: ep}));
        syncBindBtn();
        return;
      }
      parsedBundle = b;
      parsedAllowHTTP = true;
      setBundleStatus('ok', tr('autoauth.bundleValidHttp', {endpoint: ep}));
      syncBindBtn();
      return;
    }
    if(tlsMode === 'pinned_spki'){
      if(!/^sha256:[A-Za-z0-9+/=]{43,64}$/.test(spki)){
        setBundleStatus('err', tr('autoauth.bundleSpkiRequired'));
        syncBindBtn();
        return;
      }
      parsedBundle = b;
      setBundleStatus('ok', tr('autoauth.bundleValid', {endpoint: ep}));
      syncBindBtn();
      return;
    }
    if(tlsMode === 'system_ca'){
      if(spki && !/^sha256:[A-Za-z0-9+/=]{43,64}$/.test(spki)){
        setBundleStatus('err', tr('autoauth.bundleSpkiRequired'));
        syncBindBtn();
        return;
      }
      parsedBundle = b;
      setBundleStatus('ok', tr(spki ? 'autoauth.bundleValid' : 'autoauth.bundleValidSystemCA', {endpoint: ep}));
      syncBindBtn();
      return;
    }
    setBundleStatus('err', tr('autoauth.bundleIncomplete'));
    syncBindBtn();
  };

  function syncBindBtn(){
    var ack = document.getElementById('riskAck');
    var btn = document.getElementById('bindSubmitBtn');
    if(btn){ btn.disabled = !(parsedBundle && ack && ack.checked); }
  };

  async function submitBind(){
    if(!parsedBundle || !activeUDID){ return; }
    var btn = document.getElementById('bindSubmitBtn');
    var bundlePayload = parsedBundle;
    var allowHTTP = parsedAllowHTTP;
    if(btn){ btn.disabled = true; }
    try {
      var res = await IOSBKI18n.fetch('/api/auto-auth/devices/' + encodeURIComponent(activeUDID) + '/import', {
        method: 'POST',
        headers: {'Content-Type': 'application/json', 'X-IOSBK-CSRF': csrf},
        body: JSON.stringify({
          bundle: bundlePayload,
          risk_acknowledged: true,
          allow_insecure_http: allowHTTP
        })
      });
      var data = await parseJSONSafe(res);
      if(!res.ok){
        showToast(data ? {payload: data} : {key: 'autoauth.actionFailed'}, true);
        if(btn){ syncBindBtn(); }
        return;
      }
      closeBindModal();
      if(data && data.device){ updateDeviceInState(data.device); } else { await loadState(); }
      showToast(data ? {payload: data} : {key: 'autoauth.actionFailed'}, false);
    } catch(_){
      showToast({key: 'autoauth.actionFailed'}, true);
      if(btn){ syncBindBtn(); }
    }
  };

  /* Settings Modal */
  function openSettingsModal(udid){
    var d = findDevice(udid);
    if(!d || !d.configured){ return; }
    activeUDID = udid;
    settingsOrigSources = Array.isArray(d.allowed_sources) && d.allowed_sources.length ? d.allowed_sources.slice() : ['automatic'];
    settingsInitAutoOnly = settingsOrigSources.length === 1 && settingsOrigSources[0] === 'automatic';
    var sub = document.getElementById('setSub');
    if(sub){ sub.textContent = d.name || d.udid; }
    var delay = typeof d.pre_unlock_delay_sec === 'number' ? d.pre_unlock_delay_sec : 5;
    var delayOpts = [0, 5, 10, 15];
    if(delayOpts.indexOf(delay) < 0){ delayOpts.push(delay); delayOpts.sort(function(a, b){ return a - b; }); }
    var delayOptionsHTML = delayOpts.map(function(v){
      return '<option value="' + v + '"' + (delay === v ? ' selected' : '') + '>' + v + 's</option>';
    }).join('');
    var connDetail = '<code class="iosbk-code">' + esc(d.endpoint) + '</code>';
    if(d.spki_sha256){
      connDetail += ' · <code class="iosbk-code">' + esc(shortSPKI(d.spki_sha256)) + '</code>';
    }
    var cooldownRow = d.cooldown_until
      ? '<div class="aa-setting-row">'
        + '<div class="aa-setting-copy"><strong>' + esc(tr('autoauth.statusCooldown')) + '</strong><span>' + esc(tr('autoauth.cooldownDesc', {until: IOSBKI18n.formatDate(d.cooldown_until)})) + '</span></div>'
        + '<button type="button" class="iosbk-btn iosbk-btn-sm" onclick="clearCooldown()">' + esc(tr('autoauth.clearCooldown')) + '</button>'
        + '</div>'
      : '';
    var body = document.getElementById('settingsBody');
    if(body){
      body.innerHTML = ''
        + '<div class="aa-setting-row">'
        + '<div class="aa-setting-copy"><strong>' + esc(tr('autoauth.setTrigger')) + '</strong><span>' + esc(tr('autoauth.setTriggerSub')) + '</span></div>'
        + '<input type="checkbox" class="iosbk-switch-input" id="setAutoOnly"' + (settingsInitAutoOnly ? ' checked' : '') + '>'
        + '</div>'
        + '<div class="aa-setting-row">'
        + '<div class="aa-setting-copy"><strong>' + esc(tr('autoauth.setDelay')) + '</strong><span>' + esc(tr('autoauth.setDelaySub')) + '</span></div>'
        + '<select id="setDelay" class="iosbk-in iosbk-in-sm">' + delayOptionsHTML + '</select>'
        + '</div>'
        + cooldownRow
        + '<div class="aa-setting-row">'
        + '<div class="aa-setting-copy"><strong>' + esc(tr('autoauth.setConn')) + '</strong><span>' + connDetail + '</span></div>'
        + '</div>'
        + '<div class="aa-danger-zone">'
        + '<button type="button" class="iosbk-btn iosbk-btn-sm" onclick="replaceFromSettings()">' + esc(tr('autoauth.setReplace')) + '</button>'
        + '<button type="button" class="iosbk-btn iosbk-btn-sm iosbk-btn-danger-outline" onclick="unbindDevice()"><svg class="ui-icon" aria-hidden="true"><use href="/static/ui-icons.svg#icon-trash"></use></svg>' + esc(tr('autoauth.setUnbind')) + '</button>'
        + '</div>';
    }
    var modal = document.getElementById('settingsModal');
    if(modal){ modal.classList.remove('hidden'); }
  };

  function closeSettingsModal(){
    var modal = document.getElementById('settingsModal');
    if(modal){ modal.classList.add('hidden'); }
  };

  function replaceFromSettings(){
    var udid = activeUDID;
    closeSettingsModal();
    openBindModal(udid);
  };

  async function clearCooldown(){
    if(!activeUDID){ return; }
    try {
      var res = await IOSBKI18n.fetch('/api/auto-auth/devices/' + encodeURIComponent(activeUDID) + '/clear-cooldown', {
        method: 'POST',
        headers: {'X-IOSBK-CSRF': csrf}
      });
      var data = await parseJSONSafe(res);
      if(!res.ok){
        showToast(data ? {payload: data} : {key: 'autoauth.actionFailed'}, true);
        return;
      }
      if(data && data.device){ updateDeviceInState(data.device); }
      closeSettingsModal();
      showToast(data ? {payload: data} : {key: 'autoauth.actionFailed'}, false);
    } catch(_){
      showToast({key: 'autoauth.actionFailed'}, true);
    }
  };

  async function saveSettings(){
    if(!activeUDID){ return; }
    var autoOnlyEl = document.getElementById('setAutoOnly');
    var delayEl = document.getElementById('setDelay');
    var btn = document.getElementById('setSaveBtn');
    var checked = !!(autoOnlyEl && autoOnlyEl.checked);
    var sources = (checked === settingsInitAutoOnly)
      ? settingsOrigSources
      : (checked ? ['automatic'] : ['automatic', 'manual', 'shortcut']);
    var delay = delayEl ? parseInt(delayEl.value, 10) : 5;
    if(btn){ btn.disabled = true; }
    try {
      var res = await IOSBKI18n.fetch('/api/auto-auth/devices/' + encodeURIComponent(activeUDID), {
        method: 'PATCH',
        headers: {'Content-Type': 'application/json', 'X-IOSBK-CSRF': csrf},
        body: JSON.stringify({allowed_sources: sources, pre_unlock_delay_sec: delay})
      });
      var data = await parseJSONSafe(res);
      if(!res.ok){
        showToast(data ? {payload: data} : {key: 'autoauth.actionFailed'}, true);
        return;
      }
      closeSettingsModal();
      if(data && data.device){ updateDeviceInState(data.device); }
      showToast(data ? {payload: data} : {key: 'autoauth.actionFailed'}, false);
    } catch(_){
      showToast({key: 'autoauth.actionFailed'}, true);
    } finally {
      if(btn){ btn.disabled = false; }
    }
  };

  async function unbindDevice(){
    if(!activeUDID){ return; }
    if(!confirm(tr('autoauth.unbindConfirm'))){ return; }
    try {
      var res = await IOSBKI18n.fetch('/api/auto-auth/devices/' + encodeURIComponent(activeUDID), {
        method: 'DELETE',
        headers: {'X-IOSBK-CSRF': csrf}
      });
      var data = await parseJSONSafe(res);
      if(!res.ok){
        showToast(data ? {payload: data} : {key: 'autoauth.actionFailed'}, true);
        return;
      }
      closeSettingsModal();
      await loadState();
      showToast(data ? {payload: data} : {key: 'autoauth.actionFailed'}, false);
    } catch(_){
      showToast({key: 'autoauth.actionFailed'}, true);
    }
  };

  /* Event delegation for rendered device rows */
  document.addEventListener('click', function(e){
    var target = e.target && typeof e.target.closest === 'function' ? e.target.closest('[data-action][data-udid]') : null;
    if(!target){ return; }
    var action = target.getAttribute('data-action');
    var udid = target.getAttribute('data-udid');
    if(action === 'copy'){ copyDeviceID(udid); }
    else if(action === 'bind'){ window.openBindModal(udid); }
    else if(action === 'toggle'){ toggleDevice(udid, target); }
    else if(action === 'probe'){ probeDevice(udid, target); }
    else if(action === 'settings'){ window.openSettingsModal(udid); }
  });

  function onLocaleChange(){
    render();
    var bindModal = document.getElementById('bindModal');
    if(bindModal && !bindModal.classList.contains('hidden')){ onBundleInput(); }
    renderToast();
  }

  window.addEventListener('iosbk:localechange', onLocaleChange);
  window.addEventListener('DOMContentLoaded', function(){
    IOSBKI18n.apply();
    loadState();
  });

  window.setLang = setLang;
  window.toggleMenu = toggleMenu;
  window.openBindModal = openBindModal;
  window.closeBindModal = closeBindModal;
  window.onBundleInput = onBundleInput;
  window.syncBindBtn = syncBindBtn;
  window.submitBind = submitBind;
  window.openSettingsModal = openSettingsModal;
  window.closeSettingsModal = closeSettingsModal;
  window.replaceFromSettings = replaceFromSettings;
  window.clearCooldown = clearCooldown;
  window.saveSettings = saveSettings;
  window.unbindDevice = unbindDevice;

  // Exposed for unit tests.
  window.IOSBKAutoAuth = {
    loadState: loadState,
    render: render,
    copyDeviceID: copyDeviceID,
    openBindModal: openBindModal,
    closeBindModal: closeBindModal,
    onBundleInput: onBundleInput,
    syncBindBtn: syncBindBtn,
    submitBind: submitBind,
    openSettingsModal: openSettingsModal,
    closeSettingsModal: closeSettingsModal,
    saveSettings: saveSettings,
    unbindDevice: unbindDevice,
    clearCooldown: clearCooldown,
    toggleDevice: toggleDevice,
    probeDevice: probeDevice
  };
})();
