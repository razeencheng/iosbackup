(function (global) {
  'use strict';
  var STORAGE_KEY = 'color-scheme';
  var doc = global.document;
  var darkQuery = typeof global.matchMedia === 'function' ? global.matchMedia('(prefers-color-scheme: dark)') : null;
  var preference = 'system';

  function canonical(value) {
    return value === 'light' || value === 'dark' ? value : 'system';
  }

  function readStorage() {
    try {
      return global.localStorage.getItem(STORAGE_KEY);
    } catch (_) {
      return null;
    }
  }

  function writeStorage(value) {
    try {
      if (value === 'system') global.localStorage.removeItem(STORAGE_KEY);
      else global.localStorage.setItem(STORAGE_KEY, value);
    } catch (_) {}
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
    if (!metas || !metas.length) return;
    var active = resolvedTheme();
    var color = active === 'dark' ? '#0D131B' : '#EDF2F6';
    for (var i = 0; i < metas.length; i++) {
      if (!metas[i].getAttribute('media')) metas[i].setAttribute('content', color);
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

  function applyMeta() {
    var meta = getMeta();
    var content = preference === 'system' ? 'light dark' : preference;
    if (meta && meta.getAttribute('content') !== content) {
      meta.setAttribute('content', content);
    }
    syncThemeColor();
  }

  function setPreference(value, persist) {
    var next = canonical(value);
    var changed = next !== preference;
    preference = next;
    if (persist !== false) writeStorage(preference);
    applyMeta();
    apply(doc);
    if (changed && typeof global.dispatchEvent === 'function' && typeof global.CustomEvent === 'function') {
      global.dispatchEvent(new global.CustomEvent('iosbk:themechange', {
        detail: { preference: preference, resolved: resolvedTheme() }
      }));
    }
    return preference;
  }

  function toggle() {
    var target = resolvedTheme() === 'dark' ? 'light' : 'dark';
    return setPreference(target === systemTheme() ? 'system' : target, true);
  }

  function init() {
    var stored = readStorage();
    if (stored === 'light' || stored === 'dark') {
      preference = stored;
    } else {
      var meta = getMeta();
      preference = meta ? canonical(meta.getAttribute('content')) : 'system';
    }
    applyMeta();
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
      setPreference(event.key === null ? readStorage() : event.newValue, false);
    });
    global.addEventListener('iosbk:localechange', function () { apply(doc); });
  }

  if (darkQuery && typeof darkQuery.addEventListener === 'function') {
    darkQuery.addEventListener('change', function () {
      syncThemeColor();
      apply(doc);
    });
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
