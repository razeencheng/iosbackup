'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const root = path.join(__dirname, '..');
const themeSource = fs.readFileSync(path.join(root, 'static/theme.js'), 'utf8');
const catalog = JSON.parse(fs.readFileSync(path.join(root, 'static/ui-messages.json'), 'utf8'));

function createElement(tag, attrs) {
  const map = Object.assign({}, attrs || {});
  const classes = new Set();
  const el = {
    tagName: tag.toUpperCase(),
    attrs: map,
    classList: {
      toggle(name, force) {
        if (force === undefined) {
          if (classes.has(name)) { classes.delete(name); return false; }
          classes.add(name); return true;
        }
        if (force) classes.add(name); else classes.delete(name);
        return !!force;
      },
      contains(name) { return classes.has(name); }
    },
    getAttribute(k) { return Object.prototype.hasOwnProperty.call(map, k) ? map[k] : null; },
    setAttribute(k, v) { map[k] = String(v); },
    removeAttribute(k) { delete map[k]; },
    closest(selector) {
      if (selector === '[data-theme-option]' && map['data-theme-option'] !== undefined) return el;
      if (selector === '[data-theme-toggle]' && map['data-theme-toggle'] !== undefined) return el;
      return null;
    }
  };
  return el;
}

function boot(options) {
  const opts = options || {};
  const store = Object.assign({}, opts.stored || {});
  let systemDark = !!opts.systemDark;
  let currentLocale = opts.locale || 'en';
  const mediaListeners = [];
  const docListeners = {};
  const winListeners = {};
  const htmlEl = createElement('html');
  const meta = createElement('meta', { name: 'color-scheme', content: opts.initialMeta || 'light dark' });
  const themeColorMetas = opts.omitThemeColor ? [] : [createElement('meta', { name: 'theme-color', content: '#EDF2F6' })];
  const optionButtons = ['system', 'light', 'dark'].map((v) => createElement('button', { 'data-theme-option': v }));
  const toggleBtn = createElement('button', { 'data-theme-toggle': '' });

  const localStorage = {
    getItem(k) {
      if (opts.storageThrows) throw new Error('blocked');
      return Object.prototype.hasOwnProperty.call(store, k) ? store[k] : null;
    },
    setItem(k, v) {
      if (opts.storageThrows || opts.writeThrows) throw new Error('blocked');
      store[k] = String(v);
      if (typeof opts.onAfterWrite === 'function') opts.onAfterWrite(store, k, String(v));
    },
    removeItem(k) {
      if (opts.storageThrows || opts.writeThrows) throw new Error('blocked');
      delete store[k];
      if (typeof opts.onAfterWrite === 'function') opts.onAfterWrite(store, k, null);
    }
  };

  const doc = {
    readyState: 'complete',
    documentElement: htmlEl,
    head: {
      appendChild(node) {
        if (node && node.tagName === 'META' && node.getAttribute('name') === 'theme-color') {
          themeColorMetas.push(node);
        }
      }
    },
    createElement(tag) { return createElement(tag); },
    querySelector(sel) {
      if (sel === 'meta[name="color-scheme"]') return meta;
      return null;
    },
    querySelectorAll(sel) {
      if (sel === '[data-theme-option]') return optionButtons;
      if (sel === '[data-theme-toggle]') return [toggleBtn];
      if (sel === 'meta[name="theme-color"]') return themeColorMetas;
      return [];
    },
    addEventListener(type, fn) { (docListeners[type] = docListeners[type] || []).push(fn); }
  };

  const win = {
    document: doc,
    localStorage,
    addEventListener(type, fn) { (winListeners[type] = winListeners[type] || []).push(fn); },
    matchMedia(query) {
      assert.equal(query, '(prefers-color-scheme: dark)');
      if (opts.legacyMediaQuery) {
        return {
          get matches() { return systemDark; },
          addListener(fn) { mediaListeners.push(fn); }
        };
      }
      return {
        get matches() { return systemDark; },
        addEventListener(type, fn) { if (type === 'change') mediaListeners.push(fn); }
      };
    }
  };
  if (opts.withI18n) {
    win.IOSBKI18n = {
      t(key) {
        return (catalog[currentLocale] && catalog[currentLocale][key]) || catalog.en[key] || key;
      }
    };
  }
  win.window = win;

  vm.runInNewContext(themeSource, win);
  return {
    api: win.IOSBKTheme,
    store,
    htmlEl,
    meta,
    themeColorMetas,
    optionButtons,
    toggleBtn,
    setSystemDark(next) {
      systemDark = !!next;
      mediaListeners.forEach((fn) => fn({ matches: systemDark }));
    },
    setLocale(next) {
      currentLocale = next;
      (winListeners['iosbk:localechange'] || []).forEach((fn) => fn({ detail: { locale: next } }));
    },
    fireStorage(key, newValue) {
      if (key === null) {
        Object.keys(store).forEach((k) => { delete store[k]; });
      } else if (newValue === null || newValue === undefined) {
        delete store[key];
      } else {
        store[key] = String(newValue);
      }
      (winListeners.storage || []).forEach((fn) => fn({ key, newValue, storageArea: localStorage }));
    },
    dispatchStaleStorage(key, newValue) {
      (winListeners.storage || []).forEach((fn) => fn({ key, newValue, storageArea: localStorage }));
    },
    firePageShow(persisted) {
      (winListeners.pageshow || []).forEach((fn) => fn({ persisted: !!persisted }));
    },
    click(el) {
      (docListeners.click || []).forEach((fn) => fn({ target: el }));
    }
  };
}

// 1. Default follows system without persisting a storage entry and updates data-theme + theme-color.
{
  const app = boot({ systemDark: false });
  assert.equal(app.api.getPreference(), 'system');
  assert.equal(app.api.getResolvedTheme(), 'light');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'light');
  assert.equal(app.meta.getAttribute('content'), 'light dark');
  assert.equal(app.themeColorMetas[0].getAttribute('content'), '#EDF2F6');
  assert.equal(app.store['iosbk_theme'], undefined);
  assert.equal(app.optionButtons[0].getAttribute('aria-pressed'), 'true');
  assert.equal(app.optionButtons[0].classList.contains('active'), true);

  app.setSystemDark(true);
  assert.equal(app.api.getPreference(), 'system');
  assert.equal(app.api.getResolvedTheme(), 'dark');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'dark');
  assert.equal(app.themeColorMetas[0].getAttribute('content'), '#0D131B');
}

// 2. Three-state segmented options update data-theme, meta, storage, and pressed states.
{
  const app = boot({ systemDark: false });
  app.click(app.optionButtons[2]); // dark
  assert.equal(app.api.getPreference(), 'dark');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'dark');
  assert.equal(app.meta.getAttribute('content'), 'dark');
  assert.equal(app.themeColorMetas[0].getAttribute('content'), '#0D131B');
  assert.equal(app.store['iosbk_theme'], 'dark');
  assert.equal(app.optionButtons[2].getAttribute('aria-pressed'), 'true');
  assert.equal(app.optionButtons[0].getAttribute('aria-pressed'), 'false');

  app.click(app.optionButtons[0]); // system
  assert.equal(app.api.getPreference(), 'system');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'light');
  assert.equal(app.meta.getAttribute('content'), 'light dark');
  assert.equal(app.store['iosbk_theme'], undefined);
}

// 3. Two-state toggle pins opposite of system, preserves pin across OS flips, and clears when returning to OS.
{
  const app = boot({ systemDark: false });
  app.click(app.toggleBtn);
  assert.equal(app.store['iosbk_theme'], 'dark');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'dark');
  assert.equal(app.meta.getAttribute('content'), 'dark');

  // OS changes to dark, then back to light: explicit override must stay pinned.
  app.setSystemDark(true);
  assert.equal(app.store['iosbk_theme'], 'dark');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'dark');
  app.setSystemDark(false);
  assert.equal(app.store['iosbk_theme'], 'dark');
  assert.equal(app.api.getResolvedTheme(), 'dark');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'dark');

  // Toggling again targets light, which matches current OS -> remove stored override.
  app.click(app.toggleBtn);
  assert.equal(app.store['iosbk_theme'], undefined);
  assert.equal(app.api.getPreference(), 'system');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'light');
  assert.equal(app.meta.getAttribute('content'), 'light dark');
}

// 4. Cross-tab storage sync, bfcache pageshow sync, legacy addListener, and blocked localStorage resilience.
{
  const app = boot({ systemDark: false, legacyMediaQuery: true });
  app.fireStorage('iosbk_theme', 'dark');
  assert.equal(app.api.getPreference(), 'dark');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'dark');
  assert.equal(app.meta.getAttribute('content'), 'dark');
  app.fireStorage('iosbk_theme', null);
  assert.equal(app.api.getPreference(), 'system');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'light');
  assert.equal(app.meta.getAttribute('content'), 'light dark');

  // Stale cross-tab storage events must not overwrite a newer authoritative localStorage write.
  app.api.setPreference('light');
  assert.equal(app.api.getPreference(), 'light');
  app.dispatchStaleStorage('iosbk_theme', 'dark');
  assert.equal(app.api.getPreference(), 'light');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'light');
  app.dispatchStaleStorage(null, null);
  assert.equal(app.api.getPreference(), 'light');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'light');

  // Authoritative localStorage.clear() resets the tab back to system.
  app.fireStorage(null, null);
  assert.equal(app.api.getPreference(), 'system');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'light');

  // Legacy MediaQueryList.addListener still responds to OS changes.
  app.setSystemDark(true);
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'dark');
  app.setSystemDark(false);
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'light');

  // Simulate another page in the same tab updating localStorage before Back navigation (bfcache pageshow).
  app.store['iosbk_theme'] = 'dark';
  app.firePageShow(true);
  assert.equal(app.api.getPreference(), 'dark');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'dark');
  assert.equal(app.optionButtons[2].getAttribute('aria-pressed'), 'true');
  delete app.store['iosbk_theme'];
  app.firePageShow(true);
  assert.equal(app.api.getPreference(), 'system');
  assert.equal(app.htmlEl.getAttribute('data-theme'), 'light');

  // Fully blocked storage keeps in-tab choice even across pageshow.
  const blocked = boot({ storageThrows: true, systemDark: false });
  blocked.api.setPreference('dark');
  assert.equal(blocked.api.getPreference(), 'dark');
  assert.equal(blocked.htmlEl.getAttribute('data-theme'), 'dark');
  blocked.firePageShow(true);
  assert.equal(blocked.api.getPreference(), 'dark');
  assert.equal(blocked.htmlEl.getAttribute('data-theme'), 'dark');

  // Write-only storage failure (quota full) keeps local choice on pageshow while still syncing external storage changes.
  const quotaFull = boot({ stored: { iosbk_theme: 'light' }, writeThrows: true, systemDark: false });
  assert.equal(quotaFull.api.getPreference(), 'light');
  quotaFull.api.setPreference('dark');
  assert.equal(quotaFull.api.getPreference(), 'dark');
  assert.equal(quotaFull.htmlEl.getAttribute('data-theme'), 'dark');
  quotaFull.firePageShow(true);
  assert.equal(quotaFull.api.getPreference(), 'dark');
  assert.equal(quotaFull.htmlEl.getAttribute('data-theme'), 'dark');
  quotaFull.dispatchStaleStorage(null, null);
  assert.equal(quotaFull.api.getPreference(), 'dark');
  delete quotaFull.store['iosbk_theme'];
  quotaFull.firePageShow(true);
  assert.equal(quotaFull.api.getPreference(), 'system');
  assert.equal(quotaFull.htmlEl.getAttribute('data-theme'), 'light');

  // Interleaved cross-tab write immediately after a successful local write must not be swallowed.
  let injected = false;
  const interleaved = boot({
    systemDark: false,
    onAfterWrite(s, k, v) {
      if (!injected && k === 'iosbk_theme' && v === 'dark') {
        injected = true;
        s[k] = 'light';
      }
    }
  });
  interleaved.api.setPreference('dark');
  assert.equal(interleaved.api.getPreference(), 'dark');
  assert.equal(interleaved.store['iosbk_theme'], 'light');
  interleaved.dispatchStaleStorage('iosbk_theme', 'light');
  assert.equal(interleaved.api.getPreference(), 'light');
  assert.equal(interleaved.htmlEl.getAttribute('data-theme'), 'light');

  // Same interleaved race when another tab writes right after removeItem('system'), resolved via pageshow.
  let injectedAfterClear = false;
  const interleavedPageShow = boot({
    stored: { iosbk_theme: 'light' },
    systemDark: false,
    onAfterWrite(s, k, v) {
      if (!injectedAfterClear && k === 'iosbk_theme' && v === null) {
        injectedAfterClear = true;
        s[k] = 'dark';
      }
    }
  });
  interleavedPageShow.api.setPreference('system');
  assert.equal(interleavedPageShow.api.getPreference(), 'system');
  interleavedPageShow.firePageShow(true);
  assert.equal(interleavedPageShow.api.getPreference(), 'dark');
  assert.equal(interleavedPageShow.htmlEl.getAttribute('data-theme'), 'dark');
}

// 5. Missing theme-color meta is auto-created and live locale switching updates toggle labels.
{
  const app = boot({ systemDark: false, omitThemeColor: true, withI18n: true, locale: 'en' });
  assert.equal(app.themeColorMetas.length, 1);
  assert.equal(app.themeColorMetas[0].getAttribute('content'), '#EDF2F6');
  assert.equal(app.toggleBtn.getAttribute('aria-label'), catalog.en['theme.toggleToDark']);
  assert.equal(app.toggleBtn.getAttribute('title'), catalog.en['theme.toggleToDark']);

  app.setLocale('zh-CN');
  assert.equal(app.toggleBtn.getAttribute('aria-label'), catalog['zh-CN']['theme.toggleToDark']);
  assert.equal(app.toggleBtn.getAttribute('title'), catalog['zh-CN']['theme.toggleToDark']);

  app.click(app.toggleBtn);
  assert.equal(app.themeColorMetas[0].getAttribute('content'), '#0D131B');
  assert.equal(app.toggleBtn.getAttribute('aria-label'), catalog['zh-CN']['theme.toggleToLight']);

  app.setLocale('en');
  assert.equal(app.toggleBtn.getAttribute('aria-label'), catalog.en['theme.toggleToLight']);
}

// 6. Template, stylesheet, and dark mode WCAG AA contrast contract checks.
{
  const uiCSS = fs.readFileSync(path.join(root, 'static/ui-system.css'), 'utf8');
  assert.match(uiCSS, /:root\[data-theme="dark"\]\{[\s\S]*color-scheme:\s*dark/);
  assert.doesNotMatch(uiCSS, /:has\(/, 'dark mode must not depend on :has() selectors');
  assert.doesNotMatch(uiCSS, /light-dark\(/, 'dark mode should use a single data-theme token source without light-dark() duplication');
  assert.doesNotMatch(uiCSS, /--iosbk-logo-bg/, 'unused --iosbk-logo-bg token must be removed');

  // Parse light and dark token hex values and enforce WCAG AA (>= 4.5:1 text, >= 3.0:1 UI graphics/focus).
  const parseTokens = (block) => {
    const tokens = {};
    for (const m of block.matchAll(/(--iosbk-[a-z-]+):\s*(#[0-9a-fA-F]{6})\b/g)) {
      tokens[m[1]] = m[2];
    }
    return tokens;
  };
  const lightBlockMatch = uiCSS.match(/:root\{([^}]+)\}/);
  const darkBlockMatch = uiCSS.match(/:root\[data-theme="dark"\]\{([^}]+)\}/);
  assert.ok(lightBlockMatch, 'ui-system.css must define :root');
  assert.ok(darkBlockMatch, 'ui-system.css must define :root[data-theme="dark"]');
  const lightTokens = parseTokens(lightBlockMatch[1]);
  const darkTokens = parseTokens(darkBlockMatch[1]);
  const lum = (hex) => {
    const ch = [0, 2, 4].map((i) => parseInt(hex.slice(1 + i, 3 + i), 16) / 255)
      .map((v) => (v <= 0.04045 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4)));
    return 0.2126 * ch[0] + 0.7152 * ch[1] + 0.0722 * ch[2];
  };
  const contrast = (a, b) => {
    const [l1, l2] = [lum(a), lum(b)].sort((x, y) => y - x);
    return (l1 + 0.05) / (l2 + 0.05);
  };
  const aaPairs = [
    ['--iosbk-ink on --iosbk-surface', darkTokens['--iosbk-ink'], darkTokens['--iosbk-surface']],
    ['--iosbk-ink-muted on --iosbk-surface', darkTokens['--iosbk-ink-muted'], darkTokens['--iosbk-surface']],
    ['--iosbk-ink-muted on --iosbk-surface-subtle', darkTokens['--iosbk-ink-muted'], darkTokens['--iosbk-surface-subtle']],
    ['--iosbk-brand-text on --iosbk-surface', darkTokens['--iosbk-brand-text'], darkTokens['--iosbk-surface']],
    ['--iosbk-brand-text on --iosbk-surface-subtle', darkTokens['--iosbk-brand-text'], darkTokens['--iosbk-surface-subtle']],
    ['--iosbk-segmented-active-ink on --iosbk-segmented-active-bg', darkTokens['--iosbk-segmented-active-ink'], darkTokens['--iosbk-segmented-active-bg']],
    ['#FFFFFF on --iosbk-brand', '#FFFFFF', darkTokens['--iosbk-brand']],
    ['#FFFFFF on --iosbk-brand-hover', '#FFFFFF', darkTokens['--iosbk-brand-hover']],
    ['#FFFFFF on --iosbk-success-solid', '#FFFFFF', darkTokens['--iosbk-success-solid']],
    ['#FFFFFF on --iosbk-success-solid-hover', '#FFFFFF', darkTokens['--iosbk-success-solid-hover']],
    ['#FFFFFF on --iosbk-warning-solid', '#FFFFFF', darkTokens['--iosbk-warning-solid']],
    ['#FFFFFF on --iosbk-warning-solid-hover', '#FFFFFF', darkTokens['--iosbk-warning-solid-hover']],
    ['#FFFFFF on --iosbk-danger', '#FFFFFF', darkTokens['--iosbk-danger']],
    ['#FFFFFF on --iosbk-danger-hover', '#FFFFFF', darkTokens['--iosbk-danger-hover']]
  ];
  for (const [label, fg, bg] of aaPairs) {
    assert.ok(fg && bg, `missing dark token for contrast check: ${label}`);
    const ratio = contrast(fg, bg);
    assert.ok(ratio >= 4.5, `${label} (${fg} on ${bg}) contrast ${ratio.toFixed(2)} < 4.5`);
  }
  const nonTextPairs = [
    ['dark segmented active border on track', darkTokens['--iosbk-segmented-active-border'], darkTokens['--iosbk-surface-subtle']],
    ['dark segmented active border on active fill', darkTokens['--iosbk-segmented-active-border'], darkTokens['--iosbk-segmented-active-bg']],
    ['dark input border on surface', darkTokens['--iosbk-input-border'], darkTokens['--iosbk-surface']],
    ['dark input border on surface-subtle', darkTokens['--iosbk-input-border'], darkTokens['--iosbk-surface-subtle']],
    ['dark input border on surface-muted', darkTokens['--iosbk-input-border'], darkTokens['--iosbk-surface-muted']],
    ['dark toggle-off track on surface', darkTokens['--iosbk-toggle-off'], darkTokens['--iosbk-surface']],
    ['dark toggle-off track on surface-subtle', darkTokens['--iosbk-toggle-off'], darkTokens['--iosbk-surface-subtle']],
    ['dark toggle-off track on surface-muted', darkTokens['--iosbk-toggle-off'], darkTokens['--iosbk-surface-muted']],
    ['dark toggle-off knob on track', '#FFFFFF', darkTokens['--iosbk-toggle-off']],
    ['dark toggle-on track on surface', darkTokens['--iosbk-toggle-on'], darkTokens['--iosbk-surface']],
    ['dark toggle-on track on surface-subtle', darkTokens['--iosbk-toggle-on'], darkTokens['--iosbk-surface-subtle']],
    ['dark toggle-on knob on track', '#FFFFFF', darkTokens['--iosbk-toggle-on']],
    ['dark progress fill on track', darkTokens['--iosbk-progress-fill'], darkTokens['--iosbk-track']],
    ['dark progress scan on track', darkTokens['--iosbk-progress-scan'], darkTokens['--iosbk-track']],
    ['dark progress fill on onboarding track', darkTokens['--iosbk-progress-fill'], darkTokens['--iosbk-border-subtle']],
    ['dark focus outline on bg', darkTokens['--iosbk-focus'], darkTokens['--iosbk-bg']],
    ['dark focus outline on surface', darkTokens['--iosbk-focus'], darkTokens['--iosbk-surface']],
    ['dark focus outline on surface-subtle', darkTokens['--iosbk-focus'], darkTokens['--iosbk-surface-subtle']],
    ['light segmented active border on track', lightTokens['--iosbk-segmented-active-border'], lightTokens['--iosbk-surface-subtle']],
    ['light segmented active border on active fill', lightTokens['--iosbk-segmented-active-border'], lightTokens['--iosbk-segmented-active-bg']],
    ['light input border on surface', lightTokens['--iosbk-input-border'], lightTokens['--iosbk-surface']],
    ['light input border on surface-subtle', lightTokens['--iosbk-input-border'], lightTokens['--iosbk-surface-subtle']],
    ['light toggle-off track on surface', lightTokens['--iosbk-toggle-off'], lightTokens['--iosbk-surface']],
    ['light toggle-off track on surface-subtle', lightTokens['--iosbk-toggle-off'], lightTokens['--iosbk-surface-subtle']],
    ['light toggle-off knob on track', '#FFFFFF', lightTokens['--iosbk-toggle-off']],
    ['light toggle-on track on surface', lightTokens['--iosbk-toggle-on'], lightTokens['--iosbk-surface']],
    ['light toggle-on knob on track', '#FFFFFF', lightTokens['--iosbk-toggle-on']],
    ['light progress fill on track', lightTokens['--iosbk-progress-fill'], lightTokens['--iosbk-track']],
    ['light progress scan on track', lightTokens['--iosbk-progress-scan'], lightTokens['--iosbk-track']],
    ['light focus outline on bg', lightTokens['--iosbk-focus'], lightTokens['--iosbk-bg']],
    ['light focus outline on surface', lightTokens['--iosbk-focus'], lightTokens['--iosbk-surface']],
    ['light focus outline on surface-subtle', lightTokens['--iosbk-focus'], lightTokens['--iosbk-surface-subtle']]
  ];
  for (const [label, fg, bg] of nonTextPairs) {
    assert.ok(fg && bg, `missing token for non-text contrast check: ${label}`);
    const ratio = contrast(fg, bg);
    assert.ok(ratio >= 3.0, `${label} (${fg} on ${bg}) contrast ${ratio.toFixed(2)} < 3.0`);
  }

  for (const rel of ['static/ui-system.css', 'static/auto-auth.css', 'static/backup-browser.css', 'static/backup-console.css', 'static/backup-history.css', 'templates/index.html']) {
    const source = fs.readFileSync(path.join(root, rel), 'utf8');
    assert.doesNotMatch(source, /outline:\s*2px solid var\(--iosbk-brand\)/, `${rel} focus outlines must use --iosbk-focus`);
  }

  const expectedInit = `<script>(function(){var s;try{s=localStorage.getItem('iosbk_theme');}catch(_){}var d=s==='dark'||(s!=='light'&&typeof matchMedia==='function'&&matchMedia('(prefers-color-scheme:dark)').matches);document.documentElement.setAttribute('data-theme',d?'dark':'light');var m=document.querySelector('meta[name="color-scheme"]');if(m&&(s==='light'||s==='dark'))m.content=s;var t=document.querySelector('meta[name="theme-color"]');if(t)t.content=d?'#0D131B':'#EDF2F6';})();</script>`;

  const menuTemplates = ['index.html', 'onboarding.html', 'notifications.html', 'shortcuts.html', 'auto_auth.html'];
  for (const name of menuTemplates) {
    const html = fs.readFileSync(path.join(root, 'templates', name), 'utf8');
    assert.match(html, /<meta name="color-scheme" content="light dark">/, `${name} must declare light dark color-scheme`);
    assert.match(html, /<meta name="theme-color" content="#EDF2F6">/, `${name} must declare theme-color meta`);
    assert.ok(html.includes(expectedInit), `${name} must include the shared FOUC-prevention script`);
    assert.match(html, /\/static\/theme\.js/, `${name} must load theme.js`);
    assert.match(html, /data-theme-option="dark"/, `${name} must expose dark theme selector in menu`);
  }

  for (const name of ['login.html', 'hook_confirm.html']) {
    const html = fs.readFileSync(path.join(root, 'templates', name), 'utf8');
    assert.match(html, /<meta name="color-scheme" content="light dark">/, `${name} must declare light dark color-scheme`);
    assert.match(html, /<meta name="theme-color" content="#EDF2F6">/, `${name} must declare theme-color meta`);
    assert.ok(html.includes(expectedInit), `${name} must include the shared FOUC-prevention script`);
    assert.match(html, /\/static\/theme\.js/, `${name} must load theme.js`);
    assert.match(html, /data-theme-toggle/, `${name} must expose compact theme toggle`);
  }

  for (const lang of ['en', 'zh-CN']) {
    for (const key of ['common.theme', 'theme.system', 'theme.light', 'theme.dark', 'theme.toggleToDark', 'theme.toggleToLight']) {
      assert.ok(catalog[lang][key], `missing i18n key ${key} for ${lang}`);
    }
  }
}

console.log('theme controller and dark mode web UI contracts passed');
