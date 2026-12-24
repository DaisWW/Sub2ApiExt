import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const app = readFileSync(new URL('./web/app.js', import.meta.url), 'utf8');
const records = readFileSync(new URL('./web/records.js', import.meta.url), 'utf8');

test('record entry survives evaluation outages, but never an authorization failure', async () => {
  for (const [catalog, suites, settings, visible] of [[503, 200, 200, true], [200, 500, 200, true], [503, 500, 200, true], [403, 200, 200, false], [503, 500, 401, false]]) {
    const button = { hidden: true };
    const context = vm.createContext({
      $: (id) => id.includes('records') ? button : {}, state: {}, location: {},
      api: async (path) => {
        const status = { catalog, suites, records: settings }[path];
        if (status !== 200) throw Object.assign(new Error('unavailable'), { status });
        if (path === 'records') assert.ok(catalog !== 200 && suites !== 200);
      },
    });
    vm.runInContext(app.slice(app.indexOf('async function boot()'), app.indexOf("document.querySelectorAll('[data-tab]').forEach((b)")), context);
    await assert.rejects(context.boot(), /unavailable/);
    assert.equal(!button.hidden, visible);
  }
});

test('fold only adjacent turns and preserve chronology across concurrent requests', () => {
  const context = vm.createContext({});
  vm.runInContext(records.slice(records.indexOf('function groupRequests'), records.indexOf('async function showConversation')), context);
  const items = ['a', 'b', 'a', 'a', '', ''].map((Turn, i) => ({ Turn, Kind: i === 5 ? 'continuation' : 'user', i }));
  const groups = context.groupRequests(items, 'thread');
  assert.deepEqual(Array.from(groups, g => g.length), [1, 1, 2, 2]);
  assert.deepEqual(Array.from(groups.flat()), items);
  assert.equal(context.groupRequests(items, '').length, items.length);
});
