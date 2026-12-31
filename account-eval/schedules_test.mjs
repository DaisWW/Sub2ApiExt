import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const source = readFileSync(new URL('./web/schedules.js', import.meta.url), 'utf8');
const app = readFileSync(new URL('./web/app.js', import.meta.url), 'utf8');
const html = readFileSync(new URL('./web/index.html', import.meta.url), 'utf8');

function setup(items = []) {
  const requests = [], fields = new Map();
  function el(tag, attrs = {}, textContent = '') {
    return {
      ...attrs, tag, textContent, children: [], validity: { valid: true },
      append(...nodes) { this.children.push(...nodes); },
      contains(node) { return this.children.some((child) => child.children?.includes(node)); },
      prepend(...nodes) { this.children.unshift(...nodes); },
      replaceChildren(...nodes) { this.children = nodes; this.value = nodes[0]?.value; },
      querySelectorAll() { return this.children.flatMap((child) => child.children.filter((n) => n.checked)); },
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
    suites: [{ name: '测试', questions: [{ name: '文本', format: 'text' }, { name: '动画', format: 'html', prompt: '画图' }] }],
  };
  const context = vm.createContext({
    $, state, el, structuredClone, crypto, guard: (fn) => fn, notice() {}, confirm: () => true,
    platformLabels: {}, reasoningLabels: { max: '最高' },
    api: async (path, options) => { if (options) requests.push([path, options.method, JSON.parse(options.body)]); return { items, id: options ? "fixture" : undefined }; }
  });
  const part = (from, to) => app.slice(app.indexOf('function ' + from), app.indexOf('function ' + to));
  vm.runInContext(app.slice(app.indexOf('const pendingOperations'), app.indexOf('function tab(')) + part('blankSuite(', 'editSuite(') + part('accountStatus(', 'visibleAccounts(') +
    part('selectedAccounts(', 'renderReasoning(') + source, context);
  const form = $('#schedule-form');
  return { context, $, requests, form, save: () => form.onsubmit({ preventDefault() {} }) };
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
  assert.match($('#schedule-estimate').textContent, /1439 轮.*5756 次请求/);
  assert.deepEqual([...context.schedulePreview('00:00', '23:59', 1).times], ['00:00', '00:01', '00:02', '00:03', '00:04', '00:05', '00:06', '00:07', '…', '23:58']);
  assert.equal($('#schedule-times').children.length, 10);
});

test('defaults are off, use group models and estimate eligible unique accounts before saving', async () => {
  const { context, $, requests, save } = setup();
  await context.loadSchedules();
  assert.equal($('#schedule-enabled').checked, false);
  assert.equal($('#schedule-run').disabled, true);
  assert.equal($('#schedule-question').children.length, 2);
  assert.match($('#schedule-estimate').textContent, /7 轮.*1 个可用账户.*28 次请求/);
  await save();
  const [path, method, { schedule }] = requests[0];
  assert.deepEqual([path, method, schedule.settings.models.openai], ['schedules', 'PUT', 'm-1']);
  assert.deepEqual(schedule.weekdays, [1, 2, 3, 4, 5, 6, 7]);
  assert.equal(schedule.pelican.name, '鹈鹕骑自行车');
  $('#schedule-groups').children[0].children[0].checked = true;
  $('#schedule-form').oninput({ target: $('#schedule-groups').children[0].children[0] });
  assert.match($('#schedule-estimate').textContent, /2 个可用账户.*56 次请求/);
  await save();
  assert.deepEqual(requests[1][2].group_ids, [7, 8]);
});

test('saved snapshot and pinned model survive editing and manual check only uses saved settings', async () => {
  const plan = { group_id: 7, enabled: true, weekdays: [2], start: '09:00', end: '11:00', interval_minutes: 60,
    pelican: { name: '原题', prompt: '原提示词', format: 'html' },
    settings: { models: { openai: 'pinned' }, concurrency: 2, timeout_seconds: 90, max_tokens: 0, reasoning: 'max' } };
  const { context, $, form, requests, save } = setup([plan]);
  await context.loadSchedules();
  assert.match($('#schedule-estimate').textContent, /2 轮.*2 次请求/);
  assert.equal($('#schedule-prompt').textContent, '原提示词');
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
  assert.deepEqual(saved.pelican, plan.pelican);
  assert.equal(saved.settings.fingerprint.count, 3);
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

test('deleted group can only disable the saved plan and cannot run', async () => {
  const plan = { group_id: 91, enabled: true, weekdays: [3], start: '08:30', end: '11:15', interval_minutes: 45,
    pelican: { name: '原题', prompt: '原提示词', format: 'html' },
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
