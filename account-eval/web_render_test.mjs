import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const source = readFileSync(new URL('./web/app.js', import.meta.url), 'utf8');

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
  const context = vm.createContext({
    state, $, labels: { completed: '完成' }, reasoningLabels: { max: '最高' },
    previewPolicy: '<meta content="sandbox-preview-policy">',
    platformTone: () => 'other', outputUsage: () => '输出 1 tokens',
    api: async () => result, guard: (fn) => fn, download: () => {},
    el: (tag, attrs = {}, text = '') => {
      const node = new Node(tag, text);
      for (const [name, value] of Object.entries(attrs)) node.setAttribute(name, value);
      return node;
    },
  });
  const start = source.indexOf('function outputUsage(');
  const end = source.indexOf('function fillCatalogFilters(');
  assert.ok(start >= 0 && end > start);
  vm.runInContext(source.slice(start, end), context);

  await context.renderResults();
  const find = (node, predicate) => node.children.find(predicate) || node.children.map((child) => find(child, predicate)).find(Boolean);
  const firstFrame = find($('#results'), (node) => node.tagName === 'IFRAME');
  assert.ok(firstFrame);
  assert.equal(firstFrame.connectedWhenLoaded, true);

  const toggle = find($('#results'), (node) => node.tagName === 'BUTTON');
  toggle.onclick();
  toggle.onclick();
  const refreshedFrame = find($('#results'), (node) => node.tagName === 'IFRAME');
  assert.ok(refreshedFrame);
  assert.equal(refreshedFrame.connectedWhenLoaded, true);
});
