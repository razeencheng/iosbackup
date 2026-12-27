(function (global) {
  'use strict';
  var catalogs = { en: {}, 'zh-CN': {} };
  function canonical(value) {
    value = String(value || '').trim().replace(/_/g, '-').toLowerCase();
    if (!/^[a-z]{2,8}(?:-[a-z0-9]{1,8})*$/.test(value)) return '';
    if (value === 'zh' || value === 'zh-cn' || value === 'zh-sg' || value === 'zh-hans' || value.indexOf('zh-hans-') === 0) return 'zh-CN';
    if (value === 'en' || value.indexOf('en-') === 0) return 'en';
    return '';
  }
  function storageValue(key) { try { return { available: true, value: global.localStorage.getItem(key) }; } catch (_) { return { available: false, value: null }; } }
  function readStorage(key) { return storageValue(key).value; }
  function writeStorage(key, value) { try { global.localStorage.setItem(key, value); } catch (_) {} }
  function readCookie() {
    try { var match = global.document.cookie.match(/(?:^|;\s*)iosbk_lang=([^;]*)/); return match ? decodeURIComponent(match[1]) : ''; } catch (_) { return ''; }
  }
  function resolveLocale() {
    var selected = canonical(readCookie()) || canonical(readStorage('iosbk_lang')) || canonical(readStorage('iosbk_guide_lang'));
    if (selected) return selected;
    var languages = global.navigator.languages || [global.navigator.language];
    for (var i = 0; i < languages.length; i++) { selected = canonical(languages[i]); if (selected) return selected; }
    return 'en';
  }
  var locale = resolveLocale(), observedCookie = '', observedStorage = null;
  var timezone = 'Asia/Shanghai';
  function setTimezone(value) {
    if (!value) return;
    try { new Intl.DateTimeFormat('en', {timeZone: value}); timezone = value; } catch (_) {}
  }
  setTimezone((global.document.documentElement.dataset || {}).timezone);
  function persist(writePreference) {
    if (writePreference !== false && readStorage('iosbk_lang') !== locale) writeStorage('iosbk_lang', locale);
    global.document.documentElement.lang = locale;
    if (readCookie() !== locale) {
      try { global.document.cookie = 'iosbk_lang=' + locale + '; Path=/; Max-Age=31536000; SameSite=Lax' + (global.location && global.location.protocol === 'https:' ? '; Secure' : ''); } catch (_) {}
    }
    // 写入失败也记录已观察值，避免页面恢复焦点时撤销本页刚作出的选择。
    observedCookie = readCookie(); observedStorage = readStorage('iosbk_lang');
  }
  function register(resources) {
    Object.keys(resources).forEach(function (language) {
      if (!catalogs[language]) catalogs[language] = {};
      Object.keys(resources[language]).forEach(function (key) { catalogs[language][key] = resources[language][key]; });
    });
  }
  function has(key) { return Object.prototype.hasOwnProperty.call(catalogs[locale] || {}, key) || Object.prototype.hasOwnProperty.call(catalogs.en, key); }
  function t(key, params) {
    params = Object.assign({timezone: timezone}, params || {});
    var value = (catalogs[locale] || {})[key];
    if (value == null) value = catalogs.en[key];
    if (value == null) return key;
    return String(value).replace(/\{([\w]+)\}/g, function (match, name) { return params && params[name] != null ? String(params[name]) : match; });
  }
  function message(payload, fallbackKey) {
    var key = payload && (has(payload.message_code) ? payload.message_code : payload.code);
    var reason = t(key && has(key) ? key : (fallbackKey || 'common.operationFailed'), payload && payload.params);
    var context = payload && payload.message_context;
    if (context && context.kind === 'notification_channel' && typeof context.channel === 'string' && typeof context.name === 'string') {
      return t('api.notification_channel_context', { channel: context.channel, name: context.name, reason: reason });
    }
    return reason;
  }
  function tree(prefix) {
    var result = {};
    Object.keys(catalogs.en).forEach(function (key) {
      if (key.indexOf(prefix + '.') !== 0) return;
      var parts = key.slice(prefix.length + 1).split('.'), node = result;
      parts.forEach(function (part, index) {
        if (index === parts.length - 1) node[part] = t(key);
        else node = node[part] || (node[part] = /^\d+$/.test(parts[index + 1]) ? [] : {});
      });
    });
    return result;
  }
  function apply(root) {
    root = root || global.document;
    [['data-i18n', 'textContent'], ['data-i18n-ph', 'placeholder'], ['data-i18n-title', 'title'], ['data-i18n-href', 'href'], ['data-i18n-alt', 'alt'], ['data-i18n-aria', 'aria-label']].forEach(function (pair) {
      root.querySelectorAll('[' + pair[0] + ']').forEach(function (node) {
        var params = null, rawParams = pair[0] === 'data-i18n' ? node.getAttribute('data-i18n-params') : null;
        if (rawParams) { try { params = JSON.parse(rawParams); } catch (_) {} }
        var value = t(node.getAttribute(pair[0]), params);
        if (pair[1] === 'textContent') node.textContent = value;
        else node.setAttribute(pair[1], value);
      });
    });
    root.querySelectorAll('[data-lang]').forEach(function (button) {
      var selected = canonical(button.getAttribute('data-lang')) === locale;
      button.classList.toggle('active', selected); button.setAttribute('aria-pressed', selected ? 'true' : 'false');
    });
  }
  function selectLocale(selected, writePreference) {
    var changed = selected !== locale;
    locale = selected; persist(writePreference);
    if (changed) global.dispatchEvent(new CustomEvent('iosbk:localechange', { detail: { locale: locale } }));
    return true;
  }
  function setLocale(value) {
    var selected = canonical(value);
    return selected ? selectLocale(selected, true) : false;
  }
  function syncPreferences() {
    var cookie = readCookie(), stored = readStorage('iosbk_lang');
    var selected = cookie !== observedCookie ? canonical(cookie) : '';
    if (!selected && stored !== observedStorage) selected = canonical(stored);
    if (selected) selectLocale(selected, true);
    else { observedCookie = cookie; observedStorage = stored; }
  }
  global.addEventListener('storage', function (event) {
    if (event.key !== 'iosbk_lang') return;
    try { if (event.storageArea && event.storageArea !== global.localStorage) return; } catch (_) { return; }
    var selected = canonical(event.newValue), stored = storageValue('iosbk_lang');
    if (!selected) return;
    // 缺失键不能为旧事件作证；读取受阻时仅接受与共享 cookie 一致的事件。
    if (stored.available ? canonical(stored.value) !== selected : canonical(readCookie()) !== selected) return;
    // 事件的写入已经完成；只同步内存与 cookie，不向其他页面重复广播。
    selectLocale(selected, false);
  });
  global.addEventListener('pageshow', syncPreferences);
  global.addEventListener('focus', syncPreferences);
  function parseDate(value) {
    if (!value) return null;
    // 旧接口的无偏移时间仍按北京时间解析，显示时再转换到部署时区。
    var input = /^\d{4}-\d\d-\d\d \d\d:\d\d(?::\d\d)?$/.test(value) ? value.replace(' ', 'T') + '+08:00' : value;
    var date = new Date(input);
    return Number.isNaN(date.getTime()) ? null : date;
  }
  function formatDate(value) {
    var date = parseDate(value);
    if (!date) return value ? String(value) : '';
    return new Intl.DateTimeFormat(locale, { timeZone: timezone, year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false }).format(date);
  }
  // 相对时长（“5 分钟前”）只用于旁注，读的是浏览器本机时钟；绝对时间仍以部署时区展示。
  function formatRelative(value, now) {
    var date = parseDate(value);
    if (!date) return '';
    var seconds = (date.getTime() - (typeof now === 'number' ? now : Date.now())) / 1000;
    if (!Number.isFinite(seconds)) return '';
    var abs = Math.abs(seconds), unit, amount;
    if (abs < 60) return t('time.justNow');
    if (abs < 3600) { unit = 'minute'; amount = Math.trunc(seconds / 60); }
    else if (abs < 86400) { unit = 'hour'; amount = Math.trunc(seconds / 3600); }
    else if (abs < 2592000) { unit = 'day'; amount = Math.round(seconds / 86400); }
    else if (abs < 31536000) {
      // 345–364 天用 round 会算出「12 个月前」；向下取整并夹在 11 以内，避免和「1 年前」重叠。
      unit = 'month'; amount = Math.trunc(seconds / 2592000);
      if (amount <= -12) amount = -11; else if (amount >= 12) amount = 11;
    }
    else { unit = 'year'; amount = Math.round(seconds / 31536000); }
    return relativeText(amount, unit);
  }
  function relativeText(amount, unit) {
    try {
      if (Intl && Intl.RelativeTimeFormat) return new Intl.RelativeTimeFormat(locale, { numeric: 'auto' }).format(amount, unit);
    } catch (_) {}
    // 回退文案只有「N 分钟前」这类过去式；本机时钟偏快（amount > 0）时宁可不显示旁注，
    // 也不能把未来时间说成过去。
    if (amount > 0) return '';
    return t('time.' + unit + 'Ago', { n: Math.abs(amount) });
  }
  function localeFetch(url, options) {
    options = Object.assign({}, options || {});
    var headers = new Headers(options.headers || {}); headers.set('Accept-Language', locale); options.headers = headers;
    return global.fetch(url, options);
  }
  global.IOSBKI18n = { register: register, t: t, has: has, message: message, tree: tree, apply: apply, getLocale: function () { return locale; }, setLocale: setLocale, formatDate: formatDate, formatRelative: formatRelative, setTimezone: setTimezone, getTimezone: function () { return timezone; }, fetch: localeFetch, readStorage: readStorage, writeStorage: writeStorage };
  persist();
})(window);
