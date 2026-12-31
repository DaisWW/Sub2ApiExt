'use strict';

function schedulePreview(start, end, interval) {
  const minutes = (time) => Number(time.slice(0, 2)) * 60 + Number(time.slice(3));
  if (!start || !end || start >= end || !Number.isInteger(interval) || interval < 1 || interval > 1440) return { count: 0, times: [] };
  const first = minutes(start), count = Math.ceil((minutes(end) - first) / interval);
  const at = (index) => {
    const t = first + index * interval;
    return String(Math.floor(t / 60)).padStart(2, '0') + ':' + String(t % 60).padStart(2, '0');
  };
  const times = Array.from({ length: count > 10 ? 8 : count }, (_, i) => at(i));
  if (count > 10) times.push('…', at(count - 1));
  return { count, times };
}

function checkedValues(box) {
  return [...box.querySelectorAll('input:checked')].map((n) => Number(n.value));
}

async function loadSchedules() {
  const form = $('#schedule-form'), status = $('#schedule-status'), picker = $('#schedule-group');
  if (form.inert) return;
  form.hidden = true;
  status.hidden = false;
  status.textContent = '正在读取检测计划…';
  form.inert = true;
  try {
    const [{ items }, suites] = await Promise.all([api('schedules'), api('suites')]);
    const groups = new Map(state.groups.map((g) => [g.id, g]));
    for (const plan of items) {
      const id = plan.group_id;
      const group = groups.get(id) || { id, name: '已删除分组 #' + id, disabled: true };
      groups.set(id, { ...group, plan });
    }
    for (const g of groups.values()) if (g.disabled && !g.plan) groups.delete(g.id);
    if (!groups.size) {
      status.textContent = '暂无可配置的启用分组。';
      return;
    }
    const selected = Number(picker.value);
    picker.replaceChildren();
    for (const g of groups.values()) {
      const p = g.plan;
      const detail = p ? `${p.enabled ? '已启用' : '已停用'} · ${p.start}–${p.end} · 每 ${p.interval_minutes} 分钟` : '未设置';
      picker.append(el('option', { value: g.id }, `${g.name}${g.disabled ? '（主站不可用）' : ''} · ${detail}`));
    }
    picker.value = groups.has(selected) ? selected : groups.keys().next().value;
    picker.onchange = () => editSchedule(groups.get(Number(picker.value)), groups, suites);
    picker.onchange();
    status.hidden = true;
    form.hidden = false;
  } catch (error) {
    status.textContent = '读取计划失败，请刷新重试。';
    throw error;
  } finally { form.inert = false; }
}

function fillScheduleQuestions(suites, ids) {
  const box = $('#schedule-questions'), missing = new Set(ids);
  box.replaceChildren();
  box.scrollTop = 0;
  function addQuestion(list, id, name, format, checked) {
    const label = el('label', { class: 'fp-check' });
    const input = el('input', { type: 'checkbox', name: 'question_ids', value: id });
    input.checked = checked;
    label.append(input, name, el('small', {}, format));
    list.append(label);
  }
  for (const suite of suites) {
    const list = el('fieldset');
    list.append(el('legend', {}, suite.name));
    for (const q of suite.questions) addQuestion(list, q.id, q.name, q.format === 'text' ? '文本' : q.format.toUpperCase(), missing.delete(q.id));
    box.append(list);
  }
  $('#schedule-question-hint').textContent = suites.length ? '可跨题组多选，改题后下一轮生效。' : '暂无已保存的题目，请先前往题库保存题组。';
  if (missing.size) {
    const list = el('fieldset', { class: 'missing' });
    list.append(el('legend', {}, '题目已失效，取消勾选并保存即可移除'));
    for (const id of missing) addQuestion(list, id, id, '失效', true);
    box.prepend(list);
  }
  return missing;
}

function fillScheduleForm(group, groups) {
  const saved = group.plan, settings = saved?.settings;
  const fp = settings?.fingerprint || { count: 3, rounds: 1, parallel: 3 };
  const enabled = $('#schedule-enabled'), run = $('#schedule-run'), copy = $('#schedule-copy');
  enabled.checked = !!saved?.enabled && !group.disabled;
  enabled.disabled = !!group.disabled;
  $('#schedule-save').formNoValidate = !!group.disabled;
  run.disabled = !saved || !!group.disabled;
  $('#schedule-start').value = saved?.start || '08:00';
  $('#schedule-end').value = saved?.end || '22:00';
  $('#schedule-interval').value = saved?.interval_minutes || 120;
  $('#schedule-retry-count').value = saved?.retry_count ?? 1;
  $('#schedule-retry-delay').value = saved?.retry_delay_seconds ?? 60;
  $('#schedule-fp').checked = !saved || !!settings.fingerprint;
  $('#schedule-count').value = fp.count;
  $('#schedule-rounds').value = fp.rounds;
  $('#schedule-parallel').value = fp.parallel;
  $('#schedule-strict').checked = !!fp.strict;
  $('#schedule-concurrency').value = settings?.concurrency ?? 4;
  $('#schedule-timeout').value = settings?.timeout_seconds ?? 1200;
  $('#schedule-max-tokens').value = settings?.max_tokens ?? 0;

  const days = $('#schedule-days'), extras = $('#schedule-groups');
  days.replaceChildren(el('legend', {}, '执行日期'));
  for (const [i, day] of [...'一二三四五六日'].entries()) {
    const label = el('label'), check = el('input', { type: 'checkbox', value: i + 1 });
    check.checked = !saved || saved.weekdays.includes(i + 1);
    label.append(check, '周' + day); days.append(label);
  }
  extras.replaceChildren();
  for (const g of groups.values()) {
    if (g.disabled || g === group) continue;
    const label = el('label', { class: 'fp-check' });
    label.append(el('input', { type: 'checkbox', value: g.id }), g.name + (g.plan ? '（已有计划）' : ''));
    extras.append(label);
  }
  copy.hidden = !!group.disabled || !extras.children.length;
  copy.open = false;
}

function readScheduleForm(settings) {
  const fingerprint = $('#schedule-fp').checked ? {
    count: Number($('#schedule-count').value), rounds: Number($('#schedule-rounds').value),
    parallel: Number($('#schedule-parallel').value), strict: $('#schedule-strict').checked
  } : null;
  return {
    enabled: $('#schedule-enabled').checked, weekdays: checkedValues($('#schedule-days')), start: $('#schedule-start').value, end: $('#schedule-end').value,
    interval_minutes: Number($('#schedule-interval').value),
    retry_count: Number($('#schedule-retry-count').value), retry_delay_seconds: Number($('#schedule-retry-delay').value),
    question_ids: [...$('#schedule-questions').querySelectorAll('input:checked')].map((input) => input.value),
    settings: { models: settings.models, protocols: settings.protocols, fingerprint,
      reasoning: $('#schedule-reasoning-label').hidden ? settings.reasoning : $('#schedule-reasoning').value,
      concurrency: Number($('#schedule-concurrency').value), timeout_seconds: Number($('#schedule-timeout').value), max_tokens: Number($('#schedule-max-tokens').value) }
  };
}

function updateScheduleEstimate(plan, accounts) {
  const now = Date.now();
  let total = 0;
  for (const a of accounts) if (accountStatus(a, now) === 'active') total++;
  const f = plan.settings.fingerprint;
  const { count, times } = schedulePreview(plan.start, plan.end, plan.interval_minutes);
  const requests = count * total * ((f ? f.count * f.rounds : 0) + plan.question_ids.length);
  const issue = !plan.weekdays.length ? '请至少选择一天' : !count ? '开始时间须早于结束时间，间隔为 1–1440 分钟' :
    !$('#schedule-retry-delay').validity.valid ? '首次等待时间应为 1–3600 秒的整数' :
    plan.question_ids.length > 100 ? '每个计划最多选择 100 道题' :
    !f && !plan.question_ids.length ? '请勾选指纹识别或至少一道题' : f && !$('#schedule-rounds').validity.valid ? '检测轮数应为 1–20 的整数' : '';
  $('#schedule-estimate').textContent = issue ||
    `${plan.enabled ? '' : '启用后 · '}每个执行日 ${count} 轮 · 当前 ${total} 个可用账户 · 约 ${requests} 次请求${plan.retry_count ? '（不含重试）' : ''}`;
  $('#schedule-times').replaceChildren(...(issue ? [] : times.map((t) => el('span', {}, t))));
  $('#schedule-save').disabled = !!issue;
}

function editSchedule(group, groups, suites) {
  const form = $('#schedule-form'), run = $('#schedule-run'), save = $('#schedule-save'), extras = $('#schedule-groups');
  const saved = group.plan?.settings;
  const settings = { models: { ...saved?.models }, protocols: { ...saved?.protocols }, reasoning: saved?.reasoning ?? 'max' };
  const selections = new Map(Object.entries(settings.models));
  fillScheduleForm(group, groups);
  const missing = fillScheduleQuestions(suites, group.plan?.question_ids);
  if (missing.size) run.disabled = true;
  const selected = () => [group, ...checkedValues(extras).map((id) => groups.get(id))];
  let accounts;
  function renderScope() {
    const scope = selected().filter((g) => !g.disabled);
    const ids = new Set(scope.map((g) => g.id));
    accounts = state.accounts.filter((a) => !a.unsupported && a.group_ids.some((id) => ids.has(id)));
    const openAI = accounts.filter((a) => ['openai', 'openai_compatible'].includes(a.platform));
    const reasoning = $('#schedule-reasoning');
    $('#schedule-reasoning-label').hidden = !openAI.length;
    reasoning.onchange = () => { settings.reasoning = reasoning.value; };
    renderModelFields('schedule-', accounts, scope, settings, selections, () => {
      const { levels } = fillReasoningLevels(reasoning, openAI, settings.models);
      if (levels.length) reasoning.prepend(el('option', { value: '' }, '上游默认'));
      reasoning.value = levels.includes(settings.reasoning) ? settings.reasoning : '';
    });
    save.textContent = scope.length > 1 ? `保存到 ${scope.length} 个分组` : '保存设置';
  }

  function update() {
    const count = Number($('#schedule-count').value), parallel = $('#schedule-parallel');
    for (const option of parallel.options) option.disabled = Number(option.value) > count;
    if (Number(parallel.value) > count) parallel.value = count;
    $('#schedule-strict').disabled = count !== 3;
    if (count !== 3) $('#schedule-strict').checked = false;
    const delay = $('#schedule-retry-delay');
    if (Number($('#schedule-retry-count').value) === 0 && !delay.validity.valid) delay.value = group.plan?.retry_delay_seconds ?? 60;
    const plan = readScheduleForm(settings);
    delay.disabled = plan.retry_count === 0;
    const waits = Array.from({ length: plan.retry_count }, (_, i) => plan.retry_delay_seconds * 2 ** i);
    $('#schedule-retry-hint').textContent = delay.disabled ? '定时检测失败后不自动重试。' : delay.validity.valid ?
      `定时检测失败后，依次等待 ${waits.join('、')} 秒再重试。` : '';
    $('#schedule-fp-options').hidden = $('#schedule-fp-options').disabled = !plan.settings.fingerprint;
    $('#schedule-question-count').textContent = `题库 · 已选 ${plan.question_ids.length} 题`;
    const invalid = plan.question_ids.some((id) => missing.has(id));
    save.formNoValidate = !!group.disabled || invalid;
    if (!save.formNoValidate) return updateScheduleEstimate(plan, accounts);
    $('#schedule-estimate').textContent = group.disabled ? '主站分组不可用，仅可停用原计划' : '请移除失效题目后重新选题，也可单独停用原计划。';
    $('#schedule-times').replaceChildren();
    save.disabled = !group.disabled && (plan.enabled || selected().length > 1);
  }

  form.oninput = (event) => {
    if (event.target === $('#schedule-group')) return;
    run.disabled = true;
    if (extras.contains(event.target)) renderScope();
    update();
  };
  renderScope();
  update();
  form.onsubmit = guard(async (event) => {
    event.preventDefault();
    if (form.inert || save.disabled) return;
    const targets = selected();
    if (targets.length > 1 && !confirm(`将覆盖以下 ${targets.length} 个分组的计划和启用状态，确认保存？\n` + targets.map((g) => g.name).join('、'))) return;
    const schedule = save.formNoValidate ? { ...group.plan, enabled: false } : readScheduleForm(settings);
    form.inert = true;
    try {
      await api('schedules', { method: 'PUT', body: JSON.stringify({ group_ids: targets.map((g) => g.id), schedule }) });
    } finally { form.inert = false; }
    notice('已保存检测设置');
    await loadSchedules();
  });
  run.onclick = guard(async () => {
    if (form.inert || run.disabled || !confirm(`立即按「${group.name}」已保存的设置运行一次？即使计划停用或不在执行时段，也会产生上游用量。`)) return;
    form.inert = true;
    try {
      await submitRun(`schedules/${group.id}/run`, {});
      notice('检测已提交，可在渠道监控或历史记录查看进度');
    } finally { form.inert = false; }
  });
}

$('#schedule-refresh').onclick = guard(loadSchedules);
$('#schedule-library').onclick = () => tab('library');
