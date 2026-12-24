'use strict';
document.documentElement.classList.toggle('iframe-embedded', window.self !== window.top);
const $ = (s) => document.querySelector(s);
const el = (tag, attrs = {}, text = '') => { const n = document.createElement(tag); for (const [k, v] of Object.entries(attrs)) { if (k === 'class') n.className = v; else n.setAttribute(k, v); } if (text) n.textContent = text; return n; };

let noticeTimer;
function notice(message, error = false) { $('#notice').textContent = message; $('#notice').className = error ? 'error' : ''; $('#notice').hidden = false; clearTimeout(noticeTimer); noticeTimer = setTimeout(() => { $('#notice').hidden = true; }, error ? 15000 : 5000); }
function setAccess(allowed) {
  $('#login').hidden = allowed;
  $('#workbench').hidden = !allowed;
}
async function api(path, options = {}) {
  const token = localStorage.getItem('auth_token') || '';
  const response = await fetch(`api/${path}`, { ...options, headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}`, ...options.headers }, cache: 'no-store' });
  const body = await response.json().catch(() => ({}));
  if (!response.ok) {
    if (response.status === 401 || response.status === 403) {
      setAccess(false);
      document.dispatchEvent(new Event('accessdenied'));
    }
    throw Object.assign(new Error(body.error || `请求失败 (${response.status})`), {status: response.status});
  }
  return body;
}
function guard(fn) {
  return async (...args) => {
    try {
      await fn(...args);
    } catch (error) {
      if ($('#workbench').hidden) $('#login').hidden = false;
      notice(error.message, true);
    }
  };
}
