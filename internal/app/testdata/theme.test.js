'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const root = path.join(__dirname, '..');
const themeSource = fs.readFileSync(path.join(root, 'static/theme.js'), 'utf8');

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
  const mediaListeners = [];
  const docListeners = {};
  const winListeners = {};
  const meta = createElement('meta', { name: 'color-scheme', content: opts.initialMeta || 'light dark' });
  const themeColorMeta = createElement('meta', { name: 'theme-color', content: '#EDF2F6' });
  const optionButtons = ['system', 'light', 'dark'].map((v) => createElement('button', { 'data-theme-option': v }));
  const toggleBtn = createElement('button', { 'data-theme-toggle': '' });

  const localStorage = {
    getItem(k) {
      if (opts.storageThrows) throw new Error('blocked');
      return Object.prototype.hasOwnProperty.call(store, k) ? store[k] : null;
    },
    setItem(k, v) {
      if (opts.storageThrows) throw new Error('blocked');
      store[k] = String(v);
    },
    removeItem(k) {
      if (opts.storageThrows) throw new Error('blocked');
      delete store[k];
    }
  };

  const doc = {
    readyState: 'complete',
    head: { appendChild() {} },
    querySelector(sel) {
      if (sel === 'meta[name="color-scheme"]') return meta;
      return null;
    },
    querySelectorAll(sel) {
      if (sel === '[data-theme-option]') return optionButtons;
      if (sel === '[data-theme-toggle]') return [toggleBtn];
      if (sel === 'meta[name="theme-color"]') return [themeColorMeta];
      return [];
    },
    addEventListener(type, fn) { (docListeners[type] = docListeners[type] || []).push(fn); }
  };

  const events = [];
  const win = {
    document: doc,
    localStorage,
    CustomEvent: function CustomEvent(type, init) { this.type = type; this.detail = init && init.detail; },
    dispatchEvent(evt) { events.push(evt); },
    addEventListener(type, fn) { (winListeners[type] = winListeners[type] || []).push(fn); },
    matchMedia(query) {
      assert.equal(query, '(prefers-color-scheme: dark)');
      return {
        get matches() { return systemDark; },
        addEventListener(type, fn) { if (type === 'change') mediaListeners.push(fn); }
      };
    }
  };
  win.window = win;

  vm.runInNewContext(themeSource, win);
  return {
    api: win.IOSBKTheme,
    store,
    meta,
    themeColorMeta,
    optionButtons,
    toggleBtn,
    events,
    setSystemDark(next) {
      systemDark = !!next;
      mediaListeners.forEach((fn) => fn({ matches: systemDark }));
    },
    fireStorage(key, newValue) {
      (winListeners.storage || []).forEach((fn) => fn({ key, newValue, storageArea: localStorage }));
    },
    click(el) {
      (docListeners.click || []).forEach((fn) => fn({ target: el }));
    }
  };
}

// 1. Default follows system without persisting a storage entry.
{
  const app = boot({ systemDark: false });
  assert.equal(app.api.getPreference(), 'system');
  assert.equal(app.api.getResolvedTheme(), 'light');
  assert.equal(app.meta.getAttribute('content'), 'light dark');
  assert.equal(app.store['color-scheme'], undefined);
  assert.equal(app.optionButtons[0].getAttribute('aria-pressed'), 'true');
  assert.equal(app.optionButtons[0].classList.contains('active'), true);

  app.setSystemDark(true);
  assert.equal(app.api.getPreference(), 'system');
  assert.equal(app.api.getResolvedTheme(), 'dark');
  assert.equal(app.themeColorMeta.getAttribute('content'), '#0D131B');
}

// 2. Three-state segmented options update meta, storage, and pressed states.
{
  const app = boot({ systemDark: false });
  app.click(app.optionButtons[2]); // dark
  assert.equal(app.api.getPreference(), 'dark');
  assert.equal(app.meta.getAttribute('content'), 'dark');
  assert.equal(app.store['color-scheme'], 'dark');
  assert.equal(app.optionButtons[2].getAttribute('aria-pressed'), 'true');
  assert.equal(app.optionButtons[0].getAttribute('aria-pressed'), 'false');

  app.click(app.optionButtons[0]); // system
  assert.equal(app.api.getPreference(), 'system');
  assert.equal(app.meta.getAttribute('content'), 'light dark');
  assert.equal(app.store['color-scheme'], undefined);
}

// 3. Two-state toggle pins opposite of system, preserves pin across OS flips, and clears when returning to OS.
{
  const app = boot({ systemDark: false });
  app.click(app.toggleBtn);
  assert.equal(app.store['color-scheme'], 'dark');
  assert.equal(app.meta.getAttribute('content'), 'dark');

  // OS changes to dark, then back to light: explicit override must stay pinned.
  app.setSystemDark(true);
  assert.equal(app.store['color-scheme'], 'dark');
  app.setSystemDark(false);
  assert.equal(app.store['color-scheme'], 'dark');
  assert.equal(app.api.getResolvedTheme(), 'dark');

  // Toggling again targets light, which matches current OS -> remove stored override.
  app.click(app.toggleBtn);
  assert.equal(app.store['color-scheme'], undefined);
  assert.equal(app.api.getPreference(), 'system');
  assert.equal(app.meta.getAttribute('content'), 'light dark');
}

// 4. Cross-tab storage sync and blocked localStorage resilience.
{
  const app = boot({ systemDark: false });
  app.fireStorage('color-scheme', 'dark');
  assert.equal(app.api.getPreference(), 'dark');
  assert.equal(app.meta.getAttribute('content'), 'dark');
  app.fireStorage('color-scheme', null);
  assert.equal(app.api.getPreference(), 'system');
  assert.equal(app.meta.getAttribute('content'), 'light dark');

  const blocked = boot({ storageThrows: true, systemDark: false });
  blocked.api.setPreference('dark');
  assert.equal(blocked.api.getPreference(), 'dark');
  assert.equal(blocked.meta.getAttribute('content'), 'dark');
}

// 5. Template and stylesheet dark mode contract checks.
{
  const uiCSS = fs.readFileSync(path.join(root, 'static/ui-system.css'), 'utf8');
  assert.match(uiCSS, /color-scheme:\s*light dark/);
  assert.match(uiCSS, /:root:has\(> head > meta\[name="color-scheme"\]\[content="dark"\]\)/);
  assert.match(uiCSS, /@media\(prefers-color-scheme:dark\)/);
  assert.match(uiCSS, /light-dark\(/);

  const menuTemplates = ['index.html', 'onboarding.html', 'notifications.html', 'shortcuts.html'];
  for (const name of menuTemplates) {
    const html = fs.readFileSync(path.join(root, 'templates', name), 'utf8');
    assert.match(html, /<meta name="color-scheme" content="light dark">/, `${name} must declare light dark color-scheme`);
    assert.match(html, /localStorage\.getItem\('color-scheme'\)/, `${name} must prevent FOUC inline`);
    assert.match(html, /\/static\/theme\.js/, `${name} must load theme.js`);
    assert.match(html, /data-theme-option="dark"/, `${name} must expose dark theme selector in menu`);
  }

  for (const name of ['login.html', 'hook_confirm.html']) {
    const html = fs.readFileSync(path.join(root, 'templates', name), 'utf8');
    assert.match(html, /<meta name="color-scheme" content="light dark">/, `${name} must declare light dark color-scheme`);
    assert.match(html, /localStorage\.getItem\('color-scheme'\)/, `${name} must prevent FOUC inline`);
    assert.match(html, /\/static\/theme\.js/, `${name} must load theme.js`);
    assert.match(html, /data-theme-toggle/, `${name} must expose compact theme toggle`);
  }

  const catalog = JSON.parse(fs.readFileSync(path.join(root, 'static/ui-messages.json'), 'utf8'));
  for (const lang of ['en', 'zh-CN']) {
    for (const key of ['common.theme', 'theme.system', 'theme.light', 'theme.dark', 'theme.toggleToDark', 'theme.toggleToLight']) {
      assert.ok(catalog[lang][key], `missing i18n key ${key} for ${lang}`);
    }
  }
}

console.log('theme controller and dark mode web UI contracts passed');
