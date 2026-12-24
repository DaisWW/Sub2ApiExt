import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const shared = readFileSync(new URL('./web/shared.js', import.meta.url), 'utf8');
const records = readFileSync(new URL('./web/records.js', import.meta.url), 'utf8');

function recordPage(api) {
  const nodes = new Map(), listeners = new Map();
  const $ = (id) => {
    if (!nodes.has(id)) nodes.set(id, { hidden: true, replaceChildren() {}, append() {} });
    return nodes.get(id);
  };
  const document = {
    documentElement: { classList: { toggle() {} } }, querySelector: $, createElement: () => ({ setAttribute() {} }),
    addEventListener: (name, fn) => listeners.set(name, fn),
    dispatchEvent: (event) => listeners.get(event.type)(),
  };
  const context = vm.createContext({
    document, window: {}, Event, localStorage: { getItem() {} }, setTimeout() {}, clearTimeout() {},
    fetch: async (url) => {
      const data = await api(url.slice('api/'.length));
      const status = data.status || 200;
      return { status, ok: status === 200, json: async () => data };
    },
  });
  vm.runInContext(shared, context);
  vm.runInContext(records, context);
  return { ...context, $, start: listeners.get('DOMContentLoaded') };
}

test('records load independently and require administrator access before searching', async () => {
  for (const status of [200, 401, 403, 503]) {
    const calls = [];
    const page = recordPage((path) => {
      calls.push(path);
      return path === 'records' ? { status, days: 7, enabled: false } : [];
    });
    await page.start();
    assert.deepEqual(calls, status === 200 ? ['records', 'records/search'] : ['records']);
    assert.equal(page.$('#workbench').hidden, status !== 200);
    assert.equal(page.$('#login').hidden, status === 200);
  }
});

test('fold only adjacent turns and preserve chronology across concurrent requests', () => {
  const context = recordPage();
  const items = ['a', 'b', 'a', 'a', '', ''].map((Turn, i) => ({ Turn, Kind: i === 5 ? 'continuation' : 'user', i }));
  const groups = context.groupRequests(items, 'thread');
  assert.deepEqual(Array.from(groups, g => g.length), [1, 1, 2, 2]);
  assert.deepEqual(Array.from(groups.flat()), items);
  assert.equal(context.groupRequests(items, '').length, items.length);
});

test('a delayed refresh cannot display records after access is revoked', async () => {
  let finish;
  const calls = [];
  const context = recordPage((path) => {
    calls.push(path);
    if (calls.length === 1) return new Promise((resolve) => { finish = resolve; });
    return { status: 403 };
  });
  const refresh = context.openRecords();
  await context.$('#record-refresh').onclick();
  finish({ days: 7, enabled: true });
  await refresh;
  assert.deepEqual(calls, ['records', 'records']);
  assert.equal(context.$('#workbench').hidden, true);
  assert.equal(context.$('#login').hidden, false);
});

test('an early filter keeps its results and still receives the settings', async () => {
  let finish, searches = 0;
  const context = recordPage((path) => {
    if (path === 'records') return new Promise((resolve) => { finish = resolve; });
    searches++;
    return [];
  });
  const refresh = context.openRecords();
  await context.searchRecords(0);
  finish({ days: 11, enabled: true });
  await refresh;
  assert.equal(context.$('#record-days').value, 11);
  assert.equal(searches, 1);
});
