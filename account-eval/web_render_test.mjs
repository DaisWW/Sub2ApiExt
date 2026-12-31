import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const source = readFileSync(new URL('./web/app.js', import.meta.url), 'utf8');
const preview = readFileSync(new URL('./web/preview.js', import.meta.url), 'utf8');

test('fingerprint defaults to three parallel requests and only adds optional tokenizer probes', () => {
  const html = readFileSync(new URL('./web/index.html', import.meta.url), 'utf8');
  assert.doesNotMatch(html + source, /fp-recheck/);
  const fields = { '#fp-mode': { checked: true }, '#fp-tier': { options: [], selectedOptions: [] }, '#fp-stream': { options: [{}, {}] } };
  for (const id of ['fp-strict', 'fp-tokenizer']) {
    const input = html.match(new RegExp(`<input id="${id}"[^>]*>`))[0];
    fields['#' + id] = { checked: /\bchecked\b/.test(input) };
  }
  fields['#fp-count'] = { value: html.match(/id="fp-count">.*?value="(\d)" selected/)[1] };
  fields['#fp-rounds'] = { value: html.match(/id="fp-rounds"[^>]+value="(\d+)"/)[1] };
  fields['#fp-parallel'] = { value: html.match(/id="fp-parallel">.*?selected>(\d)/)[1], options: [] };
  const $ = (id) => fields[id] ??= {};
  const context = vm.createContext({ $, selectedAccounts: () => [], savedSettings: {}, reasoningLabels: {}, state: { selected: new Set([1]) } });
  $('#test-questions').querySelectorAll = () => [];
  vm.runInContext(readFileSync(new URL('./web/methods.js', import.meta.url), 'utf8'), context);
  vm.runInContext(source.slice(source.indexOf('function fingerprintOptions('), source.indexOf('function isActiveRun(')), context);
  context.estimate();
  const options = context.fingerprintOptions();
  assert.deepEqual([options.count, options.parallel, options.rounds, options.strict, options.tokenizer], [3, 3, 1, false, false]);
  assert.ok(!('recheck' in options));
  assert.match($('#run-estimate').textContent, /= 3 次请求$/);
  $('#fp-tokenizer').checked = true;
  context.estimate();
  assert.match($('#run-estimate').textContent, /最多 25 次$/);
});

test('fingerprint review counts repeated high-confidence mismatches only for the same account, model and library', () => {
  const context = vm.createContext({});
  vm.runInContext(source.slice(source.indexOf('function fingerprintReview('), source.indexOf('function renderFingerprint(')), context);
  const first = { account_id: 1, model: 'expected', status: 'completed', fingerprint: { build: 'today', sdk: 'v1', verdict: 'low', leader: 'other' } };
  const second = { ...first, fingerprint: { ...first.fingerprint, verdict: 'mismatch' } };
  const rows = [first, second, { ...second, model: 'different' }, { ...second, account_id: 2 },
    { ...second, fingerprint: { ...second.fingerprint, build: 'old' } }, { ...second, status: 'interrupted' }];
  assert.doesNotMatch(context.fingerprintReview(rows, first).text, /重点复核/);
  assert.match(context.fingerprintReview([...rows, { ...second }], first).text, /3 轮中有 2 轮.*other/);
  const matches = { ...first, fingerprint: { ...first.fingerprint, verdict: 'match' } };
  assert.ok(context.fingerprintReview([first, matches, { ...matches }], first).match);
});

test('HTML preview is loaded after its result card is attached', async () => {
  class Node {
    constructor(tag, text = '') {
      this.tagName = tag.toUpperCase();
      this.textContent = text;
      this.children = [];
      this.dataset = {};
      this.parent = null;
      this.connected = false;
      this.attributes = {};
    }
    get isConnected() { return this.connected || !!this.parent?.isConnected; }
    setAttribute(name, value) { this.attributes[name] = value; }
    append(...children) {
      for (const child of children) {
        child.parent = this;
        this.children.push(child);
      }
    }
    replaceChildren(...children) {
      for (const child of this.children) child.parent = null;
      this.children = [];
      this.append(...children);
    }
    set srcdoc(value) {
      this._srcdoc = value;
      this.connectedWhenLoaded = this.isConnected;
    }
    get srcdoc() { return this._srcdoc; }
  }

  const nodes = new Map();
  const $ = (selector) => {
    if (!nodes.has(selector)) nodes.set(selector, new Node(selector.slice(1)));
    return nodes.get(selector);
  };
  $('#results').connected = true;
  $('#question-filter').value = '0';
  $('#result-filter').value = '';
  const run = {
    id: 'run-1', status: 'completed', accounts: [{ id: 7, name: '绘图账号', platform: 'openai' }],
    settings: { models: { openai: 'fixture-model' }, reasoning: 'max', fingerprint: false },
    suite: { questions: [{ name: '图片预览', format: 'html' }] },
  };
  const summary = { id: 'result-1', account_id: 7, question: 0, status: 'completed', mark: '' };
  const result = { ...summary, answer: '<html>source</html>', html: '<html><body>preview</body></html>', model: 'fixture-model' };
  const state = {
    detail: { run, results: [summary] }, detailView: 'compose', tab: 'compose',
    selectedRuns: { compose: run.id }, resultLimit: 24, cache: new Map(),
  };
  const observers = new Map();
  const context = vm.createContext({
    state, $, labels: { completed: '完成' }, reasoningLabels: { max: '最高' },
    ResizeObserver: class {
      constructor(callback) { this.notify = callback; }
      observe(target) { this.target = target; observers.set(target, this); }
      disconnect() { observers.delete(this.target); }
    },
    platformTone: () => 'other',
    api: async () => result, guard: (fn) => fn, download: () => {},
    el: (tag, attrs = {}, text = '') => {
      const node = new Node(tag, text);
      for (const [name, value] of Object.entries(attrs)) node.setAttribute(name, value);
      return node;
    },
  });
  const start = source.indexOf('const previewPolicy =');
  const end = source.indexOf('function fillCatalogFilters(');
  assert.ok(start >= 0 && end > start);
  vm.runInContext(preview + source.slice(start, end), context);

  await context.renderResults();
  const find = (node, predicate) => node.children.find(predicate) || node.children.map((child) => find(child, predicate)).find(Boolean);
  const firstFrame = find($('#results'), (node) => node.tagName === 'IFRAME');
  assert.ok(firstFrame);
  assert.equal(firstFrame.srcdoc, undefined);
  const observer = observers.get(firstFrame);
  observer.notify([{ target: firstFrame, contentRect: { width: 0, height: 0 } }]);
  assert.equal(firstFrame.srcdoc, undefined);
  observer.notify([{ target: firstFrame, contentRect: { width: 600, height: 349 } }]);
  assert.equal(observers.size, 0);
  assert.equal(firstFrame.connectedWhenLoaded, true);
  assert.equal(firstFrame.attributes.sandbox, 'allow-scripts');
  assert.equal(firstFrame.attributes.referrerpolicy, 'no-referrer');
  assert.ok(firstFrame.srcdoc.startsWith('<meta http-equiv="Content-Security-Policy"'));
  assert.ok(firstFrame.srcdoc.endsWith(result.html));
  assert.match(firstFrame.srcdoc, /<style>[^<]*opacity: 0[^<]*<\/style><script>/);

  const toggle = find($('#results'), (node) => node.tagName === 'BUTTON');
  toggle.onclick();
  assert.equal(find($('#results'), (node) => node.tagName === 'PRE').textContent, result.answer);
  toggle.onclick();
  const refreshedFrame = find($('#results'), (node) => node.tagName === 'IFRAME');
  assert.ok(refreshedFrame);
  assert.equal(refreshedFrame.srcdoc, undefined);
  observers.get(refreshedFrame).notify([{ target: refreshedFrame, contentRect: { width: 600, height: 349 } }]);
  assert.equal(refreshedFrame.connectedWhenLoaded, true);
  assert.equal(refreshedFrame.srcdoc, firstFrame.srcdoc);
});

function previewFrame(document) {
  const prefix = source.slice(source.indexOf('const previewPolicy ='), source.indexOf('function download('));
  const head = vm.runInNewContext(preview + prefix + 'previewHead');
  const events = {}, steps = [];
  document.currentScript = { previousElementSibling: { remove: () => steps.push('visible') } };
  const frame = {
    innerWidth: 500, innerHeight: 350, document, Event,
    addEventListener: (type, handler) => { events[type] = handler; },
    dispatchEvent: (event) => steps.push(event.type),
    requestAnimationFrame: (handler) => { events.paint = handler; },
    ResizeObserver: class {
      constructor(handler) { events.layout = handler; }
      observe(element) { observed.add(element); }
    },
  };
  const observed = new Set();
  frame.window = frame;
  vm.runInNewContext(head.match(/<script>([\s\S]*?)<\/script>/)[1], frame);
  return { events, frame, observed, steps };
}

test('preview repairs an invalid SVG viewport before revealing it and releases plain HTML', () => {
  for (const invalid of [true, false]) {
    const { events, steps } = previewFrame({ querySelector: () => invalid, querySelectorAll: () => [] });
    events.load();
    assert.deepEqual(steps, []);
    events.paint();
    assert.deepEqual(steps, invalid ? ['resize', 'visible'] : ['visible']);
  }
});

test('sandbox fits changing artwork and controls without shrinking ordinary pages', () => {
  const style = {}, root = { scrollWidth: 1000, scrollHeight: 600 };
  const artwork = [], scene = { getBoundingClientRect: () => bounds };
  const icon = { getBoundingClientRect: () => ({ left: -9999, top: 0, right: -9983, bottom: 16, width: 16, height: 16 }) };
  let bounds = { left: 0, top: 0, right: 1000, bottom: 600, width: 1000, height: 600 };
  const { frame, events, observed } = previewFrame({
    documentElement: root, createElement: () => style, head: { append() {} },
    querySelector: () => null, querySelectorAll: () => artwork,
  });
  events.load();
  artwork.push(scene, icon);
  events.paint();
  events.layout();
  assert.match(style.textContent, /translate\(0px, 25px\) scale\(0\.5\)/);
  assert.ok(observed.has(scene));
  root.scrollHeight = 875;
  events.layout();
  assert.match(style.textContent, /translate\(50px, 0px\) scale\(0\.4\)/);
  root.scrollWidth = 750;
  root.scrollHeight = 475;
  bounds = { left: -250, top: -125, right: 750, bottom: 475, width: 1000, height: 600 };
  events.resize();
  assert.match(style.textContent, /translate\(125px, 87\.5px\) scale\(0\.5\)/);
  frame.innerWidth = 1200;
  frame.innerHeight = 800;
  bounds = { left: 100, top: 100, right: 1100, bottom: 700, width: 1000, height: 600 };
  events.resize();
  assert.equal(style.textContent, '');
  root.scrollHeight = 3500;
  bounds = { left: 0, top: 790, right: 20, bottom: 810, width: 20, height: 20 };
  events.layout();
  assert.equal(style.textContent, '');
});

test('account list renders status separately and keeps selections across filters', () => {
  const nodes = new Map();
  const el = (tag, attrs = {}, text = '') => ({
    ...attrs, tag, text, value: '', children: [], append(...items) { this.children.push(...items); },
    replaceChildren() { this.children = []; }, querySelectorAll() { return []; }
  });
  const $ = (id) => {
    if (!nodes.has(id)) nodes.set(id, el('field'));
    return nodes.get(id);
  };
  const account = { platform: 'openai', status: 'active', type: 'api_key', schedulable: true };
  const state = { selected: new Set([2]), accounts: [
    { ...account, id: 1, name: 'A' }, { ...account, id: 2, name: 'B', status: 'error' }
  ] };
  const context = vm.createContext({ $, el, state });
  vm.runInContext(source.slice(source.indexOf('const platformLabels'), source.indexOf('let savedSettings')) +
    source.slice(source.indexOf('function accountType('), source.indexOf('function selectionChanged(')) +
    source.slice(source.indexOf('function selectedAccounts('), source.indexOf('function modelOptions(')), context);
  context.renderAccounts();
  const list = $('#accounts');
  assert.equal(list.children[0]['data-platform'], 'openai');
  assert.equal(list.children[0].children.at(-1).text, '正常');
  assert.equal(list.children[1].children.at(-1).text, '错误');
  $('#status-filter').value = 'active';
  context.renderAccounts();
  assert.equal(list.children.length, 1);
  assert.match($('#selection-count').textContent, /筛选外还有 1/);
  $('#selected-only').ariaPressed = 'true';
  context.renderAccounts();
  assert.equal(list.children[0].children[1].text, 'B');
  assert.equal(list.children[0].children[0].checked, true);
});

test('cross-question review separates failed requests, fingerprint warnings and wrong primary answers', () => {
  const context = vm.createContext({});
  vm.runInContext(source.slice(source.indexOf('function executionState('), source.indexOf('async function showAcrossQuestions(')), context);
  const { executionState, attentionReason } = context;
  const wrong = { status: 'completed', correct: false };
  assert.equal(executionState(wrong), 'completed');
  assert.equal(executionState({ status: 'waiting_retry' }), 'queued');
  assert.equal(attentionReason({ status: 'waiting_retry' }), '');
  assert.equal(attentionReason({ status: 'interrupted' }), '失败或中断');
  assert.equal(attentionReason(wrong, {}), '主测答错');
  for (const trial of ['low', '2', '3']) assert.equal(attentionReason(wrong, { trial }), '');
  assert.equal(attentionReason({ ...wrong, mark: 'review' }, { trial: 'low' }), '人工标记');
  assert.equal(attentionReason({ status: 'completed', fingerprint: { verdict: 'match' } }), '');
  assert.equal(attentionReason({ status: 'completed', fingerprint: { verdict: 'low' } }), '指纹待核');
});

test('reopening a run requests one report and recovers a deleted selection from the list', async () => {
  const fields = {}, requests = [];
  const $ = (id) => fields[id] ??= { replaceChildren() {}, append() {}, dataset: {} };
  const run = { id: 'current', status: 'completed', settings: {}, suite: { questions: [] } };
  const state = { tab: 'compose', runs: [run], selectedRuns: { history: run.id, compose: '' }, cache: new Map() };
  const context = vm.createContext({ state, $, window: { scrollTo() {} }, document: { querySelectorAll: () => [] },
    renderRunList() {}, updateRunSelection() {}, renderDetail() {}, labels: {}, notice: assert.fail,
    api: async (path) => {
      requests.push(path);
      if (path.startsWith('runs/')) {
        assert.equal(path, 'runs/current');
        return { run };
      }
      return [run];
    }
  });
  const part = (from, to) => source.slice(source.indexOf(from), source.indexOf(to));
  vm.runInContext(part('function tab(', 'function fillSuites(') +
    part('function isActiveRun(', 'function updateRunSelection(') +
    part('async function selectRun(', 'function updateRetryAction('), context);
  for (const selected of [run.id, 'deleted']) {
    state.selectedRuns.history = selected;
    requests.length = 0;
    await context.tab('history');
    assert.deepEqual(requests, ['runs?summary=1', 'runs/current']);
    assert.equal(state.selectedRuns.history, run.id);
  }
  requests.length = 0;
  await context.refreshRuns(true);
  assert.deepEqual(requests, ['runs?active=1&summary=1']);
});

test('a pending library save blocks duplicate saves and always releases the editor', async () => {
  const fields = {}, $ = (id) => fields[id] ??= {};
  let release, writes = 0;
  const context = vm.createContext({ $, state: { suite: { questions: [] } }, fillSuites() {}, renderQuestions() {}, dirty() {},
    notice() {}, guard: (fn) => fn, api: async (_path, options) => {
      if (!options) return [];
      writes++;
      return new Promise((resolve) => { release = resolve; });
    }
  });
  const part = (from, to) => source.slice(source.indexOf(from), source.indexOf(to));
  vm.runInContext(part('async function saveSuite(', 'function accountType(') +
    part("$('#import-kind').onchange", "$('#test-questions').oninput"), context);
  const pending = $('#save-suite').onclick();
  $('#save-suite').onclick();
  assert.equal(writes, 1);
  assert.equal($('#library').inert, true);
  release({ id: 'saved', questions: [] });
  await pending;
  assert.equal($('#library').inert, false);
  context.api = async () => { throw new Error('failed'); };
  await assert.rejects($('#save-suite').onclick(), /failed/);
  assert.equal($('#library').inert, false);
});
