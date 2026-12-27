(function (global) {
  'use strict';
  var doc = global.document;
  var groups = {
    schedule: ['start_time', 'end_time', 'backup_interval', 'min_battery_level', 'only_when_charging', 'auto_backup_enabled', 'stale_alert_days'],
    connection: ['backup_directory', 'network_address']
  };
  var fields = {start_time:'startTime',end_time:'endTime',backup_interval:'backupInterval',min_battery_level:'minBattery',only_when_charging:'chargingToggle',auto_backup_enabled:'autoBackupToggle',stale_alert_days:'staleAlertDays',backup_directory:'backupDir',network_address:'networkAddress'};
  var saved = {}, history = {}, layers = [], sequence = 0, recent = {};
  var pageStorageKey = 'iosbk.console.page.v1', pageStorageValue = '';
  function isBackupRunning(device) { return !!device.backing_up && (!device.active_operation || device.active_operation === 'backup'); }
  function busyLabel(device) { return device.active_operation === 'check' ? 'console.checkingBackup' : (device.active_operation === 'local' ? 'console.deviceBusy' : 'device.backingUp'); }
  function configPayload(group, config) {
    if (!groups[group]) throw new Error('Unknown settings group');
    var result = {};
    groups[group].forEach(function (key) {
      if (config[key] !== undefined) result[key] = config[key];
    });
    return result;
  }
  function needsAttention(job) {
    return ['failed','interrupted'].indexOf(job.state) >= 0 || ['failed','uncertain','pending'].indexOf(job.history_state) >= 0 || !!(job.check && job.check.reason!=='cancelled' && ['issues','unavailable'].indexOf(job.check.state) >= 0);
  }
  function filterJobs(jobs, type, result) {
    return jobs.filter(function (job) {
      return (type === 'all' || (job.operation || 'backup') === type) &&
        (result === 'all' || (result === 'attention' ? needsAttention(job) : (result === 'running' ? ['starting','running','stopping'].indexOf(job.state) >= 0 : job.state === result)));
    });
  }
  function isCurrentPoint(data, point) {
    var source = data && data.current_source;
    return !!(source && source.kind === 'point' && source.available && source.point_id === point.id);
  }
  function canDeleteCurrent(data){var s=data&&data.current_source;return !!(s&&s.kind==='current'&&s.available&&(!data.phase||data.phase==='disabled'));}
  function tr(key, params) { return global.IOSBKI18n.t(key, params); }
  function el(tag, text, cls) { var n = doc.createElement(tag); if (text !== undefined) n.textContent = text; if (cls) n.className = cls; return n; }
  function button(text, fn, cls) { var b = el('button', text, cls || 'history-button'); b.type = 'button'; b.onclick = fn; return b; }
  function get(id) { return doc.getElementById(id); }
  function text(id, value) { var n=get(id);if(n){n.removeAttribute('data-i18n');if(n.textContent!==value)n.textContent=value;}return n; }
  function formatDate(value) { return value && !String(value).startsWith('0001-') ? global.IOSBKI18n.formatDate(value) : tr('history.unknown'); }
  function bytes(value) { return typeof value === 'number' ? global.formatBackupBytes(value) : tr('history.sizeUnknown'); }
  function closeLayers() { layers.slice().reverse().forEach(function (layer) { layer.close(); }); }
  // 使用原生 dialog 保持键盘焦点；移动现有面板而非复制，避免重复 ID 和状态分叉。
  function layer(content, title, options) {
    options = options || {};
    var prior = doc.activeElement, parent = content.parentNode, next = content.nextSibling;
    var dialog = el('dialog', undefined, options.drawer ? 'console-drawer' : 'console-dialog');
    var header = el('header', undefined, 'console-layer-head'), heading = el('h2', title);
    heading.id = 'console-layer-' + (++sequence); dialog.setAttribute('aria-labelledby', heading.id);
    var entry = {dialog: dialog, heading: heading, titleKey: options.titleKey || '', close: finish, busy: false};
    function finish() {
      if (entry.busy || (options.canClose && !options.canClose())) return;
      dialog.close();
      if (parent) { parent.insertBefore(content, next && next.parentNode === parent ? next : null); content.classList.add('hidden'); }
      dialog.remove(); layers = layers.filter(function (item) { return item !== entry; });
      if (options.close) options.close();
      var target = options.returnFocus ? options.returnFocus() : prior;
      if (target && target.isConnected && target.getClientRects().length) target.focus();
    }
    var closeLabel = tr('console.close');
    entry.closeButton = button('', finish, 'console-close');
    entry.closeButton.setAttribute('data-i18n-aria', 'console.close');
    entry.closeButton.setAttribute('data-i18n-title', 'console.close');
    entry.closeButton.setAttribute('aria-label', closeLabel);
    entry.closeButton.setAttribute('title', closeLabel);
    entry.closeButton.innerHTML = '<svg class="ui-icon" aria-hidden="true"><use href="/static/ui-icons.svg#icon-x-circle"></use></svg>';
    header.append(heading, entry.closeButton);
    dialog.append(header, content); content.classList.remove('hidden');
    dialog.addEventListener('cancel', function (event) { event.preventDefault(); finish(); });
    dialog.tabIndex = -1;
    doc.body.append(dialog); layers.push(entry); dialog.showModal();
    try { dialog.focus({ preventScroll: true }); } catch (_) { dialog.focus(); }
    return entry;
  }
  function updateStaleAlertWarning(u, config) {
    var warn = get('staleAlertWarn-' + u);
    if (!warn) return;
    var days = Number(config && config.stale_alert_days);
    var hours = Number(config && config.backup_interval);
    var show = Number.isFinite(days) && days > 0 && Number.isFinite(hours) && hours > 0 && days * 24 <= hours;
    warn.classList.toggle('hidden', !show);
    warn.textContent = show ? tr('bset.staleAlertIntervalWarn', {hours: hours}) : '';
  }
  function readConfig(u) {
    var config = {};
    Object.keys(fields).forEach(function (key) {
      var n = get(fields[key] + '-' + u);
      if (!n) return;
      config[key] = /Toggle$/.test(fields[key]) ? n.classList.contains('on') : n.value;
      if (key === 'backup_interval' || key === 'min_battery_level' || key === 'stale_alert_days') {
        config[key] = config[key] === '' ? 0 : Number(config[key]);
      }
    });
    if (typeof config.network_address === 'string') config.network_address = config.network_address.trim();
    return config;
  }
  function restoreConfig(u, group) {
    groups[group].forEach(function (key) {
      var n = get(fields[key] + '-' + u), value = saved[u][key];
      if (!n || value === undefined) return;
      if (/Toggle$/.test(fields[key])) { n.classList.toggle('on', value); n.setAttribute('aria-checked', String(value)); }
      else n.value = value;
    });
    text('minBatLabel-' + u, saved[u].min_battery_level + '%');
    get('autoNote-' + u).classList.toggle('hidden', !saved[u].auto_backup_enabled);
    updateStaleAlertWarning(u, saved[u]);
    if(group==='connection')global.clearConnectionResults(u);
    changed(get('setting-'+group+'-'+u));
  }
  function changed(target) {
    var content=target&&target.closest?target.closest('[data-settings-group]'):null;
    if(!content)return;
    var u=content.dataset.udid,group=content.dataset.settingsGroup,hint=content.querySelector('[data-group-dirty]');
    var current=readConfig(u);
    if(group==='schedule')updateStaleAlertWarning(u,current);
    if(hint)hint.classList.toggle('hidden',JSON.stringify(configPayload(group,current))===JSON.stringify(configPayload(group,saved[u])));
  }
  function settingsSummary(u) {
    var config = saved[u]; if (!config) return;
    text('scheduleSummary-' + u, tr(config.auto_backup_enabled ? 'console.scheduleOn' : 'console.scheduleOff', {start:config.start_time,end:config.end_time,hours:config.backup_interval}));
    text('connectionSummary-' + u, (config.network_address || tr('console.autoAddress')) + ' · ' + config.backup_directory);
  }
  function settings(u, group) {
    var content = get('setting-' + group + '-' + u); if (!content) return;
    var entry = layer(content, tr('console.setting.' + group), {titleKey: 'console.setting.' + group, canClose: function () { return group !== 'history' || entry.accepted || !global.IOSBKHistory.isPending(); },close: function () {
      if (groups[group]) restoreConfig(u, group);
      if (group === 'history') global.IOSBKHistory.discard(u);
      content.querySelectorAll('input[type="password"]').forEach(function (input) { input.value = ''; });
    }});
    entry.settingsDevice=u;entry.settingsGroup=group;
    if (group === 'encryption') global.loadEncStatus(u);
    if (groups[group]) {
      var save = content.querySelector('[data-group-save]'), cancel = content.querySelector('[data-group-cancel]');
      cancel.onclick = entry.close;
      save.onclick = async function () {
        if (entry.busy) return;
        var payload = configPayload(group, readConfig(u));
        entry.busy = true; save.disabled = cancel.disabled = entry.closeButton.disabled = true;
        var controls=Array.from(content.querySelectorAll('input,select,textarea,.tgl'));
        var disabled=controls.map(function(control){var before=control.disabled;control.disabled=true;return before;});
        var errorNode = content.querySelector('[data-group-error]'); errorNode.textContent = '';
        try {
          var response = await global.csrfFetch('/api/save-config/' + encodeURIComponent(u), {method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(payload)});
          var result = await response.json();
          if (!response.ok || result.error) throw new Error(global.IOSBKI18n.message(result, 'common.operationFailed'));
          Object.assign(saved[u], payload); settingsSummary(u);
          entry.busy = false; entry.close(); global.toast('bset.saved');
          if (global.IOSBKHistory) global.IOSBKHistory.refresh();
        } catch (error) { errorNode.textContent = error.message || tr('common.operationFailed'); }
        finally { entry.busy = false; save.disabled = cancel.disabled = entry.closeButton.disabled = false;controls.forEach(function(control,index){control.disabled=disabled[index];}); }
      };
    }
  }
  function policyAccepted(u){layers.slice().forEach(function(entry){if(entry.settingsDevice===u&&entry.settingsGroup==='history'){entry.accepted=true;entry.close();}});}
  function pointDrawer(u, origin) {
    var content = get('historyDetail-' + u); if (!content || content.closest('dialog.console-drawer')) return;
    var point=origin&&origin.dataset.point,action=origin&&origin.dataset.historyAction,dateButton=origin&&origin.classList.contains('history-point-select');
    layer(content, tr('console.pointDetails'), {titleKey:'console.pointDetails',drawer:true,close:function(){global.IOSBKHistory.back();},returnFocus:function(){
      var list=get('historyList-'+u),buttons=list?Array.from(list.querySelectorAll('[data-history-action][data-point]')):[];
      return buttons.find(function(b){return b.dataset.point===point&&b.dataset.historyAction===action&&b.classList.contains('history-point-select')===dateButton;})||buttons[0]||get('backupBtn-'+u);
    }});
  }
  function closePoint(u) {
    var content=get('historyDetail-'+u);
    if(content)layers.slice().forEach(function(entry){if(entry.dialog.contains(content))entry.close();});
  }
  function taskDrawer(u) {
    var content = get('jobDetails-' + u); if (!content || content.closest('dialog')) return;
    layer(content, tr('console.taskDetails'), {titleKey:'console.taskDetails',drawer:true,close:function(){if(!get('panel-'+u))global.IOSBKJobs.hide();}});
  }
  function ensureArchivedJobs(u) {
    if(get('jobsPanel-'+u))return;
    var template=get('archivedJobTemplate'),panel=template.content.firstElementChild.cloneNode(true);
    panel.id='jobsPanel-'+u;
    panel.querySelectorAll('[id]').forEach(function(node){node.id=node.id.replace(/-archived$/,'-'+u);});
    panel.querySelectorAll('[data-udid]').forEach(function(node){node.dataset.udid=u;});
    doc.body.appendChild(panel);
    global.IOSBKI18n.apply(panel);
  }
  function openJob(u, id) {
    if (!/^bkp-[0-9a-f]{12,32}$/.test(id || '')) { global.toast('console.jobMissing',true); return; }
    closeLayers();
    if(get('panel-'+u))global.switchSection(u,'jobs');
    else{ensureArchivedJobs(u);global.IOSBKJobs.open(u);}
    global.IOSBKJobs.select(id); taskDrawer(u);
  }
  function openPoint(u, id) {
    closeLayers();
    if(get('panel-'+u))global.switchSection(u,'backups');
    else{global.IOSBKJobs.hide();global.IOSBKHistory.openArchived(u);}
    global.IOSBKHistory.navigate(u,id);
  }
  function current(u) {
    var source = history[u] && history[u].current_source;
    var content = get('backupOverview-' + u);
    if (!source || !source.available || !content) { global.toast('console.sourceUnavailable', true); return; }
    closeLayers();
    var check = get('currentCheck-' + u);
    if(check)check.classList.toggle('hidden',source.kind==='point');
    layer(content, tr('console.currentDetails'), {titleKey:'console.currentDetails',drawer:true,close:function(){global.closeBackupFiles(u);}});
    global.openBackupFiles(u);
  }
  function updateHistory(view) {
    var u = view.udid, data = view.data; if (!data) return;
    history[u] = data;
    var deleteButton=get('delBtn-'+u);if(deleteButton)deleteButton.classList.toggle('hidden',!canDeleteCurrent(data));
    recentJob(u);
    var source=data.current_source||{},storage=data.storage||{},available=storage.state==='available'&&typeof storage.available_bytes==='number';
    text('consoleCount-'+u,tr('console.historyCount',{count:data.total}));
    // 无恢复点时区分存储异常、当前备份集（已知/统计中/不可用）、不可读来源与真正为空，避免误报“历史未开启 · 正在统计”或 0 B。
    var hasCurrent = source.kind === 'current' && source.available;
    var hasUnavailable = !data.bytes_known || (data.unavailable_stores && data.unavailable_stores.length > 0 && (!hasCurrent || (data.policy && data.policy.enabled)));
    var sourceError = source.kind !== 'missing' || (source.error_code && source.error_code !== 'api.backup_index_missing');
    var sizeText, noticeText = '';
    if (data.total) {
      sizeText = bytes(data.logical_bytes);
      noticeText = data.bytes_known ? '' : tr('history.sizePartial');
    } else if (hasUnavailable) {
      sizeText = tr('history.sizeUnknown');
      noticeText = tr('history.sizePartial');
    } else if (hasCurrent) {
      if (data.current_bytes_known) {
        sizeText = bytes(data.current_bytes);
        noticeText = tr(data.policy && data.policy.enabled ? 'history.sizeCurrentPending' : 'history.sizeCurrentOnly');
      } else if (data.current_bytes_state === 'measuring') {
        sizeText = tr('history.sizeUnknown');
        noticeText = tr('history.sizeMeasuring');
      } else {
        sizeText = tr('history.sizeUnknown');
        noticeText = tr('history.sizeCurrentUnavailable');
      }
    } else if (sourceError) {
      sizeText = tr('history.sizeUnknown');
      noticeText = tr('history.sizeCurrentUnavailable');
    } else {
      sizeText = bytes(0);
    }
    text('consoleSize-'+u,sizeText);
    var free=text('consoleFree-'+u,tr('console.freeSpace',{size:available?bytes(storage.available_bytes):tr('history.unknown')}));
    if(free){free.setAttribute('data-hint',tr('console.checkedAt',{time:formatDate(storage.checked_at)})+(available?'':' · '+tr('console.storageUnavailable')));}
    var notice=text('consoleStorageNotice-'+u,noticeText);if(notice)notice.classList.toggle('hidden',!noticeText);
    text('historyPolicySummary-'+u,tr(data.policy.enabled?'history.policySummary':'history.policySummaryOff',{limit:data.policy.count})+(global.IOSBKHistory&&global.IOSBKHistory.policyNotice?' '+global.IOSBKHistory.policyNotice(data):''));
    var currentCard = get('currentBackup-' + u);
    if (currentCard) {
      currentCard.classList.toggle('hidden', source.kind === 'point' && source.available);
      text('currentBackupState-' + u, tr(source.kind === 'current' && source.available ? (data.policy && data.policy.enabled ? 'console.pendingImportHint' : 'console.mutableHint') : (source.kind === 'missing' ? 'console.noCurrent' : 'console.sourceUnavailable')));
      currentCard.querySelector('button').disabled = !source.available;
    }
  }
  async function recentJob(u) {
    var state = recent[u] || (recent[u] = {});
    if (state.pending || (state.at && Date.now() - state.at < 10000)) return;
    state.pending = true;
    try {
      var response = await global.IOSBKI18n.fetch('/api/backup-jobs/' + encodeURIComponent(u) + '?type=backup');
      if (!response.ok) return;
      var result = await response.json();
      state.job = (result.jobs || []).find(function (j) { return j.operation !== 'check'; });
      renderRecent(u);
      state.at = Date.now();
    } catch (_) { /* 任务接口失败由任务页提示，不覆盖已读取的备份。 */ }
    finally { state.pending = false; }
  }
  function renderRecent(u) {
    var host=get('consoleRecent-'+u),job=recent[u]&&recent[u].job;if(!host)return;
    host.replaceChildren();host.classList.toggle('hidden',!job||!needsAttention(job));
    if(job&&needsAttention(job)){
      var stateText;
      if(job.error_code&&global.IOSBKI18n.has('api.'+job.error_code))stateText=(job.history_phase==='import'&&job.error_code!=='history_import_failed'?tr('console.historyPhase.import')+' · ':'')+tr('api.'+job.error_code);
      else if(['failed','uncertain'].indexOf(job.history_state)>=0)stateText=tr(job.history_committed?'console.savedWithIssue':'console.historyIssue',{phase:tr('console.historyPhase.'+(job.history_phase||'unknown'))});
      else if(job.check&&job.check.reason&&global.IOSBKI18n.has('check.reason.'+job.check.reason))stateText=global.IOSBKChecks.reason(job.check);
      else if(job.check&&['issues','unavailable','cancelled'].indexOf(job.check.state)>=0)stateText=tr('check.state.'+job.check.state);
      else if(job.history_state==='pending')stateText=tr('history.state.pending');
      else stateText=tr('jobs.state.'+job.state);
      host.append(el('span',tr('console.recentIssue',{state:stateText})),button(tr('console.viewJob'),function(){openJob(u,job.id);},'console-text-button history-button'));
    }
  }
  function backup(u) {
    var content = el('div', undefined, 'console-layer-body');
    var hint = el('p', tr('console.backupHint'), 'history-note'); hint.setAttribute('data-i18n', 'console.backupHint');
    var warn = el('p', tr('jobs.fullHint'), 'history-warning'); warn.setAttribute('data-i18n', 'jobs.fullHint');
    content.append(hint, warn);
    var actions = el('div',undefined,'history-actions'), entry;
    var cancelBtn = button(tr('history.cancel'),function(){entry.close();}); cancelBtn.setAttribute('data-i18n', 'history.cancel');
    var confirmBtn = button(tr('jobs.mode.full'),function(){entry.close();global.submitBackup(u,get('backupBtn-'+u),'full');},'history-button primary'); confirmBtn.setAttribute('data-i18n', 'jobs.mode.full');
    actions.append(cancelBtn, confirmBtn);
    content.append(actions); entry=layer(content,tr('console.advancedBackup'),{titleKey:'console.advancedBackup'});
  }
  function selectSection(u, section) {
    if (['backups','jobs','settings'].indexOf(section) < 0) section = 'backups';
    doc.querySelectorAll('[data-sec-panel][data-udid="'+u+'"]').forEach(function (panel) { panel.classList.toggle('hidden', panel.dataset.secPanel !== section); });
    doc.querySelectorAll('.snav[data-udid="'+u+'"]').forEach(function (tab) { var active = tab.dataset.sec === section; tab.classList.toggle('active', active); tab.setAttribute('aria-selected', String(active)); });
  }
  function readPageState() {
    try {
      var raw = global.localStorage.getItem(pageStorageKey);
      if (!raw || raw.length > 65536) return null;
      var state = JSON.parse(raw);
      if (!state || state.version !== 1 || typeof state.sections !== 'object' || !state.sections || Array.isArray(state.sections)) return null;
      pageStorageValue = raw;
      return state;
    } catch (_) { return null; }
  }
  // 仅持久化导航，不保存弹窗、表单草稿、密码或任务分页游标。
  function rememberPage() {
    var state = {version:1, expanded:'', sections:Object.create(null)};
    doc.querySelectorAll('[data-udid-card]').forEach(function (card) {
      var u = card.dataset.udidCard, panel = get('panel-'+u);
      if (panel && !panel.classList.contains('hidden')) state.expanded = u;
      var tab = doc.querySelector('.snav.active[data-udid="'+u+'"]');
      state.sections[u] = tab ? tab.dataset.sec : 'backups';
    });
    var raw = JSON.stringify(state);
    if (raw === pageStorageValue) return;
    try { global.localStorage.setItem(pageStorageKey, raw); pageStorageValue = raw; } catch (_) { /* 存储被禁用或已满时仍可正常导航。 */ }
  }
  function init() {
    var state = readPageState(), expanded = '';
    doc.querySelectorAll('[data-udid-card]').forEach(function (card) {
      var u = card.dataset.udidCard; saved[u] = readConfig(u); settingsSummary(u); updateStaleAlertWarning(u, saved[u]);
      card.querySelectorAll('.tgl').forEach(function (toggle) { toggle.setAttribute('role','switch'); toggle.setAttribute('aria-checked',String(toggle.classList.contains('on'))); });
      var head=card.querySelector('[data-card-toggle]'); if(head)head.setAttribute('aria-expanded','false');
      // 先恢复页签外观，只有实际展开的设备才发起数据请求。
      selectSection(u, state && state.sections[u]);
      if (state && state.expanded === u) expanded = u;
    });
    if (expanded) global.toggleCard(expanded);
  }
  doc.addEventListener('click',function(event){
    if(event.target.closest('.tgl'))changed(event.target);
    var b=event.target.closest('[data-console-action]');if(!b)return;
    var u=b.dataset.udid,action=b.dataset.consoleAction;
    if(action==='settings')settings(u,b.dataset.group);
    if(action==='current')current(u);
    if(action==='job')openJob(u,b.dataset.job);
    if(action==='point')openPoint(u,b.dataset.point);
  });
  doc.addEventListener('input',function(event){
    changed(event.target);
    var content=event.target.closest&&event.target.closest('[data-settings-group="connection"]');
    if(content)global.clearConnectionResults(content.dataset.udid);
  });
  doc.addEventListener('change',function(event){changed(event.target);});
  global.addEventListener('iosbk:localechange',function(){
    Object.keys(saved).forEach(settingsSummary);
    Object.keys(recent).forEach(renderRecent);
    if (doc && doc.querySelectorAll) {
      doc.querySelectorAll('[data-custom-hours]').forEach(function (opt) {
        opt.textContent = tr('bset.hoursCustom', {hours: opt.getAttribute('data-custom-hours')});
      });
    }
    var closeLabel = tr('console.close');
    layers.forEach(function (entry) {
      if (entry.titleKey && entry.heading) entry.heading.textContent = tr(entry.titleKey);
      if (entry.closeButton) { entry.closeButton.setAttribute('aria-label', closeLabel); entry.closeButton.setAttribute('title', closeLabel); }
      if (entry.settingsGroup === 'schedule' && entry.settingsDevice) updateStaleAlertWarning(entry.settingsDevice, readConfig(entry.settingsDevice));
      if (entry.dialog && global.IOSBKI18n && typeof global.IOSBKI18n.apply === 'function') global.IOSBKI18n.apply(entry.dialog);
    });
  });
  global.addEventListener('beforeunload',function(event){
    var dirty=Object.keys(saved).some(function(u){return Object.keys(groups).some(function(group){var content=get('setting-'+group+'-'+u);return content&&content.closest('dialog[open]')&&JSON.stringify(configPayload(group,readConfig(u)))!==JSON.stringify(configPayload(group,saved[u]));});});
    if(dirty){event.preventDefault();event.returnValue='';}
  });
  global.IOSBKConsole={policyAccepted:policyAccepted,canDeleteCurrent:canDeleteCurrent,isBackupRunning:isBackupRunning,busyLabel:busyLabel,configPayload:configPayload,filterJobs:filterJobs,needsAttention:needsAttention,isCurrentPoint:isCurrentPoint,selectSection:selectSection,rememberPage:rememberPage,init:init,settings:settings,backup:backup,pointDrawer:pointDrawer,closePoint:closePoint,taskDrawer:taskDrawer,openJob:openJob,openPoint:openPoint,current:current,updateHistory:updateHistory,closeLayers:closeLayers,layer:layer};
})(window);
