(function (global) {
  'use strict';

  function tr(key, params) {
    return global.IOSBKI18n ? global.IOSBKI18n.t(key, params) : key;
  }

  function locale() {
    return global.IOSBKI18n ? global.IOSBKI18n.getLocale() : 'en';
  }

  function formatDate(value) {
    return global.IOSBKI18n ? global.IOSBKI18n.formatDate(value) : String(value || '');
  }

  function isNumber(value) {
    return typeof value === 'number' && Number.isFinite(value) && value >= 0;
  }

  // 根据服务端 backup_progress 推导唯一进度模式，供主控台和向导复用。
  function mode(progress) {
    if (!progress) return 'preparing';
    if (progress.state === 'reconnecting') return 'reconnecting';
    if (progress.state === 'interrupted') return 'interrupted';
    if (progress.state === 'completed') return 'completed';
    if (progress.state === 'failed') return 'failed';
    if (progress.state === 'stopping') return 'stopping';
    if (progress.state === 'stopped') return 'stopped';
    if (progress.state === 'running') {
      if (progress.phase === 'waiting_authorization') return 'waiting-authorization';
      if (progress.phase === 'waiting_device') return 'waiting-device';
      if (isNumber(progress.current_bytes) && isNumber(progress.current_total_bytes)) return 'transferring';
      if (progress.phase === 'preparing') return 'preparing';
      return 'overall-only';
    }
    if (progress.local && ['waiting', 'scanning', 'copying', 'verifying', 'completed', 'cancelled', 'failed'].indexOf(progress.local.phase) >= 0) {
      if (progress.local.phase !== 'completed' || (typeof progress.phase === 'string' && progress.phase.indexOf('local_') === 0)) {
        return 'local-' + progress.local.phase;
      }
    }
    if (progress.state === 'preparing') return 'preparing';
    return 'preparing';
  }

  function isTerminal(progressMode) {
    return ['completed', 'failed', 'stopped', 'interrupted'].indexOf(progressMode) >= 0;
  }

  function formatPercent(value) {
    if (!isNumber(value)) return '';
    return (Math.round(value * 10) / 10).toLocaleString(locale(), { maximumFractionDigits: 1 }) + '%';
  }

  function formatBytes(value) {
    if (!isNumber(value)) return '';
    var units = ['B', 'kB', 'MB', 'GB', 'TB'];
    var size = value;
    var unit = 0;
    while (size >= 1000 && unit < units.length - 1) {
      size /= 1000;
      unit++;
    }
    var digits = unit === 0 ? 0 : (size >= 100 ? 0 : 1);
    return size.toLocaleString(locale(), { minimumFractionDigits: 0, maximumFractionDigits: digits }) + ' ' + units[unit];
  }

  function copy(progressMode, device) {
    var progress = device && device.backup_progress;
    if (progressMode === 'local-cancelled') return { title: 'progress.local.cancelled', subtitle: 'progress.localSubtitle', hint: 'progress.localCancelledHint', tone: 'warning', icon: 'alert' };
    if (progressMode === 'local-failed') return { title: 'progress.local.failed', subtitle: 'progress.localSubtitle', hint: 'progress.localFailedHint', tone: 'error', icon: 'alert' };
    if (progressMode.indexOf('local-') === 0) return { title: 'progress.local.' + progressMode.slice(6), subtitle: 'progress.localSubtitle', hint: 'progress.localHint', tone: '', icon: 'info' };
    if (progressMode === 'stopping') return { title: 'control.stopping', subtitle: 'progress.overallSubtitle', hint: 'control.stoppingHint', tone: 'warning', icon: 'info' };
    if (progressMode === 'stopped') return { title: 'control.stopped', subtitle: 'progress.overallSubtitle', hint: 'control.stoppedHint', tone: 'warning', icon: 'info' };
    if (progressMode === 'waiting-authorization') return { title: 'progress.waitingAuthorizationTitle', subtitle: 'progress.overallSubtitle', hint: 'progress.waitingAuthorizationHint', tone: 'warning', icon: 'info' };
    if (progressMode === 'waiting-device') return { title: 'progress.waitingDeviceTitle', subtitle: 'progress.overallSubtitle', hint: 'progress.waitingDeviceHint', tone: '', icon: 'info' };
    if ((progressMode === 'transferring' || progressMode === 'overall-only') && progress && progress.phase === 'sending') return { title: 'progress.sendingTitle', subtitle: 'progress.overallSubtitle', hint: 'progress.sendingHint', tone: '', icon: 'info' };
    if (progressMode === 'preparing') return { title: 'progress.preparingTitle', subtitle: 'progress.preparingSubtitle', hint: 'progress.preparingHint', tone: '', icon: 'info' };
    if (progressMode === 'transferring') return { title: 'progress.runningTitle', subtitle: 'progress.overallSubtitle', hint: 'progress.runningHint', tone: '', icon: 'info' };
    if (progressMode === 'overall-only') return { title: 'progress.runningTitle', subtitle: 'progress.overallSubtitle', hint: 'progress.overallOnlyHint', tone: '', icon: 'info' };
    if (progressMode === 'reconnecting') return { title: 'progress.reconnectingTitle', subtitle: 'progress.overallSubtitle', hint: 'progress.reconnectingHint', tone: 'warning', icon: 'alert' };
    if (progressMode === 'interrupted') return { title: 'progress.interruptedTitle', subtitle: 'progress.overallSubtitle', hint: 'progress.interruptedHint', tone: 'error', icon: 'x-circle' };
    if (progressMode === 'completed') return { title: 'progress.completedTitle', subtitle: 'progress.overallSubtitle', hint: 'progress.completedHint', tone: 'success', icon: 'check-circle' };
    var hint = 'progress.failedHint';
    if (device && device.last_backup_error_code === 'backup_stalled') hint = 'progress.stalledHint';
    else if (device && device.last_backup_error_code === 'storage_unavailable') hint = 'progress.storageHint';
    else if (device && device.last_backup_error_code === 'device_locked') hint = 'progress.lockedHint';
    return { title: 'progress.failedTitle', subtitle: 'progress.overallSubtitle', hint: hint, tone: 'error', icon: 'alert' };
  }

  function formatETA(seconds) {
    if (!isNumber(seconds) || seconds <= 0) return '';
    var s = Math.round(seconds);
    if (s < 60) return tr('progress.localEtaSeconds', { seconds: s });
    var mins = Math.floor(s / 60);
    var rem = s % 60;
    if (mins < 60) return rem > 0 ? tr('progress.localEtaMinutesSeconds', { minutes: mins, seconds: rem }) : tr('progress.localEtaMinutes', { minutes: mins });
    var hours = Math.floor(mins / 60);
    var remMins = mins % 60;
    return tr('progress.localEtaHoursMinutes', { hours: hours, minutes: remMins });
  }

  function localSummary(local, hideETA) {
    if (!local) return '';
    var title = tr('progress.local.' + local.phase);
    if (local.totals_known && local.phase === 'copying') title += ' · ' + formatBytes(local.bytes) + ' / ' + formatBytes(local.total_bytes);
    if (local.totals_known && local.phase === 'verifying') title += ' · ' + tr('progress.localFiles', { files: local.scanned_files, total: local.total_files });
    if (local.mode && local.phase === 'copying') title += ' · ' + tr('progress.copyMode.' + local.mode);
    if (!hideETA && local.phase === 'copying' && isNumber(local.eta_seconds) && local.eta_seconds > 0) {
      var eta = formatETA(local.eta_seconds);
      if (eta) title += ' · ' + eta;
    }
    return title;
  }

  function hasCurrentFile(progressMode, progress) {
    return (progressMode === 'transferring' || progressMode === 'reconnecting') &&
      !!progress &&
      isNumber(progress.current_bytes) &&
      isNumber(progress.current_total_bytes) &&
      progress.current_total_bytes > 0;
  }

  function formatCurrentFile(progress) {
    if (!progress || !isNumber(progress.current_bytes) || !isNumber(progress.current_total_bytes) || progress.current_total_bytes <= 0) return '';
    return formatBytes(progress.current_bytes) + ' / ' + formatBytes(progress.current_total_bytes) +
      (isNumber(progress.current_file_percent) ? ' · ' + formatPercent(progress.current_file_percent) : '');
  }

  function formatActivity(progress) {
    var raw = progress && progress.last_activity_at;
    var parsed = raw ? new Date(raw) : null;
    var valid = !!(parsed && !isNaN(parsed.getTime()));
    return {
      hasTimestamp: valid,
      text: valid ? tr('progress.lastActivity') + formatDate(raw) : tr('progress.noActivity')
    };
  }

  // 解析设备与进度快照为页面无关的展示模型；tracker 按任务记住是否已出现过当前文件行，避免短暂停顿抖动布局。
  function resolve(device, progress, tracker) {
    if (!progress) return null;
    var currentMode = device && device.backup_state === 'stopping'
      ? 'stopping'
      : (device && device.backup_state === 'stopped' ? 'stopped' : mode(progress));
    var terminal = isTerminal(currentMode);
    var copyMeta = copy(currentMode, device || {});
    var overall = isNumber(progress.overall_percent) && progress.overall_percent <= 100 ? progress.overall_percent : null;
    // 本地准备结束后仍保留该阶段实测值；已完成快照不介入手机侧停止/终态归因，避免错将手机失败或停止归为本地准备。
    var activeLocal = progress.local && progress.local.phase !== 'completed' ? progress.local : null;
    var local = currentMode.indexOf('local-') === 0
      ? (progress.local || null)
      : ((currentMode === 'stopping' || (terminal && currentMode !== 'completed')) ? activeLocal : null);
    if (local) {
      overall = null;
      if (local.totals_known && local.phase === 'copying' && local.total_bytes > 0) overall = Math.min(100, 100 * local.bytes / local.total_bytes);
    }
    // During authorization and device preparation, 0% is not a transfer estimate.
    if ((currentMode === 'waiting-device' || currentMode === 'waiting-authorization') && overall === 0) overall = null;
    var indeterminate = !terminal && currentMode !== 'stopping' && currentMode !== 'waiting-authorization' && currentMode !== 'reconnecting' && currentMode !== 'local-cancelled' && currentMode !== 'local-failed' && overall === null;
    var subtitleKey = terminal && currentMode !== 'completed'
      ? (local ? 'progress.endedLocalSubtitle' : 'progress.endedOverallSubtitle')
      : (local ? 'progress.localSubtitle' : copyMeta.subtitle);
    var fileActive = hasCurrentFile(currentMode, progress);
    var showFile = !terminal && fileActive;
    if (tracker) {
      var task = ((device && device.udid) || '') + ':' + ((device && device.backup_job_id) || '');
      if (tracker.fileProgressTask !== task) {
        tracker.fileProgressTask = task;
        tracker.hadFileProgress = false;
      }
      if (fileActive) tracker.hadFileProgress = true;
      showFile = !terminal && (fileActive || (!local && !!tracker.hadFileProgress));
    }
    var currentFileText = fileActive
      ? formatCurrentFile(progress)
      : (showFile ? tr(terminal ? 'progress.fileFinished' : 'progress.fileWaiting') : '');
    var activity = formatActivity(progress);
    var rate = progress.receive_bytes_per_second;
    if (!terminal && currentMode !== 'stopping' && progress.state === 'running' && progress.phase === 'receiving' && isNumber(rate) && rate > 0) {
      activity.text += ' · ' + tr('progress.receiveRate') + formatBytes(rate) + '/s';
    }
    return {
      mode: currentMode,
      terminal: terminal,
      copy: copyMeta,
      local: local,
      overall: overall,
      percentText: overall === null ? '' : formatPercent(overall),
      indeterminate: indeterminate,
      subtitleKey: subtitleKey,
      ariaLabelKey: local ? 'progress.localAria' : 'progress.overallAria',
      hasCurrentFile: fileActive,
      showFile: showFile,
      currentFileText: currentFileText,
      hasActivity: activity.hasTimestamp,
      activityText: local && !terminal ? localSummary(local, currentMode === 'stopping') : activity.text
    };
  }

  var api = {
    isNumber: isNumber,
    mode: mode,
    isTerminal: isTerminal,
    formatPercent: formatPercent,
    formatBytes: formatBytes,
    copy: copy,
    localSummary: localSummary,
    hasCurrentFile: hasCurrentFile,
    formatCurrentFile: formatCurrentFile,
    formatActivity: formatActivity,
    resolve: resolve
  };

  global.IOSBKBackupProgress = api;
  global.formatBackupBytes = formatBytes;
  global.localPreparationSummary = localSummary;
})(window);
