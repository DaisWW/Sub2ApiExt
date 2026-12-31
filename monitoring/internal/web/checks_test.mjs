import assert from 'node:assert/strict';
import test from 'node:test';
import { ChecksPanel } from './assets/js/checks.js';

function setup(fetchChecks) {
  const nodes = new Map();
  const events = new Map();
  const element = (id) => {
    if (!nodes.has(id)) {
      const events = new Map();
      nodes.set(id, {
        value: '', innerHTML: '', textContent: '', open: false,
        querySelectorAll() { return []; },
        setAttribute(name, value) { this[name] = value; },
        addEventListener(type, listener) { events.set(type, listener); },
        trigger(type, target = this) { return events.get(type)({ target }); },
        replaceChildren(...items) {
          for (const item of this.children || []) item.isConnected = false;
          for (const item of items) item.isConnected = true;
          this.children = items;
          this.innerHTML = '';
        },
        showModal() { this.open = true; },
        close() { this.open = false; this.trigger('close'); }
      });
    }
    return nodes.get(id);
  };
  globalThis.Option = class { constructor(text, value) { Object.assign(this, { text, value }); } };
  globalThis.IntersectionObserver = class {
    constructor(callback) { this.callback = callback; }
    observe(node) { node.notify = (isIntersecting) => this.callback([{ target: node, isIntersecting }]); }
    disconnect() {}
    takeRecords() { return []; }
  };
  globalThis.document = { querySelector: element, createElement: (tag) => element(Symbol(tag)),
    querySelectorAll() { return []; }, addEventListener(type, listener) { events.set(type, listener); } };
  globalThis.fetch = async (url) => ({ ok: true, json: () => fetchChecks(url) });
  return { panel: new ChecksPanel(), element, list: element('#checkList'), events };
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
const clickHistory = (history, row, action, index) => history.onclick({
  target: { dataset: { action, index }, closest: () => ({ dataset: { index: row } }) }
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

test('model differences are red even at low confidence, without changing review or failure counts', async () => {
  const low = { ...fp, verdict: 'low', leader: 'first', probability: 0.6361, target_model: 'target', target_probability: 0.2813 };
  const members = [
    low,
    { ...low, target_model: 'first', target_probability: 0.6361 },
    { ...low, verdict: 'mismatch', probability: 0.99, target_probability: 0 },
    { ...low, verdict: 'unknown', target_model: undefined, target_probability: undefined, ranking: [{ name: 'target', probability: 0.1 }] },
    { ...low, target_model: undefined, target_probability: undefined, ranking: [{ name: 'target', probability: 0.2813 }] },
    { ...low, target_model: undefined, target_probability: undefined },
    { status: 'completed', verdict: 'low', leader: 'target', probability: 0.6 }
  ].map((f, i) => ({ account_id: i + 1, model: 'target', fingerprints: [f] }));
  const { panel, list, element } = setup(() => ({ groups: [{ ...group, rounds: [{ at, accounts: members }] }] }));
  await panel.load();
  element('#checkStatus').value = 'review';
  element('#checkStatus').trigger('change');
  assert.match(list.innerHTML, /待复核 7/);
  assert.doesNotMatch(list.innerHTML, /失败 1|check-failed/);
  const [, mismatch, alias, high, unknown, legacy, missing, same] = list.innerHTML.split('<li data-account=');
  for (const card of [mismatch, legacy]) {
    assert.match(card, /目标模型.*target<\/span><b>28\.13%/);
    assert.match(card, /第一候选.*check-mismatch.*first<\/span><b>63\.61%/);
    assert.match(card, /check-mismatch">型号不同 · 低置信度/);
  }
  assert.match(alias, /目标模型.*check-review.*first<\/span><b>63\.61%/);
  assert.match(alias, /check-review">低置信度/);
  assert.doesNotMatch(alias, /第一候选|型号不同/);
  assert.match(high, /目标模型.*<b>0\.00%/);
  assert.match(high, /check-mismatch">型号不同<\/dd>/);
  assert.match(unknown, /目标模型.*<b>—/);
  assert.match(unknown, /check-review">库内未收录/);
  assert.match(missing, /目标模型.*<b>—/);
  assert.doesNotMatch(missing, /型号不同/);
  assert.match(same, /目标模型.*check-review.*target<\/span><b>60\.00%/);
  assert.doesNotMatch(same, /第一候选|型号不同/);
});

test('history cards and round details use each fingerprint target', async () => {
  const other = { ...fp, verdict: 'low', target_model: '<alias>', target_probability: 0.2813, probability: 0.6361 };
  const account = { ...accounts[0], fingerprints: [fp, other] };
  const { panel, list, element } = setup(() => ({ groups: [{ ...group, rounds: [
    { at, accounts: [account] }, { at, accounts: [{ ...account, fingerprints: [other] }] }
  ] }] }));
  await panel.load();
  assert.match(list.innerHTML, /check-mismatch">1\/2 轮匹配 · 1 轮型号不同/);
  await list.trigger('click', selectRow('history'));
  const content = element('#checkContent');
  const [history] = content.children;
  clickHistory(history, '0', 'detail');
  for (const source of [history.innerHTML, content.innerHTML]) {
    assert.match(source, /目标模型.*&lt;alias&gt;.*28\.13%/);
    assert.match(source, /第一候选.*Model &lt;x&gt;.*63\.61%/);
    assert.match(source, /check-mismatch">型号不同 · 低置信度/);
    assert.doesNotMatch(source, /<alias>|<x>/);
  }
});

test('only visible thumbnails run and use the same isolated preview as the full view', async () => {
  const { panel, list, events } = setup(() => ({ groups: [group] }));
  let frame;
  const thumb = {
    dataset: { preview: '61' },
    querySelector: () => frame,
    prepend(node) { frame = node; frame.remove = () => { frame = null; }; }
  };
  list.querySelectorAll = () => [thumb];
  document.querySelectorAll = () => frame ? [frame] : [];
  await panel.load();
  assert.equal(frame, undefined);
  assert.deepEqual([...list.innerHTML.matchAll(/data-preview="(\d+)"/g)].map((m) => m[1]), ['61']);
  thumb.notify(true);
  assert.equal(frame.src, '/api/v1/monitor/checks/preview/61');
  assert.equal(frame.sandbox, 'allow-scripts');
  assert.equal(frame.referrerPolicy, 'no-referrer');
  assert.equal(frame.inert, true);
  assert.equal(frame.tabIndex, -1);
  const first = frame;
  thumb.notify(true);
  assert.equal(frame, first);
  thumb.notify(false);
  assert.equal(frame, null);
  thumb.notify(true);
  document.hidden = true;
  events.get('visibilitychange')();
  assert.equal(frame, null);
});

test('account details escape ranking names, full preview is opt-in and removed on close', async () => {
  const { panel, element, list } = setup(() => ({ groups: [group] }));
  await panel.load();
  list.trigger('click', selectRow('detail'));
  const content = element('#checkContent');
  assert.match(content.innerHTML, /&lt;svg&gt;/);
  assert.match(content.innerHTML, /有效样本 3\/3/);
  assert.doesNotMatch(content.innerHTML, /<iframe/);
  content.onclick({ target: selectRow('preview') });
  assert.equal(content.children[0].src, '/api/v1/monitor/checks/preview/61');
  assert.equal(content.children[0].sandbox, 'allow-scripts');
  element('#closeCheck').onclick();
  assert.match(content.innerHTML, /有效样本 3\/3/);
  element('#closeCheck').onclick();
  assert.equal(content.children.length, 0);
  list.trigger('click', selectRow('preview'));
  element('#closeCheck').onclick();
  assert.equal(element('#checkDialog').open, false);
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
      assert.match(list.innerHTML, /class="check-question check-complete">风车 &lt;svg&gt;<br><div class="check-thumb"/);
    }
  }
});

test('history uses the selected group and account and opens only the chosen round preview', async () => {
  const earlier = { ...accounts[0], model: '<old>', questions: [{ ...html, name: '旧题 <old>', preview_id: 55 }] };
  const requests = [];
  const { panel, element, list } = setup((path) => {
    requests.push(path);
    return { groups: [requests.length === 1 ? group : { ...group, rounds: [
      { at, accounts: [accounts[0]] }, { at, manual: true, accounts: [earlier] }
    ] }] };
  });
  await panel.load();
  list.trigger('click', selectRow('detail'));
  const content = element('#checkContent');
  await content.onclick({ target: selectRow('history') });
  const [history] = content.children;
  assert.equal(requests[1], '/api/v1/monitor/checks?group_id=9&account_id=1');
  assert.doesNotMatch(history.innerHTML, /<caption>|<old>|<svg>/);
  assert.match(history.innerHTML, /<ul class="check-results" aria-label="账户检测历史">/);
  assert.match(history.innerHTML, /08:00 · 手动<\/strong>/);
  assert.match(history.innerHTML, /<dt>请求模型<\/dt><dd>&lt;old&gt;<\/dd>/);
  assert.match(history.innerHTML, /旧题 &lt;old&gt;<br><div class="check-thumb" data-preview="55">/);
  assert.match(history.innerHTML, /data-action="detail"/);
  content.scrollTop = 120;
  for (const args of [['preview', '0'], []]) {
    clickHistory(history, '1', ...args);
    assert.equal(content.children.length, 1);
    const [frame] = content.children;
    assert.equal(frame.src, '/api/v1/monitor/checks/preview/55');
    assert.equal(frame.sandbox, 'allow-scripts');
    assert.equal(frame.referrerPolicy, 'no-referrer');
    assert.equal(content.onclick, null);
    content.scrollTop = 0;
    element('#closeCheck').onclick();
    assert.equal(element('#checkDialog').open, true);
    assert.equal(content.children[0], history);
    assert.equal(content.scrollTop, 120);
    assert.match(element('#checkTime').textContent, /最近 2 次/);
  }
  clickHistory(history, '1', 'detail');
  assert.match(element('#checkTime').textContent, /<old>/);
  assert.match(content.innerHTML, /旧题 &lt;old&gt;/);
  content.onclick({ target: selectRow('preview') });
  assert.equal(content.children[0].src, '/api/v1/monitor/checks/preview/55');
  let prevented = false;
  element('#checkDialog').oncancel({ preventDefault() { prevented = true; } });
  assert.equal(prevented, true);
  assert.equal(content.children[0], history);
  assert.equal(element('#checkDialog').oncancel, null);
  await panel.load({ silent: true });
  assert.equal(requests.length, 2);
  element('#closeCheck').onclick();
  assert.equal(element('#checkDialog').open, false);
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
    const [frame] = content.children;
    assert.equal(frame.src, '/api/v1/monitor/checks/preview/' + q.preview_id);
    assert.equal(frame.sandbox, 'allow-scripts');
    assert.equal(frame.referrerPolicy, 'no-referrer');
    assert.ok(frame.title.includes(q.name));
    element('#closeCheck').onclick();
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

const firstAttempt = { at: '2026-12-30T00:01:15Z', status: 'failed', reason: '连接超时 <x>', duration_ms: 250 };
const waiting = { status: 'waiting_retry', attempts: [firstAttempt], next_retry_at: '2026-12-30T00:02:20Z', duration_ms: 250 };

test('waiting and retrying checks stay active and previous results stay separate from this round', async () => {
  const member = {
    account_id: 1, fingerprints: [waiting], questions: [{ ...waiting, name: '检查', status: 'running' }],
    previous: { ...accounts[0], at: '2026-12-29T23:00:00Z' }
  };
  const { panel, list, element } = setup(() => ({ groups: [{ ...group, rounds: [{ at, accounts: [member] }] }] }));
  await panel.load();
  element('#checkStatus').value = 'active';
  element('#checkStatus').trigger('change');
  assert.match(list.innerHTML, /已结束 0\/1/);
  assert.match(list.innerHTML, /指纹匹配 0\/1/);
  assert.match(list.innerHTML, /题目完成 0\/1/);
  assert.match(list.innerHTML, /等待重试 · .*08:02:20/);
  assert.match(list.innerHTML, /重试中/);
  assert.match(list.innerHTML, /上轮参考 · .*07:00 · model-1 · 匹配 · Model &lt;x&gt;/);
  assert.doesNotMatch(list.innerHTML, /失败 1|80.00%|data-action="preview"/);
  list.trigger('click', selectRow('detail'));
  const content = element('#checkContent');
  assert.match(content.innerHTML, /上轮参考/);
  assert.match(content.innerHTML, /08:01:15 · 请求失败 · .*连接超时 &lt;x&gt;/);
  assert.doesNotMatch(content.innerHTML, /<x>|data-action="preview"/);
  element('#closeCheck').onclick();
  element('#checkStatus').value = 'failed';
  element('#checkStatus').trigger('change');
  assert.match(list.innerHTML, /没有符合筛选条件/);
});

test('pending HTML shows the expired preview with its own time until the current result arrives', async () => {
  const previous = { ...accounts[0], at: '2026-12-29T23:00:00Z' };
  const pending = { name: html.name, format: 'html', status: 'queued' };
  const member = { ...accounts[0], previous, questions: [pending] };
  const { panel, list, element } = setup(() => ({ groups: [{ ...group, rounds: [{ at, accounts: [member] }] }] }));
  for (const [status, label] of [['queued', '排队中'], ['running', '执行中'], ['waiting_retry', '等待重试']]) {
    pending.status = status;
    await panel.load({ silent: true });
    assert.ok(list.innerHTML.includes(label));
    assert.match(list.innerHTML, /已结束 0\/1/);
    assert.match(list.innerHTML, /题目完成 0\/1/);
    assert.match(list.innerHTML, /data-preview="61"/);
    assert.match(list.innerHTML, /上轮 .*07:00 · 已过期/);
    assert.doesNotMatch(list.innerHTML, /<svg>|<iframe/);
  }
  list.trigger('click', selectRow('previous-preview'));
  const frame = element('#checkContent').children[0];
  assert.equal(frame.src, '/api/v1/monitor/checks/preview/61');
  assert.equal(frame.sandbox, 'allow-scripts');
  assert.match(element('#checkTitle').textContent, /上轮预览 · 已过期/);
  assert.match(element('#checkTime').textContent, /07:00 · model-1/);
  element('#closeCheck').onclick();
  member.questions = [{ ...html, preview_id: 82 }];
  await panel.load({ silent: true });
  assert.match(list.innerHTML, /题目完成 1\/1/);
  assert.match(list.innerHTML, /data-preview="82"/);
  assert.doesNotMatch(list.innerHTML, /已过期|data-preview="61"/);
  list.trigger('click', selectRow('preview'));
  assert.equal(element('#checkContent').children[0].src, '/api/v1/monitor/checks/preview/82');
  assert.doesNotMatch(element('#checkTitle').textContent, /已过期/);
  assert.match(element('#checkTime').textContent, /08:00/);
});

test('an expired preview follows the pending HTML question across reordering and never displaces a current preview', async () => {
  const pending = { name: html.name, format: 'html', status: 'running' };
  const other = { ...html, name: '钟表', preview_id: 88 };
  const previous = { at: '2026-12-29T23:00:00Z', model: 'model-1', questions: [other, html] };
  const member = { ...accounts[0], previous, questions: [pending, { name: '摘要', format: 'text', status: 'queued' }] };
  const { panel, list, element } = setup(() => ({ groups: [{ ...group, rounds: [{ at, accounts: [member] }] }] }));
  await panel.load();
  assert.match(list.innerHTML, /已完成 0\/2 题/);
  assert.match(list.innerHTML, /data-action="previous-preview" data-index="1"/);
  assert.match(list.innerHTML, /风车 &lt;svg&gt;/);
  assert.doesNotMatch(list.innerHTML, /data-preview="88"/);
  list.trigger('click', selectRow('previous-preview', '1'));
  assert.equal(element('#checkContent').children[0].src, '/api/v1/monitor/checks/preview/61');
  element('#closeCheck').onclick();
  member.questions.push({ ...other, preview_id: 92 });
  await panel.load();
  assert.match(list.innerHTML, /data-preview="92"/);
  assert.doesNotMatch(list.innerHTML, /已过期|data-preview="61"/);
  for (const change of [
    { model: 'model-2' }, { previous: undefined }, { previous: { ...previous, questions: [other] } },
    { previous: { ...previous, questions: [{ ...html, preview_id: 0 }] } },
    { previous: { ...previous, questions: [html, { ...html, preview_id: 91 }] } },
    { questions: [pending, { ...pending }] },
    { questions: [{ ...pending, format: 'text' }] }, { questions: [{ ...pending, status: 'failed' }] },
    { questions: [{ ...pending, status: 'completed' }] }
  ]) {
    Object.assign(member, { model: 'model-1', previous, questions: [pending] }, change);
    await panel.load();
    assert.doesNotMatch(list.innerHTML, /已过期|data-preview=/);
  }
});

test('history summarizes retries once and keeps individual attempts in the selected details', async () => {
  const last = { at: '2026-12-30T00:02:21Z', status: 'completed', duration_ms: 50 };
  const member = { ...accounts[0],
    fingerprints: [{ ...fp, attempts: [firstAttempt, last], duration_ms: 300 }],
    questions: [{ name: '题 <1>', status: 'failed', attempts: [firstAttempt, { ...last, status: 'interrupted' }], duration_ms: 300 }]
  };
  const requests = [];
  const { panel, list, element } = setup((path) => {
    requests.push(path);
    return { groups: [{ ...group, rounds: [{ at, accounts: [member] }] }] };
  });
  await panel.load();
  assert.match(list.innerHTML, /重试成功 · 匹配/);
  assert.match(list.innerHTML, /最终失败/);
  assert.match(list.innerHTML, /失败 1/);
  assert.match(list.innerHTML, /data-action="history">历史/);
  await list.trigger('click', selectRow('history'));
  assert.equal(requests[1], '/api/v1/monitor/checks?group_id=9&account_id=1');
  const [history] = element('#checkContent').children;
  assert.match(history.innerHTML, /<dt>累计耗时<\/dt>/);
  assert.match(history.innerHTML, />0\.6s<\/dd>/);
  assert.match(history.innerHTML, /重试成功 · 匹配/);
  assert.match(history.innerHTML, /check-failed">题 &lt;1&gt;<br>最终失败/);
  assert.doesNotMatch(history.innerHTML, /次尝试|连接超时|<details|<1>|<x>|data-action="preview"/);
  clickHistory(history, '0');
  const detail = element('#checkContent').innerHTML;
  assert.match(detail, /<details class="check-attempts">/);
  assert.match(detail, /2 次尝试 · 累计耗时 0\.3s/);
  assert.match(detail, /08:02:21 · 已中断 · 0\.05s/);
  assert.match(detail, /连接超时 &lt;x&gt;/);
  assert.doesNotMatch(detail, /<1>|<x>/);
});

test('history repeats the model and question per round and distinguishes ranking, waiting, review and skipped rounds', async () => {
  const account = { ...accounts[0], model: fp.leader };
  const rounds = [
    { ...account, fingerprints: [{ ...fp, attempts: [{ ...firstAttempt, status: 'completed' }] }] },
    { ...account, fingerprints: [{ status: 'completed' }], questions: [{ ...html, preview_id: 0 }] },
    { ...account, fingerprints: [waiting], questions: [{ ...html, status: 'running' }] },
    { ...account, fingerprints: [fp, fp], questions: [
      { name: '摘要', format: 'text', status: 'completed', characters: 42 }, html, { ...html, name: '钟表', preview_id: 88 }
    ] },
    { model: account.model, skipped: '停用 <x>' }
  ].map((a) => ({ at, accounts: [a] }));
  const { panel, list, element } = setup(() => ({ groups: [{ ...group, rounds }] }));
  await panel.load();
  await list.trigger('click', selectRow('history'));
  const content = element('#checkContent');
  const [history] = content.children;
  const source = history.innerHTML;
  assert.match(element('#checkTime').textContent, /最近 5 次/);
  assert.equal(source.match(/<li data-index=/g).length, 5);
  assert.equal(source.match(/<dt>(目标模型|请求模型)<\/dt>/g).length, 4);
  assert.equal(source.match(/>风车 &lt;svg&gt;</g).length, 4);
  assert.match(source, /check-score check-complete">.*Model &lt;x&gt;.*80\.00%/);
  assert.match(source, /check-complete">匹配<\/dd>/);
  assert.match(source, /目标模型.*<b>—<\/b><\/dd>\s*<dt>指纹识别<\/dt><dd class="check-review">仅排名/);
  assert.match(source, /check-review">风车 &lt;svg&gt;<br>无预览/);
  assert.match(source, /check-active">等待重试/);
  assert.match(source, /check-active">风车 &lt;svg&gt;<br>执行中/);
  assert.match(source, /2\/2 轮匹配/);
  assert.match(source, /已完成 3\/3 题/);
  assert.match(source, /已跳过 · 停用 &lt;x&gt;/);
  assert.doesNotMatch(source, /<caption|次尝试|<x>|<svg>|<iframe/);
  assert.deepEqual([...source.matchAll(/data-action="preview" data-index="(\d+)">([^<]+)/g)].map((m) => m.slice(1)),
    [['1', '风车 &lt;svg&gt;'], ['2', '钟表']]);
  assert.deepEqual([...source.matchAll(/data-preview="(\d+)"/g)].map((m) => m[1]), ['61', '61']);
  for (const [index, id] of [['1', 61], ['2', 88]]) {
    clickHistory(history, '3', 'preview', index);
    const [frame] = content.children;
    assert.equal(frame.src, '/api/v1/monitor/checks/preview/' + id);
    element('#closeCheck').onclick();
    assert.equal(content.children[0], history);
  }
  clickHistory(history, '3');
  assert.match(content.innerHTML, /摘要/);
  assert.match(content.innerHTML, /钟表/);
});

test('account cards show the same confidence as history without extra requests', async () => {
  let calls = 0;
  const stats = {
    1: { rounds: 14, passed: 10, total: 14 },
    2: { rounds: 2, passed: 0, total: 2 },
    3: { rounds: 1, passed: 0, total: 0 }
  };
  const { panel, list, element } = setup(() => {
    calls++;
    if (calls === 1) return { groups: [{ ...group, rounds: [{ at, accounts: accounts.map((a) => ({ ...a, model: a.model || 'model-1' })) }],
      target_confidence_by_model: { 'model-1': { 1: stats[1], 3: stats[3] }, 'model-2': { 2: stats[2] } } }] };
    const rounds = Array.from({ length: 14 }, (_, i) => ({ at, accounts: [{ ...accounts[0],
      fingerprints: [{ ...fp, probability: i < 10 ? 0.8 : 0.75 }] }] }));
    return { groups: [{ ...group, rounds, target_confidence_by_model: { 'model-1': { 1: stats[1] } } }] };
  });
  await panel.load();
  assert.equal(calls, 1);
  const cards = list.innerHTML.split('<li data-account=').slice(1);
  assert.match(cards[0], /<\/dl>\s*<div class="check-confidence">/);
  assert.match(cards[0], /同模型 14 次/);
  assert.equal(cards[0].match(/class="check-confidence"/g).length, 1);
  assert.match(cards[1], /<strong>0\.00%<\/strong>/);
  assert.match(cards[2], /<strong>—<\/strong>/);
  assert.doesNotMatch(cards[3], /check-confidence/);
  await list.trigger('click', selectRow('history'));
  assert.equal(calls, 2);
  for (const source of [cards[0], element('#checkContent').children[0].innerHTML]) {
    assert.match(source, /目标模型置信度 &gt; 75% 的占比 <strong>71\.43%<\/strong>/);
    assert.match(source, />通过 10 次</);
    assert.match(source, />未通过 4 次</);
  }
});

test('history uses its own current summary, independently of the card and legacy calculation', async () => {
  const { panel, list, element } = setup((path) => ({
    groups: [{ ...group, rounds: [{ at, accounts: [accounts[0]] }],
      target_confidence_by_model: { 'model-1': { 1: { rounds: 1, passed: path.includes('account_id') ? 0 : 1, total: 1 } } } }]
  }));
  await panel.load();
  assert.match(list.innerHTML, /<strong>100\.00%<\/strong>/);
  await list.trigger('click', selectRow('history'));
  const history = element('#checkContent').children[0].innerHTML;
  assert.match(history, /<strong>0\.00%<\/strong>/);
  assert.match(history, /model-1 · 1 次检测/);
});

test('changing rounds switches the model summary while preserving the full account history', async () => {
  const older = '2026-12-29T23:00:00Z';
  const rounds = [
    { at, accounts: [{ ...accounts[0], model: 'new', fingerprints: [{ ...fp, probability: 0.5 }] }] },
    { at: older, accounts: [{ ...accounts[0], model: 'old' }] }
  ];
  const data = { ...group, rounds, target_confidence_by_model: {
    new: { 1: { rounds: 1, passed: 0, total: 1 } },
    old: { 1: { rounds: 1, passed: 1, total: 1 } }
  } };
  const { panel, list, element } = setup(() => ({ groups: [data] }));
  await panel.load();
  assert.match(list.innerHTML, /<strong>0\.00%<\/strong>/);
  list.trigger('change', { ...selectRow(), value: older });
  assert.match(list.innerHTML, /<strong>100\.00%<\/strong>/);
  await list.trigger('click', selectRow('history'));
  const history = element('#checkContent').children[0].innerHTML;
  assert.match(history, /<strong>100\.00%<\/strong>/);
  assert.match(history, /old · 1 次检测/);
  assert.equal(history.match(/<li data-index=/g).length, 2);
});

test('legacy account and first-candidate totals never appear as target scores', async () => {
  const mismatch = { ...fp, verdict: 'mismatch', probability: 0.99, target_model: 'model-1', target_probability: 0.01 };
  const rounds = [{ at, accounts: [{ ...accounts[0], fingerprints: [mismatch] }] }, { at, accounts: [
    { ...accounts[0], model: 'other', fingerprints: [{ ...fp, probability: 0.4 }] }
  ] }];
  const { panel, list, element } = setup(() => ({ groups: [{ ...group, rounds,
    confidence_by_model: { 'model-1': { 1: { rounds: 1, passed: 1, total: 1 } } },
    confidence_by_account: { 1: { rounds: 2, passed: 1, total: 2 } } }] }));
  await panel.load();
  assert.doesNotMatch(list.innerHTML, /check-confidence/);
  await list.trigger('click', selectRow('history'));
  const history = element('#checkContent').children[0].innerHTML;
  assert.match(history, /目标模型置信度 &gt; 75% 的占比 <strong>0\.00%<\/strong>/);
  assert.match(history, /model-1 · 1 次检测/);
  assert.match(history, /目标模型.*model-1<\/span><b>1\.00%/);
  assert.match(history, /第一候选.*<b>99\.00%/);
});

test('legacy history counts only valid target scores strictly above 75%', async () => {
  const other = { ...fp, verdict: 'mismatch', probability: 0.99 };
  const rounds = [
    { fingerprints: [{ ...fp, probability: 0.75 }, { ...fp, probability: 0.75001 }] },
    { fingerprints: [{ ...other, target_model: 'alias', target_probability: 0 }, { ...fp, probability: 1, attempts: [firstAttempt, firstAttempt] }] },
    { fingerprints: [fp, { ...other, ranking: [{ name: 'model-1', probability: 0.01 }] }, { ...fp, verdict: 'low', leader: 'model-1', probability: 0.6 }] },
    { fingerprints: [other, { ...other, leader: 'model-1', ranking: [{ name: 'model-1', probability: 0.99 }] },
      { ...other, verdict: 'unknown' }, { ...fp, status: 'failed' }, { ...fp, status: 'waiting_retry' },
      { ...fp, verdict: 'abnormal' }, { ...fp, probability: null }] },
    { skipped: '限流', fingerprints: [fp] },
    { questions: [html] }
  ].map((a) => ({ at, accounts: [{ account_id: 1, model: 'model-1', ...a }] }));
  const { panel, list, element } = setup(() => ({ groups: [{ ...group, rounds }] }));
  await panel.load();
  await list.trigger('click', selectRow('history'));
  const source = element('#checkContent').children[0].innerHTML;
  assert.match(source, /目标模型置信度 &gt; 75% 的占比 <strong>42\.86%<\/strong>/);
  assert.match(source, />通过 3 次</);
  assert.match(source, />未通过 4 次</);
});

test('history distinguishes missing confidence from zero percent passing', async () => {
  const member = { ...accounts[0], fingerprints: [{ status: 'completed' }] };
  const { panel, list, element } = setup(() => ({ groups: [{ ...group, rounds: [{ at, accounts: [member] }] }] }));
  await panel.load();
  for (const rate of ['—', '0.00%']) {
    await list.trigger('click', selectRow('history'));
    const source = element('#checkContent').children[0].innerHTML;
    assert.ok(source.includes(`<strong>${rate}</strong>`));
    assert.match(source, />通过 0 次</);
    assert.ok(source.includes(`未通过 ${rate === '—' ? 0 : 1} 次`));
    element('#closeCheck').onclick();
    member.fingerprints[0] = { ...fp, probability: 0.75 };
  }
});

test('history can retry failed reads and display an empty result', async () => {
  let calls = 0;
  const { panel, list, element } = setup(() => {
    if (++calls === 2) throw Error('offline');
    return { groups: calls === 1 ? [group] : [] };
  });
  await panel.load();
  await list.trigger('click', selectRow('history'));
  const content = element('#checkContent');
  assert.match(content.children[0].innerHTML, /点击重试/);
  await content.children[0].onclick();
  assert.match(content.children[0].textContent, /暂无检测历史/);
  assert.doesNotMatch(element('#checkTime').textContent, /最近 0 次/);
});

test('a late history response cannot replace a reopened dialog', async () => {
  let resolve;
  const { panel, list, element } = setup((path) => path.includes('account_id')
    ? new Promise((done) => { resolve = done; }) : { groups: [group] });
  await panel.load();
  const pending = list.trigger('click', selectRow('history'));
  await Promise.resolve();
  element('#closeCheck').onclick();
  list.trigger('click', selectRow('detail'));
  resolve({ groups: [] });
  await pending;
  assert.match(element('#checkContent').innerHTML, /有效样本 3\/3/);
});

test('automatic scoring counts primary answers only and keeps comparison errors separate', async () => {
  const text = { name: '计数', format: 'text', status: 'completed', characters: 2 };
  const accounts = [
    { account_id: 1, questions: [{ ...text, correct: true }, { ...text, trial: 'low', correct: false }, { ...text, trial: '2', correct: true }] },
    { account_id: 2, questions: [{ ...text, correct: false }, text] }
  ];
  const { panel, list, element } = setup(() => ({ groups: [{ ...group, rounds: [{ at, accounts }] }] }));
  await panel.load();
  assert.match(list.innerHTML, /首答正确 1\/1/);
  assert.match(list.innerHTML, /首答正确 0\/1/);
  assert.match(list.innerHTML, /待复核 1/);
  list.trigger('click', selectRow('detail'));
  assert.match(element('#checkContent').innerHTML, /答错 · 2 字符/);
});
