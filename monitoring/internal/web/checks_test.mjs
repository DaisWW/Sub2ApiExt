import assert from 'node:assert/strict';
import test from 'node:test';
import { ChecksPanel } from './assets/js/checks.js';

function setup(fetchChecks) {
  const nodes = new Map();
  const element = (id) => {
    if (!nodes.has(id)) {
      const events = new Map();
      nodes.set(id, {
        value: '', innerHTML: '', textContent: '', open: false,
        setAttribute(name, value) { this[name] = value; },
        addEventListener(type, listener) { events.set(type, listener); },
        trigger(type, target = this) { events.get(type)({ target }); },
        replaceChildren(...items) { this.children = items; this.innerHTML = ''; },
        showModal() { this.open = true; },
        close() { this.open = false; this.trigger('close'); }
      });
    }
    return nodes.get(id);
  };
  globalThis.Option = class { constructor(text, value) { Object.assign(this, { text, value }); } };
  globalThis.document = { querySelector: element, createElement: element };
  globalThis.fetch = async (url) => ({ ok: true, json: () => fetchChecks(url) });
  return { panel: new ChecksPanel(), element, list: element('#checkList') };
}

const at = '2026-12-30T00:00:00Z';
const fp = { status: 'completed', verdict: 'match', leader: 'Model <x>', probability: 0.8, used_outputs: 3, samples: 3,
  ranking: [{ name: '<svg>', probability: 0.8 }] };
const html = { name: '风车 <svg>', format: 'html', status: 'completed', preview_id: 61 };
const accounts = [
  { account_id: 1, name: 'A <test>', model: 'model-1', fingerprints: [fp], questions: [html] },
  { account_id: 2, name: 'B', model: 'model-2', fingerprints: [fp, { ...fp, verdict: 'mismatch' }] },
  { account_id: 3, name: 'C', skipped: '已停用' },
  { account_id: 4, name: 'D', model: 'model-1', questions: [{ ...html, status: 'failed', preview_id: 0 }] }
];
const group = { group_id: 9, name: '<group>', enabled: true, start: '08:00', end: '22:00',
  interval_minutes: 60, rounds: [{ at, accounts }] };
const selectRow = (action, index = '0') => ({
  dataset: { action, index },
  closest: () => ({ dataset: { group: '9', account: '1' } })
});

test('checks display group totals, multi-round results and per-account status filters', async () => {
  const { panel, element, list } = setup(() => ({ groups: [group] }));
  await panel.load();
  assert.match(list.innerHTML, /08:00–22:00 · 每 60 分钟/);
  assert.match(list.innerHTML, /指纹匹配 1\/2/);
  assert.match(list.innerHTML, /题目完成 1\/2/);
  assert.match(list.innerHTML, /1\/2 轮匹配/);
  assert.match(list.innerHTML, /80.00%/);
  assert.match(list.innerHTML, /已跳过 · 已停用/);
  assert.doesNotMatch(list.innerHTML, /<group>|<test>|<x>|<iframe/);
  element('#checkStatus').value = 'review';
  element('#checkStatus').trigger('change');
  assert.match(list.innerHTML, /data-account="2"/);
  assert.doesNotMatch(list.innerHTML, /data-account="[134]"/);
  element('#checkModel').value = 'model-1';
  element('#checkModel').trigger('change');
  assert.match(list.innerHTML, /没有符合筛选条件/);
});

test('account details escape ranking names, preview is opt-in and removed on close', async () => {
  const { panel, element, list } = setup(() => ({ groups: [group] }));
  await panel.load();
  list.trigger('click', selectRow('detail'));
  const content = element('#checkContent');
  assert.match(content.innerHTML, /&lt;svg&gt;/);
  assert.match(content.innerHTML, /有效样本 3\/3/);
  assert.doesNotMatch(content.innerHTML, /<iframe/);
  content.onclick({ target: selectRow('preview') });
  assert.equal(content.children[1].src, '/api/v1/monitor/checks/preview/61');
  assert.equal(content.children[1].sandbox, 'allow-scripts');
  element('#closeCheck').trigger('click');
  assert.equal(content.children.length, 0);
});

test('the most recent request wins and date history can switch to a previous round', async () => {
  const pending = [];
  const { panel, element, list } = setup((path) => new Promise((resolve) => pending.push({ path, resolve })));
  const latest = panel.load();
  element('#checkDate').value = '2026-12-30';
  const history = panel.load();
  await Promise.resolve();
  assert.equal(pending[1].path, '/api/v1/monitor/checks?date=2026-12-30');
  pending[1].resolve({ groups: [{ ...group, rounds: [{ at: '2026-12-30T01:00:00Z', accounts: [] }, ...group.rounds] }] });
  await history;
  pending[0].resolve({ groups: [] });
  await latest;
  assert.match(list.innerHTML, /本轮没有可检测的账户/);
  list.trigger('change', { ...selectRow(), value: at });
  assert.match(list.innerHTML, /data-account="1"/);
});

test('a completed HTML question without a preview requires review', async () => {
  const a = { ...accounts[0], questions: [{ ...html, preview_id: 0 }] };
  const {panel, element, list} = setup(() => ({groups: [{...group, rounds: [{at, accounts: [a]}]}]}));
  await panel.load();
  element('#checkStatus').value = 'review';
  element('#checkStatus').trigger('change');
  assert.match(list.innerHTML, /无预览/);
  assert.match(list.innerHTML, /待复核 1/);
});

test('background refresh avoids rebuilding an unchanged list and does not poll hidden pages', async () => {
  let count = 0;
  const { panel, list } = setup(() => { count++; return { groups: [group] }; });
  await panel.load();
  let redraws = 0;
  Object.defineProperty(list, 'innerHTML', {set() {redraws++;}});
  await panel.load({silent: true});
  assert.equal(redraws, 0);
  document.hidden = true;
  await panel.load({silent: true});
  assert.equal(count, 2);
});

test('mixed states keep per-check colors and totals independent of filters and manual review', async () => {
  const skipped = { status: 'skipped' };
  const mixed = [
    { account_id: 1, fingerprints: [{ ...fp, mark: 'fail' }], questions: [html] },
    { account_id: 2, fingerprints: [skipped], questions: [{ status: 'running' }] },
    { account_id: 3, fingerprints: [fp, skipped] },
    { account_id: 4, fingerprints: [skipped], questions: [skipped] },
    { account_id: 5, fingerprints: [{ status: 'failed' }], questions: [{ status: 'queued' }] }
  ];
  const { panel, element, list } = setup(() => ({ groups: [{ ...group, rounds: [{ at, accounts: mixed }] }] }));
  await panel.load();
  for (const [status, ids] of [['review', [1]], ['active', [2, 5]], ['failed', [3]], ['skipped', [4]]]) {
    element('#checkStatus').value = status;
    element('#checkStatus').trigger('change');
    assert.deepEqual([...list.innerHTML.matchAll(/data-account="(\d+)"/g)].map((m) => Number(m[1])), ids);
    assert.match(list.innerHTML, /已结束 3\/5/);
    assert.match(list.innerHTML, /指纹匹配 1\/5/);
    assert.match(list.innerHTML, /题目完成 1\/4/);
    if (status === 'review') {
      assert.match(list.innerHTML, /class="check-review">匹配/);
      assert.match(list.innerHTML, /class="check-complete">风车 &lt;svg&gt;<br><button/);
    }
  }
});

test('history uses the selected group and account and opens only the chosen round preview', async () => {
  const earlier = { ...accounts[0], model: '<old>', questions: [{ ...html, name: '旧题 <old>', preview_id: 55 }] };
  const requests = [];
  const { panel, element, list } = setup((path) => {
    requests.push(path);
    return { groups: [requests.length === 1 ? group : { ...group, rounds: [{ at, accounts: [earlier] }] }] };
  });
  await panel.load();
  list.trigger('click', selectRow('detail'));
  const content = element('#checkContent');
  let history;
  await content.onclick({ target: { dataset: { action: 'history' }, isConnected: true, replaceWith(node) { history = node; } } });
  assert.equal(requests[1], '/api/v1/monitor/checks?group_id=9&account_id=1');
  assert.match(history.innerHTML, /旧题 &lt;old&gt; · 已完成/);
  history.onclick({ target: { closest: () => ({ dataset: { index: '0' } }) } });
  assert.match(element('#checkTime').textContent, /<old>/);
  content.onclick({ target: selectRow('preview') });
  assert.equal(content.children[1].src, '/api/v1/monitor/checks/preview/55');
  assert.equal(content.children[1].referrerPolicy, 'no-referrer');
  assert.equal(content.onclick, null);
  await panel.load({ silent: true });
  assert.equal(requests.length, 2);
});

test('each HTML question opens its own sandboxed preview and returns to the same set', async () => {
  const questions = [html, { ...html, name: '钟表', preview_id: 88 }];
  const member = { ...accounts[0], questions };
  const { panel, list, element } = setup(() => ({ groups: [{ ...group, rounds: [{ at, accounts: [member] }] }] }));
  await panel.load();
  assert.match(list.innerHTML, /题目完成 2\/2/);
  assert.match(list.innerHTML, /已完成 2\/2 题/);
  list.trigger('click', selectRow('detail'));
  const content = element('#checkContent');
  for (const [i, q] of questions.entries()) {
    assert.match(content.innerHTML, new RegExp(`data-action="preview" data-index="${i}"`));
    content.onclick({ target: selectRow('preview', String(i)) });
    const [back, frame] = content.children;
    assert.equal(frame.src, '/api/v1/monitor/checks/preview/' + q.preview_id);
    assert.equal(frame.sandbox, 'allow-scripts');
    assert.equal(frame.referrerPolicy, 'no-referrer');
    assert.ok(frame.title.includes(q.name));
    back.onclick();
    assert.match(content.innerHTML, /风车 &lt;svg&gt;/);
    assert.match(content.innerHTML, /钟表/);
  }
});

test('text and JSON publish only summary fields, with invalid or empty responses flagged for review', async () => {
  const text = { name: '摘要', format: 'text', status: 'completed', characters: 42, answer: 'private-answer', prompt: 'private-prompt' };
  const json = { ...text, name: '分类', format: 'json', json_valid: true };
  const members = [
    { account_id: 1, questions: [text, json] },
    { account_id: 2, questions: [{ ...text, characters: 0 }] },
    { account_id: 3, questions: [{ ...json, json_valid: false }] }
  ];
  const plan = { ...group, question_error: '<已删除>', rounds: [{ at, accounts: members }] };
  const { panel, list, element } = setup(() => ({ groups: [plan] }));
  await panel.load();
  assert.match(list.innerHTML, /&lt;已删除&gt;/);
  assert.match(list.innerHTML, /题目完成 4\/4/);
  assert.match(list.innerHTML, /待复核 2/);
  assert.doesNotMatch(list.innerHTML, /private-|data-action="preview"/);
  list.trigger('click', selectRow('detail'));
  const content = element('#checkContent');
  assert.match(content.innerHTML, /42 字符 · JSON 可解析/);
  assert.doesNotMatch(content.innerHTML, /private-|data-action="preview"/);
  element('#checkStatus').value = 'review';
  element('#checkStatus').trigger('change');
  assert.doesNotMatch(list.innerHTML, /data-account="1"/);
  assert.match(list.innerHTML, /无正文 · 0 字符/);
  assert.match(list.innerHTML, /42 字符 · JSON 无法解析/);
});
