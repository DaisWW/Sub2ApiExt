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
    setAttribute(name, value) {
      this.attributes[name] = value;
      if (name === 'data-thread') this.dataset.thread = value;
    },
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

const messages = (page) => page.$('#record-detail').children.filter((node) => node.tag === 'article');
const chooseMode = (page, label) => page.$('#record-title').children.at(-1).children.find((item) => item.textContent === label).onclick();
const showRaw = (page) => chooseMode(page, '全部请求');
async function chooseFirstUser(page) {
  await page.start();
  await page.searchRecordUsers('');
  await page.$('#record-user-options').children[0].onclick();
}
async function openMessages(page, uid) {
  await page.selectRecordUser(user(uid));
  await chooseMode(page, '用户消息');
}
const message = (id) => ({ ...record(id), Kind: 'user', Count: 1, Success: 1, Failed: 0, Interrupted: 0, Cost: 0.023, Tokens: 1250 });

test('activity groups people, shows the task and follow-up and opens only the chosen conversation', async () => {
  const calls = [];
  const topic = { ...user(1), Thread: 'a', First: 1000, Latest: 3000, Threads: 2, UserInputs: 3, Count: 57, Cost: 0.50756, Tokens: 499910,
    Preview: '你是谁', Recent: ['再测一下冷启动', '帮我排查登录卡顿', '你是谁'] };
  const other = { ...topic, Thread: 'b', Latest: 2200, UserInputs: 1, Preview: '导出周报', Recent: ['导出周报'] };
  const page = recordPage((path, q) => {
    if (path === 'records') return { enabled: true, days: 7 };
    calls.push(q);
    if (q.View === 'activity') return [topic, other, { ...other, ...user(2), Thread: 'a', Threads: 1, Preview: '调整模型材质', Recent: ['调整模型材质'] }];
    if (q.View === 'conversations') return [{ ...topic, Continuations: 14, Skipped: 40 }, other];
    return [message(1), message(2), message(3)];
  });
  await page.start();
  assert.deepEqual(calls, [{ View: 'activity' }]);
  const overview = page.$('#record-detail');
  assert.match(text(overview), /用户1 #1.*排查登录卡顿.*再测一下冷启动.*导出周报.*用户2 #2.*调整模型材质/);
  assert.doesNotMatch(text(overview), /你是谁|tokens|自动续跑/);
  const list = page.$('#record-list');
  for (const node of [overview, list.children[0]]) {
    assert.match(text(node), /首次记录/);
    assert.match(text(node), /57 次请求.*\$0\.50756/);
  }
  await list.children[0].onclick();
  assert.deepEqual(calls.at(-1), { View: 'messages', UID: 1, Thread: 'a', After: null });
  assert.equal(list.children[0].attributes['aria-pressed'], 'true');
  assert.match(text(list.children[0]), /57 次请求.*\$0\.50756/);
  assert.doesNotMatch(text(list), /tokens|未提取 40|自动续跑/);
  const visible = page.$('#record-context').children.filter((node) => node.tag !== 'details').map(text).join(' ');
  assert.match(visible, /首次记录.*最近请求/);
  assert.match(visible, /57 次请求.*\$0\.50756.*499,910 tokens/);
  assert.match(text(page.$('#record-context')), /3 条.*40 次.*未提取/);
  assert.match(text(overview), /提问1.*提问2.*提问3/);
  assert.doesNotMatch(text(overview), /对话 a|导出周报|调整模型材质/);
  await page.$('#record-home').onclick();
  assert.equal(calls.at(-1).View, 'activity');
  assert.doesNotMatch(text(page.$('#record-context')), /40 次/);
  assert.match(text(overview), /调整模型材质/);
});

test('totals stay with the open conversation when paging, refreshing and changing users', async () => {
  const group = { First: 1000, Latest: 2000, UserInputs: 1, Count: 3, Tokens: 300, Cost: 0.01234 };
  const page = recordPage((path, q) => {
    if (path === 'records') return { days: 7, enabled: true };
    if (q.View === 'messages') return [message(1)];
    if (q.UID === 2) return [{ ...group, Thread: '40', Tokens: 0, Cost: 0 }];
    if (q.Page) return [{ ...group, Thread: '40', Count: 66, Cost: 0.54321 }];
    return Array.from({ length: 41 }, (_, i) => ({ ...group, Thread: String(i) }));
  });
  await page.selectRecordUser(user(1), '0');
  await page.$('#record-pages').children.at(-1).onclick();
  assert.match(text(page.$('#record-context')), /3 次请求.*\$0\.01234/);
  await page.$('#record-list').children[0].onclick();
  await page.$('#record-refresh').onclick();
  assert.match(text(page.$('#record-context')), /66 次请求.*\$0\.54321/);
  await page.selectRecordUser(user(2), '40');
  assert.match(text(page.$('#record-context')), /费用待确认/);
  assert.doesNotMatch(text(page.$('#record-context')), /0\.54321|\$0\.00000/);
});

test('conversation summaries keep intermediate constraints and link only matching subjects of this user', async () => {
  const first = { Thread: 'a', Preview: '【冷启动】排查登录卡顿', Latest: 3100, UserInputs: 4,
    Recent: ['对比两个版本的结果', '再测一下冷启动', '只改缓存，别动数据库'] };
  const second = { Thread: 'b', Preview: '【冷启动】对比上线前后的耗时', Latest: 2100, UserInputs: 1 };
  const calls = [];
  const page = recordPage((path, q) => {
    calls.push(q);
    if (q.View === 'conversations') return q.UID === 1 ? [first, second, { ...second, Thread: 'c', Preview: '整理测试报告' }] : [first];
    return [{ ...message(1), Thread: q.Thread, Preview: q.Thread === 'b' ? second.Preview : first.Preview }];
  });
  await page.selectRecordUser(user(1));
  assert.match(text(page.$('#record-detail')), /排查登录卡顿.*只改缓存，别动数据库.*再测一下冷启动.*对比两个版本的结果/);
  await page.$('#record-list').children[0].onclick();
  const context = page.$('#record-context');
  assert.match(text(context), /对比上线前后的耗时/);
  assert.doesNotMatch(text(context), /整理测试报告/);
  await context.children.find((node) => node.tag === 'button').onclick();
  assert.equal(calls.at(-1).Thread, 'b');
  assert.match(text(page.$('#record-detail')), /对比上线前后的耗时/);
  await page.selectRecordUser(user(2), 'a');
  assert.doesNotMatch(text(context), /对比上线前后的耗时/);
});

test('user inputs are primary, sensitive input stays hidden and details load only on expansion', async () => {
  const calls = [];
  const page = recordPage((path, query) => {
    calls.push(query);
    if (query.View === 'conversations') return [];
    if (query.View === 'messages') return [
      { ...message(1), Count: 4, Failed: 1, Interrupted: 1 },
      { ...message(2), Thread: 'b', Kind: 'redacted' },
    ];
    return [{ ID: 1, Started: 1001, Kind: 'user', Outcome: 'success' },
      { ID: 3, Started: 1003, Kind: 'skipped_too_large', Outcome: 'failed', Status: 413, Duration: 2 }];
  });
  await openMessages(page, 1);
  assert.deepEqual(calls.map((q) => q.View), ['conversations', 'messages']);
  const [first, second] = messages(page);
  assert.match(text(first), /提问1.*4 次请求.*成功 1.*失败 1.*中断 1.*未知 1/);
  assert.match(text(first), /可关联费用 \$0\.02300 · 1,250 tokens/);
  assert.match(text(second), /敏感输入已隐藏/);
  assert.doesNotMatch(text(second), /提问2/);
  const details = first.children.at(-1);
  assert.equal(!!details.open, false);
  assert.equal(details.children[0].tag, 'summary');
  assert.match(text(details.children[0]), /AI 回复.*4 次请求.*\$0\.02300.*1,250 tokens/);
  assert.equal(details.children.filter((node) => node.tag === 'summary').length, 1);
  assert.match(text(second.children.at(-1).children[0]), /AI 回复.*1 次请求/);
  details.open = true;
  await details.ontoggle();
  assert.deepEqual(calls.at(-1), { View: 'requests', UID: 1, Message: { Started: 1001, ID: 1 }, After: null });
  assert.match(text(details), /请求体超出 2 MiB 限制.*HTTP 413/);
  assert.doesNotMatch(text(details), /提问1|提问3/);
  details.open = false;
  await details.ontoggle();
  details.open = true;
  await details.ontoggle();
  assert.equal(calls.length, 3);
});

test('message pages and request pages have independent cursors and limit rendered rows', async () => {
  const calls = [];
  const page = recordPage((path, query) => {
    calls.push(query);
    if (query.View === 'conversations') return [];
    if (query.View === 'messages') return query.After ? [message(41)] : Array.from({ length: 41 }, (_, i) => message(i + 1));
    return query.After ? [record(101)] : Array.from({ length: 101 }, (_, i) => record(i + 1));
  });
  await openMessages(page, 1);
  assert.equal(messages(page).length, 40);
  const details = messages(page)[0].children.at(-1);
  details.open = true;
  await details.ontoggle();
  const [, , body, pager] = details.children;
  assert.equal(body.children.length, 100);
  await pager.children.at(-1).onclick();
  assert.deepEqual(calls.at(-1).After, { Started: 1100, ID: 100 });
  assert.equal(body.children.length, 1);
  await pager.children[0].onclick();
  assert.equal(calls.at(-1).After, null);
  assert.equal(body.children.length, 100);
  await page.$('#detail-pages').children.at(-1).onclick();
  assert.deepEqual(calls.at(-1).After, { Started: 1040, ID: 40 });
  assert.equal(messages(page).length, 1);
  await showRaw(page);
  assert.equal(calls.at(-1).After, null);
  assert.equal(calls.at(-1).View, undefined);
});

test('leaving a message page discards errors from its pending details', async () => {
  let finish;
  const page = recordPage((path, query) => {
    if (query.View === 'conversations') return [];
    if (query.View === 'messages') return query.After ? [message(41)] : Array.from({ length: 41 }, (_, i) => message(i + 1));
    return new Promise((resolve) => { finish = resolve; });
  });
  await openMessages(page, 1);
  const details = messages(page)[0].children.at(-1);
  details.open = true;
  const pending = details.ontoggle();
  await page.$('#detail-pages').children.at(-1).onclick();
  finish({ status: 503 });
  await pending;
  assert.equal(page.$('#notice').hidden, true);
  assert.match(text(page.$('#record-detail')), /提问41/);
});

test('detail retry, user switch and permission revocation do not leak an old response', async () => {
  let finish, attempts = 0;
  const page = recordPage((path, query) => {
    if (query.View === 'conversations') return [];
    if (query.View === 'messages') return [message(query.UID)];
    if (++attempts === 1) return { status: 503 };
    if (attempts === 2) return new Promise((resolve) => { finish = resolve; });
    return { status: 403 };
  });
  await openMessages(page, 1);
  const old = messages(page)[0].children.at(-1);
  old.open = true;
  await old.ontoggle();
  const retry = old.children[2].children[0].onclick();
  await openMessages(page, 2);
  finish([{ ...record(1), Model: 'old-model' }]);
  await retry;
  assert.doesNotMatch(text(old), /old-model/);
  assert.match(text(page.$('#record-detail')), /提问2/);
  const current = messages(page)[0].children.at(-1);
  current.open = true;
  await current.ontoggle();
  assert.equal(page.$('#workbench').hidden, true);
  assert.equal(messages(page).length, 0);
});

test('the raw user timeline keeps interleaved conversations in chronological order', async () => {
  const calls = [];
  const page = recordPage((path, query) => {
    calls.push(query);
    if (path === 'records') return { days: 7, enabled: true };
    if (query.View === 'users') return [user(1)];
    if (query.View === 'activity' || query.View === 'conversations') return [];
    return [
      { ...record(1, 'a', ''), Turn: 'same', TurnRequests: 2, TurnFailures: 1, TurnKinds: { user: 1, skipped_unrecognized: 1 } },
      { ...record(2, 'b', ''), Turn: 'same', TurnRequests: 3, TurnFailures: 0, TurnKinds: { user: 2, continuation: 1 } },
      { ...record(3, 'a', ''), Turn: 'same', TurnRequests: 2, TurnFailures: 1 },
      record(4, 'a'),
    ];
  });
  await chooseFirstUser(page);
  await showRaw(page);
  const events = messages(page);
  assert.deepEqual(events.map((node) => node.attributes['data-id']), [1, 2, 3, 4]);
  assert.match(text(page.$('#record-title')), /用户1 #1.*全部对话/);
  assert.equal(calls.at(-1).Thread, undefined);
  assert.match(text(events[0]), /本轮 2 次请求/);
  assert.match(text(events[0]), /未提取 1（输入格式暂不支持 1）/);
  assert.match(text(events[1]), /本轮 3 次请求/);
  assert.doesNotMatch(text(events[2]), /本轮 /);
  assert.doesNotMatch(text(events[3]), /本轮 /);
});

test('unknown summary reasons are visible and user errors summarize above the timeline', async () => {
  const page = recordPage((path, query) => {
    if (path === 'records') return { days: 7, enabled: true };
    if (query.View === 'users') return [user(1)];
    if (query.View === 'activity' || query.View === 'conversations') return [];
    return [
      { ...record(1, 'a', ''), Kind: 'skipped_unrecognized', Outcome: 'failed', Status: 413 },
      { ...record(2, 'a', ''), Kind: 'skipped_too_large', Outcome: 'interrupted', Status: 200 },
      { ...record(3, 'a', ''), Kind: 'continuation', Outcome: 'success', Status: 200 },
    ];
  });
  await chooseFirstUser(page);
  await showRaw(page);
  const events = messages(page);
  assert.match(text(page.$('#record-detail')), /3 次请求 · 成功 1 · 失败 1 · 中断 1/);
  assert.match(text(events[0]), /输入格式暂不支持/);
  assert.match(text(events[1]), /请求体超出 2 MiB 限制/);
  assert.match(text(events[2]), /自动续跑 · 没有新用户输入/);
});

test('a recovered legacy request has an owner but no invented prompt', async () => {
  const page = recordPage((path, query) => {
    if (path === 'records') return { days: 7, enabled: true };
    if (query.View === 'users') return [user(1)];
    if (query.View) return [];
    return [{ ...record(1, '', ''), Kind: 'skipped_unassigned' }];
  });
  await chooseFirstUser(page);
  await chooseMode(page, '用户消息');
  assert.match(text(page.$('#record-detail')), /未识别到用户消息.*全部请求/);
  await showRaw(page);
  const detail = text(page.$('#record-detail'));
  assert.match(detail, /已补回用户归属，原输入摘要未保留/);
  assert.doesNotMatch(detail, /用户未关联|用户文本已识别|提问1/);
});

test('unassigned requests keep only the safe classification reason visible', async () => {
  const page = recordPage((path, query) => {
    if (path === 'records') return { days: 7, enabled: true };
    if (query.View === 'users') return [{ UID: 0 }];
    if (query.View === 'activity') return [];
    if (query.View === 'conversations') return [{ Thread: '', Count: 2, Failures: 1, Tokens: 1234, Cost: 0.05678, UserInputs: 1, Continuations: 0, Redacted: 0, Skipped: 1 }];
    return [
      { ...record(1, '', ''), Kind: 'skipped_unrecognized', Preview: '', Thread: '', Outcome: 'failed' },
      { ...record(2, '', ''), Kind: 'user', Preview: '', Thread: '', Outcome: 'success' },
    ];
  });
  await chooseFirstUser(page);
  assert.match(text(page.$('#record-context')), /可关联费用 \$0\.05678 · 1,234 tokens/);
  assert.match(text(page.$('#record-context')), /用户未关联 · 用户输入 1 · 自动续跑 0 · 敏感隐藏 0 · 未提取 1/);
  const events = messages(page);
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
    if (query.UID === 1) return new Promise((resolve) => pending.push(() => resolve(query.View === 'conversations' ? [{ Thread: 'a', First: 1, Latest: 2 }] : [record(1)])));
    if (query.View === 'conversations') return [];
    return [record(2, 'b', '第二个用户')];
  });
  const old = page.selectRecordUser(user(1), 'a');
  await page.selectRecordUser(user(2), 'b');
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
  await showRaw(page);
  assert.equal(page.$('#record-detail').children.filter((node) => node.tag === 'article').length, 100);
  await page.$('#detail-pages').children.at(-1).onclick();
  assert.deepEqual(queries[1].After, { Started: 1100, ID: 100 });
  assert.equal(page.$('#record-detail').children.filter((node) => node.tag === 'article').length, 2);
  await page.$('#detail-pages').children[0].onclick();
  assert.equal(queries[2].After, null);
});

test('raw view survives conversation navigation and refresh but resets for another user', async () => {
  const calls = [];
  let directoryReads = 0;
  const page = recordPage((path, query) => {
    if (path === 'records') return { enabled: true, days: 7 };
    if (query.View === 'users') {
      directoryReads++;
      return [user(1), user(2)];
    }
    if (query.View === 'activity' || query.View === 'conversations') return [];
    calls.push(query);
    return [];
  });
  await chooseFirstUser(page);
  await showRaw(page);
  await page.selectConversation('a');
  assert.equal(calls.at(-1).Thread, 'a');
  assert.equal(calls.at(-1).View, undefined);
  await page.$('#record-refresh').onclick();
  assert.equal(calls.at(-1).Thread, 'a');
  assert.equal(calls.at(-1).View, undefined);
  assert.equal(directoryReads, 1);
  await page.selectRecordUser(user(2));
  assert.equal(page.$('#record-title').children.at(-1).children[0].attributes['aria-pressed'], 'true');
  await chooseMode(page, '用户消息');
  assert.equal(calls.at(-1).View, 'messages');
});

test('a failed timeline leaves a working retry and ignores stale failures', async () => {
  let finish, attempts = 0;
  const page = recordPage((path, query) => {
    if (query.View === 'conversations') return [];
    if (query.UID === 1) return new Promise((resolve) => { finish = resolve; });
    if (++attempts === 1) return { status: 503 };
    return [message(2)];
  });
  const pending = page.selectRecordUser(user(1), 'a');
  await page.selectRecordUser(user(2), 'b');
  await page.$('#record-detail').children[0].onclick();
  finish({ status: 503 });
  await pending;
  assert.match(text(page.$('#record-detail')), /提问2/);
});

test('an unassigned thread is distinct from the complete user timeline', async () => {
  const queries = [];
  const page = recordPage((path, query) => {
    queries.push(query);
    return query.View === 'conversations' ? [{ Thread: '', First: 1, Latest: 2 }] : [];
  });
  await page.selectRecordUser(user(1));
  await page.$('#record-list').children[0].onclick();
  assert.equal(queries.at(-1).Thread, '');
  assert.equal(page.$('#record-all').attributes['aria-pressed'], 'false');
  await page.$('#record-all').onclick();
  assert.equal(page.$('#record-all').attributes['aria-pressed'], 'true');
  await chooseMode(page, '用户消息');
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
  await page.selectRecordUser(user(1), 'a');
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
  await chooseFirstUser(page);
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
