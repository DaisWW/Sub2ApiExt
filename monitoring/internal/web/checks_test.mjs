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
const accounts = [
  { account_id: 1, name: 'A <test>', model: 'model-1', fingerprints: [fp], pelican: { status: 'completed', preview_id: 61 } },
  { account_id: 2, name: 'B', model: 'model-2', fingerprints: [fp, { ...fp, verdict: 'mismatch' }] },
  { account_id: 3, name: 'C', skipped: '已停用' },
  { account_id: 4, name: 'D', model: 'model-1', pelican: { status: 'failed' } }
];
const group = { group_id: 9, name: '<group>', enabled: true, start: '08:00', end: '22:00',
  interval_minutes: 60, rounds: [{ at, accounts }] };
const selectRow = (action) => ({
  dataset: { action },
  closest: () => ({ dataset: { group: '9', account: '1' } })
});

test('checks display group totals, multi-round results and per-account status filters', async () => {
  const { panel, element, list } = setup(() => ({ groups: [group] }));
  await panel.load();
  assert.match(list.innerHTML, /08:00–22:00 · 每 60 分钟/);
  assert.match(list.innerHTML, /指纹匹配 1\/2/);
  assert.match(list.innerHTML, /鹈鹕完成 1\/2/);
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
  assert.equal(content.children[0].src, '/api/v1/monitor/checks/preview/61');
  assert.equal(content.children[0].sandbox, 'allow-scripts');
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

test('a complete answer without HTML is not a usable pelican preview', async () => {
  const a = { ...accounts[0], pelican: {status: 'completed'} };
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
    { account_id: 1, fingerprints: [{ ...fp, mark: 'fail' }], pelican: { status: 'completed', preview_id: 61 } },
    { account_id: 2, fingerprints: [skipped], pelican: { status: 'running' } },
    { account_id: 3, fingerprints: [fp, skipped] },
    { account_id: 4, fingerprints: [skipped], pelican: skipped },
    { account_id: 5, fingerprints: [{ status: 'failed' }], pelican: { status: 'queued' } }
  ];
  const { panel, element, list } = setup(() => ({ groups: [{ ...group, rounds: [{ at, accounts: mixed }] }] }));
  await panel.load();
  for (const [status, ids] of [['review', [1]], ['active', [2, 5]], ['failed', [3]], ['skipped', [4]]]) {
    element('#checkStatus').value = status;
    element('#checkStatus').trigger('change');
    assert.deepEqual([...list.innerHTML.matchAll(/data-account="(\d+)"/g)].map((m) => Number(m[1])), ids);
    assert.match(list.innerHTML, /已结束 3\/5/);
    assert.match(list.innerHTML, /指纹匹配 1\/5/);
    assert.match(list.innerHTML, /鹈鹕完成 1\/4/);
    if (status === 'review') {
      assert.match(list.innerHTML, /class="check-review">匹配/);
      assert.match(list.innerHTML, /class="check-complete"><button/);
    }
  }
});

test('history uses the selected group and account and opens only the chosen round preview', async () => {
  const earlier = { ...accounts[0], model: '<old>', pelican: { status: 'completed', preview_id: 55 } };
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
  assert.match(history.innerHTML, /&lt;old&gt;/);
  history.onclick({ target: { closest: () => ({ dataset: { index: '0' } }) } });
  assert.match(element('#checkTime').textContent, /<old>/);
  content.onclick({ target: selectRow('preview') });
  assert.equal(content.children[0].src, '/api/v1/monitor/checks/preview/55');
  assert.equal(content.children[0].referrerPolicy, 'no-referrer');
  assert.equal(content.onclick, null);
  await panel.load({ silent: true });
  assert.equal(requests.length, 2);
});
