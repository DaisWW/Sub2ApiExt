import assert from 'node:assert/strict';
import test from 'node:test';
import { HistoryDialog } from './assets/js/history-dialog.js';

function setup(fetchHistory) {
  const elements = new Map();
  const element = (selector) => {
    if (!elements.has(selector)) {
      const listeners = new Map();
      elements.set(selector, {
        innerHTML: '', textContent: '', hidden: false, open: false,
        addEventListener(type, listener) { listeners.set(type, listener); },
        querySelectorAll() { return []; },
        showModal() { this.open = true; },
        close() { this.open = false; listeners.get('close')?.(); }
      });
    }
    return elements.get(selector);
  };
  globalThis.document = { querySelector: element };
  globalThis.fetch = async (url) => ({ ok: true, json: () => fetchHistory(new URL(url, 'http://monitor.test')) });
  return { dialog: new HistoryDialog(), element };
}

const bounds = { start_at: '2026-10-18T00:00:00Z', end_at: '2026-10-19T00:00:00Z' };
const request = { checked_at: '2026-10-18T12:00:00Z', source: 'history', status: 'operational', account_id: 2, account_name: 'B', first_byte_ms: 1000, latency_ms: 3000 };

test('group request distribution uses full-window counts rather than the displayed rows', async () => {
  let requested;
  const { dialog, element } = setup((url) => {
    requested = url;
    return {
      ...bounds, items: [request, request], requests: 60,
      accounts: [{ account_id: 1, account_name: 'A <private>', requests: 45 }, { account_id: 2, account_name: 'B', requests: 15 }]
    };
  });
  await dialog.open('group:10', 'Group', { startAt: bounds.start_at, endAt: bounds.end_at, periodLabel: '昨天' });
  assert.equal(requested.searchParams.get('target'), 'group:10');
  assert.equal(requested.searchParams.get('start_at'), bounds.start_at);
  assert.equal(requested.searchParams.get('end_at'), bounds.end_at);
  assert.equal(requested.searchParams.get('limit'), '240');
  assert.equal(element('#historyAccountHeader').hidden, false);
  assert.equal(element('#historyAccountDistribution').hidden, false);
  assert.match(element('#historySummary').innerHTML, /昨天.*分组真实请求记录 60/);
  assert.match(element('#historySummary').innerHTML, /展示最近 2 条请求/);
  const chart = element('#historyAccountDonutLayout').innerHTML;
  assert.match(chart, /A &lt;private&gt; \(#1\)/);
  assert.match(chart, /<b>45<\/b><em>75\.0%/);
  assert.match(chart, /<b>15<\/b><em>25\.0%/);
  assert.match(chart, /<strong>60<\/strong><span>请求数/);
  assert.doesNotMatch(chart, /Tokens|成本|<private>/);
  assert.equal((element('#historyBody').innerHTML.match(/<tr>/g) || []).length, 2);
});

test('group distribution retains small accounts and clears when opening account history', async () => {
  const accounts = Array.from({ length: 10 }, (_, index) => ({ account_id: index + 1, account_name: `Account ${index + 1}`, requests: index === 0 ? 991 : 1 }));
  const { dialog, element } = setup(() => ({ ...bounds, items: [request], requests: 1000, accounts }));
  await dialog.open('group:10', 'Group');
  const chart = element('#historyAccountDonutLayout').innerHTML;
  assert.match(chart, /Account 10 \(#10\)/);
  assert.match(chart, /<b>1<\/b><em>0\.1%/);
  assert.doesNotMatch(chart, /其他/);
  await dialog.open('account:2', 'B');
  assert.equal(element('#historyAccountDistribution').hidden, true);
  assert.equal(element('#historyAccountDonutLayout').innerHTML, '');
  assert.equal(element('#historyAccountHeader').hidden, true);
  assert.doesNotMatch(element('#historyBody').innerHTML, /history-account/);
});

test('empty groups show an empty distribution without invalid percentages', async () => {
  const { dialog, element } = setup(() => ({ ...bounds, items: [], accounts: [], requests: 0 }));
  await dialog.open('group:unassigned', '未分组');
  assert.match(element('#historyBody').innerHTML, /当前时间段没有历史记录/);
  assert.match(element('#historyAccountDonutLayout').innerHTML, /当前时间段没有真实请求/);
  assert.doesNotMatch(element('#historyAccountDonutLayout').innerHTML, /NaN|Infinity/);
});

test('late responses cannot replace a newer dialog or reopen a closed dialog', async () => {
  const pending = [];
  const { dialog, element } = setup(() => new Promise((resolve) => pending.push(resolve)));
  const first = dialog.open('group:1', 'First');
  const second = dialog.open('group:2', 'Second');
  await Promise.resolve();
  pending[1]({ ...bounds, items: [], requests: 2, accounts: [{ account_name: 'Second account', requests: 2 }] });
  await second;
  pending[0]({ ...bounds, items: [], requests: 1, accounts: [{ account_name: 'First account', requests: 1 }] });
  await first;
  assert.equal(element('#dialogTitle').textContent, 'Second');
  assert.match(element('#historyAccountDonutLayout').innerHTML, /Second account/);
  assert.doesNotMatch(element('#historyAccountDonutLayout').innerHTML, /First account/);
  const third = dialog.open('group:3', 'Third');
  await Promise.resolve();
  dialog.close();
  pending[2]({ ...bounds, items: [], requests: 3, accounts: [{ account_name: 'Late account', requests: 3 }] });
  await third;
  assert.equal(element('#historyDialog').open, false);
  assert.equal(element('#historyAccountDonutLayout').innerHTML, '');
});
