(function (global) {
  'use strict';
  var STORAGE_KEY = 'iosbk_theme';
  var DARK_THEME_COLOR = '#0D131B';
  var LIGHT_THEME_COLOR = '#EDF2F6';
  var doc = global.document;
  var darkQuery = typeof global.matchMedia === 'function' ? global.matchMedia('(prefers-color-scheme: dark)') : null;
  var preference = 'system';
  var hasObservedStorage = false;
  var observedStorage = null;

  function canonical(value) {
    return value === 'light' || value === 'dark' ? value : 'system';
  }

  function readStorageState() {
    try {
      return { available: true, value: global.localStorage.getItem(STORAGE_KEY) };
    } catch (_) {
      return { available: false, value: null };
    }
  }

  function recordObservedStorage() {
    var stored = readStorageState();
    hasObservedStorage = stored.available;
    observedStorage = stored.available ? stored.value : null;
  }

  function writeStorage(value) {
    var next = value === 'system' ? null : value;
    try {
      if (value === 'system') global.localStorage.removeItem(STORAGE_KEY);
      else global.localStorage.setItem(STORAGE_KEY, value);
      hasObservedStorage = true;
      observedStorage = next;
    } catch (_) {
      // 仅在写入失败（如配额已满）时回读当前已观察值，避免 pageshow 恢复页面时用旧存储值撤销本页选择，
      // 同时不在成功写入后回读而吞掉并发标签页紧随其后的新写入。
      recordObservedStorage();
    }
  }

  function getMeta() {
    if (!doc || typeof doc.querySelector !== 'function') return null;
    var meta = doc.querySelector('meta[name="color-scheme"]');
    if (!meta && doc.head && typeof doc.createElement === 'function') {
      meta = doc.createElement('meta');
      meta.setAttribute('name', 'color-scheme');
      meta.setAttribute('content', 'light dark');
      doc.head.appendChild(meta);
    }
    return meta;
  }

  function systemTheme() {
    return darkQuery && darkQuery.matches ? 'dark' : 'light';
  }

  function resolvedTheme() {
    return preference === 'system' ? systemTheme() : preference;
  }

  function syncThemeColor() {
    if (!doc || typeof doc.querySelectorAll !== 'function') return;
    var metas = doc.querySelectorAll('meta[name="theme-color"]');
    var active = resolvedTheme();
    var color = active === 'dark' ? DARK_THEME_COLOR : LIGHT_THEME_COLOR;
    var updated = false;
    if (metas && metas.length) {
      for (var i = 0; i < metas.length; i++) {
        if (!metas[i].getAttribute('media')) {
          metas[i].setAttribute('content', color);
          updated = true;
        }
      }
    }
    if (!updated && doc.head && typeof doc.createElement === 'function') {
      var meta = doc.createElement('meta');
      meta.setAttribute('name', 'theme-color');
      meta.setAttribute('content', color);
      doc.head.appendChild(meta);
    }
  }

  function t(key, fallback) {
    if (global.IOSBKI18n && typeof global.IOSBKI18n.t === 'function') {
      var translated = global.IOSBKI18n.t(key);
      if (translated && translated !== key) return translated;
    }
    return fallback;
  }

  function apply(root) {
    var scope = root || doc;
    if (!scope || typeof scope.querySelectorAll !== 'function') return;
    var buttons = scope.querySelectorAll('[data-theme-option]');
    for (var i = 0; i < buttons.length; i++) {
      var btn = buttons[i];
      var selected = canonical(btn.getAttribute('data-theme-option')) === preference;
      if (btn.classList) btn.classList.toggle('active', selected);
      btn.setAttribute('aria-pressed', selected ? 'true' : 'false');
    }
    var active = resolvedTheme();
    var label = active === 'dark' ? t('theme.toggleToLight', 'Switch to light theme') : t('theme.toggleToDark', 'Switch to dark theme');
    var toggles = scope.querySelectorAll('[data-theme-toggle]');
    for (var j = 0; j < toggles.length; j++) {
      toggles[j].setAttribute('aria-label', label);
      toggles[j].setAttribute('title', label);
    }
  }

  function applyTheme() {
    var active = resolvedTheme();
    if (doc && doc.documentElement && typeof doc.documentElement.setAttribute === 'function') {
      if (typeof doc.documentElement.getAttribute !== 'function' || doc.documentElement.getAttribute('data-theme') !== active) {
        doc.documentElement.setAttribute('data-theme', active);
      }
    }
    var meta = getMeta();
    var content = preference === 'system' ? 'light dark' : preference;
    if (meta && meta.getAttribute('content') !== content) {
      meta.setAttribute('content', content);
    }
    syncThemeColor();
  }

  function setPreference(value, persist) {
    preference = canonical(value);
    if (persist !== false) writeStorage(preference);
    applyTheme();
    apply(doc);
    return preference;
  }

  function toggle() {
    var target = resolvedTheme() === 'dark' ? 'light' : 'dark';
    return setPreference(target === systemTheme() ? 'system' : target, true);
  }

  // 同标签页经由 bfcache 后退/前进恢复时不会触发 storage 事件；仅在共享存储确实相对上次观察值变化时同步。
  function syncFromStorage() {
    var stored = readStorageState();
    if (!stored.available || (hasObservedStorage && stored.value === observedStorage)) {
      applyTheme();
      apply(doc);
      return;
    }
    hasObservedStorage = true;
    observedStorage = stored.value;
    setPreference(stored.value, false);
  }

  function init() {
    var stored = readStorageState();
    hasObservedStorage = stored.available;
    observedStorage = stored.available ? stored.value : null;
    if (stored.available) {
      preference = canonical(stored.value);
    } else {
      var meta = getMeta();
      preference = meta ? canonical(meta.getAttribute('content')) : 'system';
    }
    applyTheme();
    apply(doc);
  }

  function onSystemChange() {
    applyTheme();
    apply(doc);
  }

  if (doc && typeof doc.addEventListener === 'function') {
    doc.addEventListener('click', function (event) {
      var target = event && event.target && typeof event.target.closest === 'function' ? event.target : null;
      if (!target) return;
      var option = target.closest('[data-theme-option]');
      if (option) {
        setPreference(option.getAttribute('data-theme-option'), true);
        return;
      }
      if (target.closest('[data-theme-toggle]')) {
        toggle();
      }
    });
    if (doc.readyState === 'loading') {
      doc.addEventListener('DOMContentLoaded', function () { apply(doc); });
    }
  }

  if (typeof global.addEventListener === 'function') {
    global.addEventListener('storage', function (event) {
      if (event.key !== STORAGE_KEY && event.key !== null) return;
      try {
        if (event.storageArea && event.storageArea !== global.localStorage) return;
      } catch (_) {
        return;
      }
      var stored = readStorageState();
      if (!stored.available) return;
      // 以当前 localStorage 权威值为准，拒绝迟到的旧事件或未改变主题键的 clear() 覆盖本页较新选择。
      if (event.key !== null && canonical(stored.value) !== canonical(event.newValue)) return;
      if (hasObservedStorage && stored.value === observedStorage) return;
      hasObservedStorage = true;
      observedStorage = stored.value;
      setPreference(stored.value, false);
    });
    global.addEventListener('pageshow', syncFromStorage);
    global.addEventListener('iosbk:localechange', function () { apply(doc); });
  }

  if (darkQuery) {
    if (typeof darkQuery.addEventListener === 'function') darkQuery.addEventListener('change', onSystemChange);
    else if (typeof darkQuery.addListener === 'function') darkQuery.addListener(onSystemChange);
  }

  init();

  global.IOSBKTheme = {
    getPreference: function () { return preference; },
    getResolvedTheme: resolvedTheme,
    setPreference: function (value) { return setPreference(value, true); },
    toggle: toggle,
    apply: apply
  };
})(window);
