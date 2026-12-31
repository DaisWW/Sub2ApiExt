import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const source = ['methods', 'schedules'].map((name) => readFileSync(new URL(`./web/${name}.js`, import.meta.url), 'utf8')).join('\n');
const app = readFileSync(new URL('./web/app.js', import.meta.url), 'utf8');
const html = readFileSync(new URL('./web/index.html', import.meta.url), 'utf8');

function setup(items = []) {
  const requests = [], fields = new Map();
  function el(tag, attrs = {}, textContent = '') {
    return {
      ...attrs, tag, textContent, children: [], style: {}, validity: { valid: true },
      append(...nodes) { this.children.push(...nodes); },
      contains(node) { return this.children.some((child) => child.children?.includes(node)); },
      prepend(...nodes) { this.children.unshift(...nodes); },
      replaceChildren(...nodes) { this.children = nodes; this.value = nodes[0]?.value; },
      querySelectorAll(selector) {
        return this.children.flatMap((n) => n.tag === 'input' ? (selector === 'input' || n.checked ? [n] : []) : n.querySelectorAll?.(selector) || []);
      },
    };
  }
  const $ = (selector) => {
    assert.ok(html.includes('id="' + selector.slice(1) + '"'), selector);
    if (!fields.has(selector)) fields.set(selector, el('field'));
    return fields.get(selector);
  };
  $('#schedule-parallel').options = [1, 2, 3].map((value) => ({ value }));
  const account = { platform: 'openai', status: 'active', schedulable: true };
  const state = {
    groups: [{ id: 7, name: 'A', models: { openai: ['m-1'] } }, { id: 8, name: 'B', models: { openai: ['m-2'] } }],
    accounts: [{ ...account, id: 1, group_ids: [7, 8] }, { ...account, id: 2, group_ids: [8] },
      { ...account, id: 3, group_ids: [7], schedulable: false }, { ...account, id: 4, group_ids: [7], unsupported: '不支持' }],
    suite: { name: '未保存', questions: [{ name: '编辑中' }] },
  };
  const suites = [
    { name: '测试', questions: [{ id: 't', name: '文本', format: 'text' }, { id: 'h', name: '动画', format: 'html', prompt: '画图' }] },
    { name: '另一题组', questions: [{ id: 'j', name: '文本', format: 'json' }] },
  ];
  const context = vm.createContext({
    $, state, el, structuredClone, crypto, guard: (fn) => fn, notice() {}, confirm: () => true,
    platformLabels: {}, reasoningLabels: { low: '低', high: '高', max: '最高' },
    api: async (path, options) => {
      if (path === 'suites') return suites;
      if (options) requests.push([path, options.method, JSON.parse(options.body)]);
      return { items, id: options ? 'fixture' : undefined };
    }
  });
  const part = (from, to) => app.slice(app.indexOf('function ' + from), app.indexOf('function ' + to));
  vm.runInContext(app.slice(app.indexOf('const pendingOperations'), app.indexOf('function tab(')) + part('accountStatus(', 'visibleAccounts(') +
    part('selectedAccounts(', 'renderReasoning(') + source, context);
  const form = $('#schedule-form');
  const questions = () => $('#schedule-questions').querySelectorAll('input');
  return { context, $, requests, form, suites, questions, save: () => form.onsubmit({ preventDefault() {} }) };
}

test('schedule starts at the configured time and excludes the end', () => {
  const { schedulePreview } = setup().context;
  assert.deepEqual([...schedulePreview('08:00', '22:00', 120).times], ['08:00', '10:00', '12:00', '14:00', '16:00', '18:00', '20:00']);
  assert.deepEqual([...schedulePreview('09:15', '11:00', 55).times], ['09:15', '10:10']);
  for (const interval of [0, -1, 1.5, 1441]) assert.equal(schedulePreview('08:00', '22:00', interval).count, 0);
  assert.equal(schedulePreview('22:00', '08:00', 30).count, 0);
});

test('minute intervals keep the exact request count with a bounded preview', async () => {
  const { context, $, form } = setup();
  await context.loadSchedules();
  $('#schedule-start').value = '00:00';
  $('#schedule-end').value = '23:59';
  $('#schedule-interval').value = 1;
  form.oninput({ target: $('#schedule-interval') });
  assert.match($('#schedule-estimate').textContent, /1439 轮.*4317 次请求/);
  assert.deepEqual([...context.schedulePreview('00:00', '23:59', 1).times], ['00:00', '00:01', '00:02', '00:03', '00:04', '00:05', '00:06', '00:07', '…', '23:58']);
  assert.equal($('#schedule-times').children.length, 10);
});

test('defaults are off, use group models and estimate eligible unique accounts before saving', async () => {
  const { context, $, requests, save } = setup();
  await context.loadSchedules();
  assert.equal($('#schedule-enabled').checked, false);
  assert.equal($('#schedule-run').disabled, true);
  assert.equal($('#schedule-fp').checked, true);
  assert.match($('#schedule-estimate').textContent, /7 轮.*1 个可用账户.*21 次请求/);
  await save();
  const [path, method, { schedule }] = requests[0];
  assert.deepEqual([path, method, schedule.settings.models.openai], ['schedules', 'PUT', 'm-1']);
  assert.deepEqual(schedule.weekdays, [1, 2, 3, 4, 5, 6, 7]);
  assert.deepEqual(schedule.question_ids, []);
  assert.deepEqual([schedule.retry_count, schedule.retry_delay_seconds], [1, 60]);
  assert.ok(!('pelican' in schedule));
  $('#schedule-groups').children[0].children[0].checked = true;
  $('#schedule-form').oninput({ target: $('#schedule-groups').children[0].children[0] });
  assert.match($('#schedule-estimate').textContent, /2 个可用账户.*42 次请求/);
  await save();
  assert.deepEqual(requests[1][2].group_ids, [7, 8]);
});

test('saved question IDs and pinned model survive editing and manual check only uses saved settings', async () => {
  const plan = { group_id: 7, enabled: true, weekdays: [2], start: '09:00', end: '11:00', interval_minutes: 60,
    question_ids: ['h'],
    settings: { models: { openai: 'pinned' }, concurrency: 2, timeout_seconds: 90, max_tokens: 0, reasoning: 'max' } };
  const { context, $, form, requests, save } = setup([plan]);
  await context.loadSchedules();
  assert.match($('#schedule-estimate').textContent, /2 轮.*2 次请求/);
  assert.deepEqual($('#schedule-questions').querySelectorAll('input:checked').map((q) => q.value), ['h']);
  await $('#schedule-run').onclick();
  assert.deepEqual(requests[0], ['schedules/7/run', 'POST', {}]);
  $('#schedule-fp').checked = true;
  form.oninput({ target: $('#schedule-fp') });
  assert.equal($('#schedule-run').disabled, true);
  assert.match($('#schedule-estimate').textContent, /8 次请求/);
  await save();
  const saved = requests[1][2].schedule;
  assert.equal(saved.settings.models.openai, 'pinned');
  assert.deepEqual(saved.weekdays, [2]);
  assert.deepEqual(saved.question_ids, plan.question_ids);
  assert.equal(saved.settings.fingerprint.count, 3);
  assert.deepEqual([saved.retry_count, saved.retry_delay_seconds], [1, 60]);
});

test('a saved zero disables retries and survives editing and batch saves', async () => {
  const plan = { group_id: 7, enabled: true, weekdays: [1], start: '08:00', end: '22:00', interval_minutes: 120,
    retry_count: 0, retry_delay_seconds: 45, question_ids: ['h'],
    settings: { models: { openai: 'm-1' }, concurrency: 4, timeout_seconds: 1200, max_tokens: 0 } };
  const { context, $, form, requests, save } = setup([plan]);
  await context.loadSchedules();
  assert.equal(Number($('#schedule-retry-count').value), 0);
  assert.equal($('#schedule-retry-delay').disabled, true);
  assert.match($('#schedule-retry-hint').textContent, /不自动重试/);
  await save();
  const extra = $('#schedule-groups').children[0].children[0];
  extra.checked = true;
  form.oninput({ target: extra });
  await save();
  assert.deepEqual(requests.map(([, , body]) => [body.group_ids, body.schedule.retry_count, body.schedule.retry_delay_seconds]),
    [[[7], 0, 45], [[7, 8], 0, 45]]);
});

test('custom retries double the wait, validate delay and leave manual requests unchanged', async () => {
  const plan = { group_id: 7, enabled: true, weekdays: [1], start: '08:00', end: '22:00', interval_minutes: 120,
    retry_count: 3, retry_delay_seconds: 15, question_ids: ['h'],
    settings: { models: { openai: 'm-1' }, concurrency: 4, timeout_seconds: 1200, max_tokens: 0 } };
  const { context, $, form, requests, save } = setup([plan]);
  await context.loadSchedules();
  assert.match($('#schedule-retry-hint').textContent, /15、30、60 秒/);
  assert.match($('#schedule-estimate').textContent, /不含重试/);
  await $('#schedule-run').onclick();
  assert.deepEqual(requests[0], ['schedules/7/run', 'POST', {}]);
  const delay = $('#schedule-retry-delay');
  assert.match(html, /id="schedule-retry-delay" type="number" min="1" max="3600" required/);
  delay.value = '3601';
  delay.validity.valid = false;
  form.oninput({ target: delay });
  await save();
  assert.equal(requests.length, 1);
  delay.value = '3600';
  delay.validity.valid = true;
  $('#schedule-retry-count').value = '2';
  form.oninput({ target: delay });
  assert.match($('#schedule-retry-hint').textContent, /3600、7200 秒/);
  await save();
  const saved = requests[1][2].schedule;
  assert.deepEqual([saved.retry_count, saved.retry_delay_seconds], [2, 3600]);
});

test('estimate follows the expiry of a temporary limit during editing', async () => {
  const { context, $, form } = setup();
  const reset = Date.UTC(2026, 0, 2);
  context.state.accounts[0].rate_limit_reset_at = new Date(reset).toISOString();
  context.Date = class extends Date { static now() { return reset - 1; } };
  await context.loadSchedules();
  assert.match($('#schedule-estimate').textContent, /0 个可用账户/);
  context.Date = class extends Date { static now() { return reset; } };
  form.oninput({ target: $('#schedule-interval') });
  assert.match($('#schedule-estimate').textContent, /1 个可用账户/);
});

test('waiting retries count as pending and cannot trigger manual actions', async () => {
  const { context, $ } = setup();
  const run = { id: 'r', accounts: [{ id: 1, name: 'A', platform: 'openai' }], status: 'running', total: 1, done: 0,
    suite: { questions: [{ name: '题目', format: 'text' }] }, settings: { models: { openai: 'm-1' } } };
  const result = { id: 1, account_id: 1, question: 0, duration_ms: 800, status: 'waiting_retry' };
  Object.assign(context.state, { detail: { run, results: [result] }, tab: 'history', detailView: 'history', selectedRuns: { history: run.id },
    cache: new Map([[1, { status: 'running', answer: 'stale' }]]), resultLimit: 10 });
  Object.assign(context, { syncRoundFilter() {}, fingerprintRoundText: () => '', platformTone: () => 'openai',
    api: () => assert.fail('waiting results should not load stale responses') });
  $('#question-filter').value = '0';
  $('#results').dataset = {};
  vm.runInContext(app.slice(app.indexOf('const labels ='), app.indexOf('const reasoningLabels =')) +
    app.slice(app.indexOf('function isActiveRun('), app.indexOf('function refreshRuns(')) +
    app.slice(app.indexOf('function updateRetryAction('), app.indexOf('const previewPolicy =')) +
    app.slice(app.indexOf('function outputUsage('), app.indexOf('function fillCatalogFilters(')), context);
  await context.renderDetail();
  assert.deepEqual($('#result-counts').children.map((n) => n.children[0].textContent), ['1', '0', '0', '0']);
  assert.match($('#retry-run').textContent, /（0）/);
  assert.equal($('#retry-run').disabled, true);
  assert.equal(context.state.cache.size, 0);
  assert.match(JSON.stringify($('#results').children), /等待重试/);
  assert.doesNotMatch(JSON.stringify($('#results').children), /stale|标记|下载/);
});

test('deleted group can only disable the saved plan and cannot run', async () => {
  const plan = { group_id: 91, enabled: true, weekdays: [3], start: '08:30', end: '11:15', interval_minutes: 45,
    question_ids: ['h'],
    settings: { models: { openai: 'pinned' }, concurrency: 2, timeout_seconds: 90, max_tokens: 0, reasoning: 'max' } };
  const { context, $, requests, save } = setup([plan]);
  await context.loadSchedules();
  $('#schedule-group').value = plan.group_id;
  $('#schedule-group').onchange();
  assert.equal($('#schedule-enabled').disabled, true);
  assert.equal($('#schedule-copy').hidden, true);
  assert.equal($('#schedule-save').formNoValidate, true);
  await $('#schedule-run').onclick();
  $('#schedule-start').value = '09:00';
  await save();
  assert.deepEqual(requests, [['schedules', 'PUT', { group_ids: [91], schedule: { ...plan, enabled: false } }]]);
});

test('HTML, text and JSON share one cross-suite selection and submit only IDs', async () => {
  const { context, $, form, questions, save, requests } = setup();
  await context.loadSchedules();
  const inputs = questions();
  assert.deepEqual(inputs.map((q) => q.value), ['t', 'h', 'j']);
  $('#schedule-fp').checked = false;
  form.oninput({ target: $('#schedule-fp') });
  assert.equal($('#schedule-save').disabled, true);
  for (const target of inputs) {
    target.checked = true;
    form.oninput({ target });
  }
  assert.match($('#schedule-question-count').textContent, /3 题/);
  assert.match($('#schedule-estimate').textContent, /21 次请求/);
  $('#schedule-fp').checked = true;
  form.oninput({ target: $('#schedule-fp') });
  assert.match($('#schedule-estimate').textContent, /42 次请求/);
  await save();
  assert.deepEqual(requests[0][2].schedule.question_ids, ['t', 'h', 'j']);
  assert.ok(!JSON.stringify(requests).includes('画图'));
});

test('refresh gets the current library without replacing the editor draft', async () => {
  const { context, $, suites, questions } = setup();
  await context.loadSchedules();
  const draft = context.state.suite;
  suites.length = 0;
  await $('#schedule-refresh').onclick();
  assert.equal(questions().length, 0);
  assert.match($('#schedule-question-hint').textContent, /前往题库/);
  context.tab = (name) => assert.equal(name, 'library');
  $('#schedule-library').onclick();
  assert.equal(context.state.suite, draft);
  assert.equal(draft.questions[0].name, '编辑中');
  assert.equal($('#schedule-save').disabled, false);
});

test('missing references block execution and copying, allow pause or replacement', async () => {
  const plan = { group_id: 7, enabled: true, weekdays: [1], start: '08:00', end: '22:00', interval_minutes: 120,
    question_ids: ['h', 'gone'], settings: { models: { openai: 'm-1' }, concurrency: 4, timeout_seconds: 1200, max_tokens: 0 } };
  const { context, $, form, questions, requests, save } = setup([plan]);
  await context.loadSchedules();
  assert.match($('#schedule-estimate').textContent, /失效/);
  assert.equal($('#schedule-run').disabled, true);
  await $('#schedule-run').onclick();
  await save();
  assert.equal(requests.length, 0);
  $('#schedule-enabled').checked = false;
  form.oninput({ target: $('#schedule-enabled') });
  const extra = $('#schedule-groups').children[0].children[0];
  extra.checked = true;
  form.oninput({ target: extra });
  assert.equal($('#schedule-save').disabled, true);
  extra.checked = false;
  form.oninput({ target: extra });
  await save();
  assert.deepEqual(requests[0][2].schedule, { ...plan, enabled: false });
  const stale = questions().find((q) => q.value === 'gone');
  stale.checked = false;
  questions().find((q) => q.value === 'j').checked = true;
  form.oninput({ target: stale });
  assert.equal($('#schedule-save').formNoValidate, false);
  await save();
  assert.deepEqual(requests[1][2].schedule.question_ids, ['h', 'j']);
});

test('batch save confirms targets and rejects duplicate submits while pending', async () => {
  const { context, $, form, requests, save } = setup();
  await context.loadSchedules();
  const extra = $('#schedule-groups').children[0].children[0];
  extra.checked = true;
  form.oninput({ target: extra });
  context.confirm = (text) => { assert.match(text, /A、B/); return false; };
  await save();
  assert.equal(requests.length, 0);
  context.confirm = () => true;
  await Promise.all([save(), save()]);
  assert.equal(requests.length, 1);
  assert.equal(form.inert, false);
});

test('method picker supports cross-suite selection, bulk clear, paired costs and reloading', async () => {
  const { context, $, form, requests, questions, save, suites } = setup();
  context.state.benchmarks = [{ name: '生成推理', questions: [{ id: 'logic-01', benchmark: 'logic', format: 'text', name: '计数' }] }];
  context.state.accounts[1].group_ids.push(7);
  await context.loadSchedules();
  const groups = $('#schedule-questions').children;
  const toggle = (i) => groups[i].children[0].children[0].onclick({ preventDefault() {} });
  toggle(0);
  toggle(2);
  assert.deepEqual(questions().filter((q) => q.checked).map((q) => q.value), ['t', 'h', 'logic-01']);
  $('#schedule-met').checked = $('#schedule-swap').checked = true;
  form.oninput({ target: $('#schedule-met') });
  assert.equal($('#schedule-save').disabled, true);
  $('#schedule-reference').value = 1;
  form.oninput({ target: $('#schedule-reference') });
  assert.equal($('#schedule-save').disabled, false);
  assert.match($('#schedule-estimate').textContent, /154 次请求/);
  await save();
  const plan = requests[0][2].schedule;
  assert.equal(plan.settings.swap_low, 'low');
  assert.equal(plan.settings.met_reference_id, 1);
  const group = { id: 7, plan };
  context.editSchedule(group, new Map([[7, group]]), suites);
  assert.ok($('#schedule-met').checked && $('#schedule-swap').checked);
  assert.equal($('#schedule-reference').value, 1);
  assert.equal($('#schedule-run').disabled, false);
  $('#schedule-clear-questions').onclick();
  assert.equal($('#schedule-run').disabled, true);
  assert.equal($('#schedule-save').disabled, true);
  assert.equal(questions().filter((q) => q.checked).length, 0);
});

test('method rules separate fingerprint, open questions and graded probes', () => {
  const { context } = setup();
  const accounts = [{ platform: 'openai' }, { platform: 'openai' }];
  const estimate = (qs, settings) => context.methodEstimate(qs, settings, accounts);
  const plain = { format: 'text' }, graded = { ...plain, expected: 'ok' }, html = { format: 'html' };
  assert.equal(estimate([plain, graded, html], { met_reference_id: 1, reasoning: 'high', swap_low: 'low' }).requests, 8);
  const pair = { met_reference_id: 1, reasoning: 'high', swap_low: 'low' };
  const small = estimate([graded], pair);
  assert.equal(small.issue, '');
  assert.match(small.note, /MET.*SWAP.*8 道/);
  assert.equal(estimate(Array(8).fill(graded), pair).note, '');
  assert.match(estimate([html], { met_reference_id: 1 }).issue, /MET/);
  assert.match(estimate([plain], { swap_low: 'low' }).issue, /标准答案/);
  assert.match(estimate([{ benchmark: 'llmmap' }], {}).issue, /8 道题/);
  assert.match(estimate([graded], { swap_low: 'high', reasoning: 'low' }).issue, /推理强度/);
  accounts[0].model_metadata = { m: { supported_reasoning_levels: ['high'] } };
  assert.match(estimate([graded], { ...pair, models: { openai: 'm' } }).issue, /不支持低档/);
});

test('a missing MET reference can be paused without losing the original plan', async () => {
  const plan = { group_id: 7, enabled: true, weekdays: [1], start: '08:00', end: '22:00', interval_minutes: 120,
    question_ids: ['t'], settings: { models: { openai: 'm-1' }, met_reference_id: 98, concurrency: 4, timeout_seconds: 1200, max_tokens: 0 } };
  const { context, $, form, requests, save } = setup([plan]);
  await context.loadSchedules();
  assert.equal($('#schedule-run').disabled, true);
  assert.equal($('#schedule-save').disabled, true);
  assert.match($('#schedule-estimate').textContent, /对照账户/);
  $('#schedule-enabled').checked = false;
  form.oninput({ target: $('#schedule-enabled') });
  await save();
  assert.deepEqual(requests[0][2].schedule, { ...plan, enabled: false });
});

test('MET estimate skips groups without an active pair and deduplicates shared accounts', async () => {
  const plan = { group_id: 7, enabled: true, weekdays: [1], start: '08:00', end: '10:00', interval_minutes: 120,
    question_ids: ['t'], settings: { models: { openai: 'm-1' }, met_reference_id: 1 } };
  const { context, $, form, save, requests } = setup([plan]);
  const { accounts } = context.state;
  await context.loadSchedules();
  const estimate = () => $('#schedule-estimate').textContent;
  assert.match(estimate(), /0 个可用账户.*0 次请求.*MET.*跳过/);
  assert.equal($('#schedule-save').disabled, false);
  const extra = $('#schedule-groups').children[0].children[0];
  extra.checked = true;
  form.oninput({ target: extra });
  assert.match(estimate(), /2 个可用账户.*6 次请求.*MET.*跳过/);
  accounts[2].schedulable = true;
  form.oninput({ target: extra });
  assert.match(estimate(), /3 个可用账户.*9 次请求/);
  assert.doesNotMatch(estimate(), /跳过/);
  accounts[0].schedulable = false;
  form.oninput({ target: extra });
  assert.match(estimate(), /0 个可用账户.*0 次请求.*MET.*跳过/);
  await save();
  assert.equal(requests.length, 1);
});

test('MET batch save checks reference membership and a target in each group', async () => {
  const { context, $, form, save, requests, questions } = setup();
  context.state.accounts[2].group_ids = [];
  await context.loadSchedules();
  const extra = $('#schedule-groups').children[0].children[0];
  extra.checked = $('#schedule-met').checked = $('#schedule-enabled').checked = questions()[0].checked = true;
  form.oninput({ target: extra });
  $('#schedule-reference').value = 1;
  form.oninput({ target: $('#schedule-reference') });
  assert.equal($('#schedule-save').disabled, true);
  assert.match($('#schedule-estimate').textContent, /MET.*待测账户/);
  await save();
  assert.equal(requests.length, 0);
});
