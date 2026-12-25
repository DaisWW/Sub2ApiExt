import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const shared = readFileSync(new URL('./web/shared.js', import.meta.url), 'utf8');
const records = readFileSync(new URL('./web/records.js', import.meta.url), 'utf8');
const user = (UID) => ({ UID, Username: '用户' + UID });
const record = (ID, Thread = 'a', Preview = '提问' + ID) => ({ ID, Thread, Preview, Started: ID + 1000, Outcome: 'success', Duration: 1 });
const text = (node) => [node.textContent || '', ...node.children.map(text)].join(' ');

function recordPage(api) {
  const nodes = new Map(), listeners = new Map();
  const element = (tag = '') => ({
    tag, children: [], attributes: {}, dataset: {}, hidden: true,
    classList: { toggle() {} }, addEventListener() {}, scrollIntoView() {},
    replaceChildren(...items) { this.children = items; },
    append(...items) { this.children.push(...items); },
    removeAttribute(name) { delete this.attributes[name]; },
    setAttribute(name, value) { this.attributes[name] = value; },
    querySelectorAll() { return this.children.filter((child) => child.attributes['data-thread'] !== undefined); },
  });
  const $ = (id) => {
    if (!nodes.has(id)) nodes.set(id, element());
    return nodes.get(id);
  };
  const document = {
    documentElement: element(), querySelector: $, createElement: element,
    addEventListener: (name, fn) => listeners.set(name, fn),
    dispatchEvent: (event) => listeners.get(event.type)(),
  };
  const context = vm.createContext({
    document, window: {}, Event, localStorage: { getItem() {} }, setTimeout() {}, clearTimeout() {},
    fetch: async (url, options) => {
      const data = await api(url.slice('api/'.length), options.body ? JSON.parse(options.body) : undefined);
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

test('ArrowUp from the search field selects the last user option', async () => {
  const page = recordPage(() => [user(1), user(2), user(3)]);
  await page.searchRecordUsers('');
  await page.$('#record-user-search').onkeydown({ key: 'ArrowUp', preventDefault() {} });
  assert.equal(page.$('#record-user-search').attributes['aria-activedescendant'], 'record-user-option-2');
});

test('the default user timeline keeps interleaved conversations in chronological order', async () => {
  const calls = [];
  const page = recordPage((path, query) => {
    calls.push(query);
    if (path === 'records') return { days: 7, enabled: true };
    if (query.View === 'users') return [user(1)];
    if (query.View === 'conversations') return [];
    return [
      { ...record(1, 'a', ''), Turn: 'same', TurnRequests: 2, TurnFailures: 1, TurnKinds: { user: 1, skipped_unrecognized: 1 } },
      { ...record(2, 'b', ''), Turn: 'same', TurnRequests: 3, TurnFailures: 0, TurnKinds: { user: 2, continuation: 1 } },
      { ...record(3, 'a', ''), Turn: 'same', TurnRequests: 2, TurnFailures: 1 },
      record(4, 'a'),
    ];
  });
  await page.start();
  const events = page.$('#record-detail').children.filter((node) => node.tag === 'article');
  assert.deepEqual(events.map((node) => node.attributes['data-id']), [1, 2, 3, 4]);
  assert.match(text(page.$('#record-title')), /用户1 #1.*全部对话/);
  assert.equal(calls.at(-1).Thread, undefined);
  assert.match(text(events[0]), /本轮 2 次请求/);
  assert.match(text(events[0]), /未提取 1（输入格式暂不支持 1）/);
  assert.match(text(events[1]), /本轮 3 次请求/);
  assert.doesNotMatch(text(events[2]), /本轮共/);
  assert.doesNotMatch(text(events[3]), /本轮共/);
});

test('unknown summary reasons are visible and user errors summarize above the timeline', async () => {
  const page = recordPage((path, query) => {
    if (path === 'records') return { days: 7, enabled: true };
    if (query.View === 'users') return [user(1)];
    if (query.View === 'conversations') return [];
    return [
      { ...record(1, 'a', ''), Kind: 'skipped_unrecognized', Outcome: 'failed', Status: 413 },
      { ...record(2, 'a', ''), Kind: 'skipped_too_large', Outcome: 'interrupted', Status: 200 },
      { ...record(3, 'a', ''), Kind: 'continuation', Outcome: 'success', Status: 200 },
    ];
  });
  await page.start();
  const events = page.$('#record-detail').children.filter((node) => node.tag === 'article');
  assert.match(text(page.$('#record-detail')), /3 次请求 · 成功 1 · 失败 1 · 中断 1/);
  assert.match(text(events[0]), /输入格式暂不支持/);
  assert.match(text(events[1]), /请求体超出 2 MiB 限制/);
  assert.match(text(events[2]), /自动续跑 · 没有新用户输入/);
});

test('a recovered legacy request has an owner but no invented prompt', async () => {
  const page = recordPage((path, query) => {
    if (path === 'records') return { days: 7, enabled: true };
    if (query.View === 'users') return [user(1)];
    if (query.View === 'conversations') return [];
    return [{ ...record(1, '', ''), Kind: 'skipped_unassigned' }];
  });
  await page.start();
  const detail = text(page.$('#record-detail'));
  assert.match(detail, /已补回用户归属，原输入摘要未保留/);
  assert.doesNotMatch(detail, /用户未关联|用户文本已识别|提问1/);
});

test('unassigned requests keep only the safe classification reason visible', async () => {
  const page = recordPage((path, query) => {
    if (path === 'records') return { days: 7, enabled: true };
    if (query.View === 'users') return [{ UID: 0 }];
    if (query.View === 'conversations') return [{ Thread: '', Count: 2, Failures: 1, Tokens: 1234, Cost: 0.05678, UserInputs: 1, Continuations: 0, Redacted: 0, Skipped: 1 }];
    return [
      { ...record(1, '', ''), Kind: 'skipped_unrecognized', Preview: '', Thread: '', Outcome: 'failed' },
      { ...record(2, '', ''), Kind: 'user', Preview: '', Thread: '', Outcome: 'success' },
    ];
  });
  await page.start();
  assert.match(text(page.$('#record-list')), /可关联费用 \$0\.05678 · 1,234 tokens/);
  assert.match(text(page.$('#record-list')), /用户未关联 · 用户输入 1 · 自动续跑 0 · 敏感隐藏 0 · 未提取 1/);
  const events = page.$('#record-detail').children.filter((node) => node.tag === 'article');
  assert.match(text(events[0]), /用户未关联 · 输入格式暂不支持/);
  assert.match(text(events[1]), /用户未关联 · 用户文本已识别/);
  assert.doesNotMatch(text(page.$('#record-detail')), /提问1|对话 a/);
});

test('a delayed settings refresh cannot restore access after it is revoked', async () => {
  let finish;
  const calls = [];
  const page = recordPage((path) => {
    calls.push(path);
    if (calls.length === 1) return new Promise((resolve) => { finish = resolve; });
    return { status: 403 };
  });
  const refresh = page.openRecords();
  await page.$('#record-refresh').onclick();
  finish({ days: 7, enabled: true });
  await refresh;
  assert.deepEqual(calls, ['records', 'records']);
  assert.equal(page.$('#workbench').hidden, true);
  assert.equal(page.$('#login').hidden, false);
});

test('switching users discards delayed conversations and timeline responses', async () => {
  const pending = [];
  const page = recordPage((path, query) => {
    if (query.UID === 1) return new Promise((resolve) => pending.push(() => resolve(query.View ? [{ Thread: 'a', First: 1, Latest: 2 }] : [record(1)])));
    if (query.View === 'conversations') return [];
    return [record(2, 'b', '第二个用户')];
  });
  const old = page.selectRecordUser(user(1));
  await page.selectRecordUser(user(2));
  for (const finish of pending) finish();
  await old;
  assert.match(text(page.$('#record-title')), /用户2 #2/);
  assert.match(text(page.$('#record-detail')), /第二个用户/);
  assert.doesNotMatch(text(page.$('#record-detail')), /提问1/);
  assert.equal(page.$('#record-list').children.length, 1);
});

test('user search responses cannot overwrite a newer search or chosen user', async () => {
  let finish;
  const page = recordPage((path, query) => {
    if (query.User === 'first') return new Promise((resolve) => { finish = resolve; });
    if (query.View === 'users') return [user(2)];
    return [];
  });
  const old = page.searchRecordUsers('first');
  await page.searchRecordUsers('second');
  await page.selectRecordUser(user(2));
  finish([user(1)]);
  await old;
  assert.equal(page.$('#record-user-search').value, '用户2 #2');
  assert.equal(page.$('#record-user-options').hidden, true);
  assert.doesNotMatch(text(page.$('#record-user-options')), /用户1/);
});

test('timeline paging uses the final visible cursor and keeps only one page in the DOM', async () => {
  const queries = [];
  const page = recordPage((path, query) => {
    if (query.View) return [];
    queries.push(query);
    return query.After ? [record(101), record(102)] : Array.from({ length: 101 }, (_, i) => record(i + 1));
  });
  await page.selectRecordUser(user(1));
  assert.equal(page.$('#record-detail').children.filter((node) => node.tag === 'article').length, 100);
  await page.showTimeline(1);
  assert.deepEqual(queries[1].After, { Started: 1100, ID: 100 });
  assert.equal(page.$('#record-detail').children.filter((node) => node.tag === 'article').length, 2);
  await page.showTimeline(0);
  assert.equal(queries[2].After, null);
});

test('an unassigned thread is distinct from the complete user timeline', async () => {
  const queries = [];
  const page = recordPage((path, query) => { queries.push(query); return []; });
  await page.selectRecordUser(user(1));
  await page.selectConversation({ Thread: '' });
  assert.equal(queries.at(-1).Thread, '');
  await page.selectConversation(null);
  assert.equal(queries.at(-1).Thread, undefined);
});

test('an early user selection keeps its timeline while settings finish loading', async () => {
  let finish, searches = 0;
  const page = recordPage((path) => {
    if (path === 'records') return new Promise((resolve) => { finish = resolve; });
    searches++;
    return [];
  });
  const refresh = page.openRecords();
  await page.selectRecordUser(user(1));
  finish({ days: 11, enabled: true });
  await refresh;
  assert.equal(page.$('#record-days').value, 11);
  assert.equal(searches, 2);
});

test('directory users remain selectable without records and explain disabled collection', async () => {
  const calls = [];
  const page = recordPage((path, query) => {
    calls.push(query);
    if (path === 'records') return { days: 7, enabled: false };
    return query.View === 'users' ? [user(3)] : [];
  });
  await page.start();
  assert.equal(page.$('#record-user-search').value, '用户3 #3');
  assert.match(text(page.$('#record-detail')), /采集已关闭/);
  assert.match(text(page.$('#record-user-options')), /用户3 #3/);
  assert.doesNotMatch(text(page.$('#record-user-options')), /undefined|1970|NaN/);
  for (const query of calls.filter(Boolean)) {
    assert.equal(Object.hasOwn(query, 'Since'), false);
    assert.equal(Object.hasOwn(query, 'Until'), false);
  }
});

test('the records page has no time, content, model or outcome filters', () => {
  const html = readFileSync(new URL('./web/records.html', import.meta.url), 'utf8');
  assert.doesNotMatch(html, /name="(?:Keyword|Model|Outcome)"/);
  assert.doesNotMatch(html, /record-filters|record-dates|type="date"/);
  assert.doesNotMatch(records, /recordQuery|record-filters|\bSince\b|\bUntil\b/);
});
