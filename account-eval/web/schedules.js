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
  $('#schedule-met').checked = !!settings?.met_reference_id;
  $('#schedule-swap').checked = !!settings?.swap_low;
  $('#schedule-low').value = settings?.swap_low || 'low';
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

function readScheduleForm(settings, questions) {
  const fingerprint = $('#schedule-fp').checked ? {
    count: Number($('#schedule-count').value), rounds: Number($('#schedule-rounds').value),
    parallel: Number($('#schedule-parallel').value), strict: $('#schedule-strict').checked
  } : null;
  return {
    enabled: $('#schedule-enabled').checked, weekdays: checkedValues($('#schedule-days')), start: $('#schedule-start').value, end: $('#schedule-end').value,
    interval_minutes: Number($('#schedule-interval').value),
    retry_count: Number($('#schedule-retry-count').value), retry_delay_seconds: Number($('#schedule-retry-delay').value),
    question_ids: questions.map((q) => q.id),
    settings: { ...methodSettings('schedule-'), models: settings.models, protocols: settings.protocols, fingerprint,
      reasoning: $('#schedule-reasoning-label').hidden ? settings.reasoning : $('#schedule-reasoning').value,
      concurrency: Number($('#schedule-concurrency').value), timeout_seconds: Number($('#schedule-timeout').value), max_tokens: Number($('#schedule-max-tokens').value) }
  };
}

function updateScheduleEstimate(plan, questions, accounts, groups) {
  const now = Date.now(), ref = plan.settings.met_reference_id;
  const active = accounts.filter((a) => accountStatus(a, now) === 'active');
  let total = active.length, invalidGroup = false, skipped = 0;
  if (ref) {
    const eligible = new Set();
    for (const group of groups) {
      const member = (a) => a.group_ids.includes(group.id);
      const members = accounts.filter(member);
      if (!members.some((a) => a.id === ref) || members.length < 2) invalidGroup = true;
      const ready = active.filter(member);
      if (ready.length < 2 || !ready.some((a) => a.id === ref)) skipped++;
      else for (const a of ready) eligible.add(a.id);
    }
    total = eligible.size;
  }
  const f = plan.settings.fingerprint;
  const { count, times } = schedulePreview(plan.start, plan.end, plan.interval_minutes);
  const methods = methodEstimate(questions, plan.settings, accounts);
  $('#schedule-method-note').textContent = methods.note;
  $('#schedule-method-note').hidden = !!methods.issue || !methods.note;
  const requests = count * total * methods.requests;
  const issue = !plan.weekdays.length ? '请至少选择一天' : !count ? '开始时间须早于结束时间，间隔为 1–1440 分钟' :
    !$('#schedule-retry-delay').validity.valid ? '首次等待时间应为 1–3600 秒的整数' :
    f && !$('#schedule-rounds').validity.valid ? '检测轮数应为 1–20 的整数' :
    invalidGroup ? 'MET 每组都需要同一对照账户和至少一个待测账户' : methods.issue;
  $('#schedule-estimate').textContent = issue ||
    `${plan.enabled ? '' : '启用后 · '}每个执行日 ${count} 轮 · 当前 ${total} 个可用账户 · 约 ${requests} 次请求${plan.retry_count ? '（不含重试）' : ''}` +
    (skipped ? `。MET 暂时无法配对，当前将跳过 ${skipped} 个分组` : '');
  $('#schedule-times').replaceChildren(...(issue ? [] : times.map((t) => el('span', {}, t))));
  $('#schedule-save').disabled = !!issue;
  return issue;
}

function editSchedule(group, groups, suites) {
  const form = $('#schedule-form'), run = $('#schedule-run'), save = $('#schedule-save'), extras = $('#schedule-groups');
  const saved = group.plan?.settings;
  const settings = { models: { ...saved?.models }, protocols: { ...saved?.protocols }, reasoning: saved?.reasoning ?? 'max' };
  const selections = new Map(Object.entries(settings.models));
  fillScheduleForm(group, groups);
  let dirtyPlan = false;
  const missing = fillQuestions('schedule-', [...suites, ...(state.benchmarks || [])], group.plan?.question_ids, () => { dirtyPlan = run.disabled = true; update(); });
  let reference = saved?.met_reference_id;
  if (missing.size) run.disabled = true;
  const selected = () => [group, ...checkedValues(extras).map((id) => groups.get(id))];
  let accounts;
  function renderScope() {
    const scope = selected().filter((g) => !g.disabled);
    const ids = new Set(scope.map((g) => g.id));
    accounts = state.accounts.filter((a) => !a.unsupported && a.group_ids.some((id) => ids.has(id)));
    fillReferences('schedule-', accounts.filter((a) => scope.every((g) => a.group_ids.includes(g.id))), reference);
    $('#schedule-reference').onchange = () => { reference = $('#schedule-reference').value; };
    const openAI = accounts.filter((a) => ['openai', 'openai_compatible'].includes(a.platform));
    const reasoning = $('#schedule-reasoning');
    $('#schedule-reasoning-label').hidden = !openAI.length;
    reasoning.onchange = () => { settings.reasoning = reasoning.value; };
    renderModelFields('schedule-', accounts, scope, settings, selections, () => {
      const { levels } = fillReasoningLevels(reasoning, openAI, settings.models);
      if (levels.length) reasoning.prepend(el('option', { value: '' }, '上游默认'));
      reasoning.value = levels.includes(settings.reasoning) ? settings.reasoning : '';
      update();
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
    const questions = pickedQuestions('schedule-');
    $('#schedule-only').disabled = !questions.length;
    const plan = readScheduleForm(settings, questions);
    if (plan.settings.fingerprint) $('#schedule-fp-summary').textContent = fingerprintSummary(plan.settings.fingerprint);
    const status = $('#schedule-plan-state');
    status.textContent = group.disabled ? '分组已停用' : !group.plan ? '尚未保存计划' :
      (group.plan.enabled ? '已启用' : '已停用') + ' · 北京时间 ' + group.plan.start + ' – ' + group.plan.end;
    if (dirtyPlan && !group.disabled) status.textContent += ' · 有未保存的修改';
    status.className = 'plan-state ' + (group.disabled || dirtyPlan ? 'warn' : group.plan?.enabled ? 'good' : '');
    delay.disabled = plan.retry_count === 0;
    const waits = Array.from({ length: plan.retry_count }, (_, i) => plan.retry_delay_seconds * 2 ** i);
    $('#schedule-retry-hint').textContent = delay.disabled ? '定时检测失败后不自动重试。' : delay.validity.valid ?
      `定时检测失败后，依次等待 ${waits.join('、')} 秒再重试。` : '';
    $('#schedule-fp-options').hidden = $('#schedule-fp-options').disabled = !plan.settings.fingerprint;
    $('#schedule-question-count').textContent = `题库 · 已选 ${plan.question_ids.length} 题`;
    const invalid = plan.question_ids.some((id) => missing.has(id)) ||
      (!!saved?.met_reference_id && plan.settings.met_reference_id === 0);
    save.formNoValidate = !!group.disabled || invalid;
    if (!save.formNoValidate) {
      const issue = updateScheduleEstimate(plan, questions, accounts, selected());
      if (!issue) return;
      run.disabled = true;
      if (!group.plan?.enabled || plan.enabled || selected().length > 1) return;
      save.formNoValidate = true;
      save.disabled = false;
      $('#schedule-estimate').textContent += '。本次仅停用原计划。';
      return;
    }
    run.disabled = true;
    $('#schedule-method-note').hidden = true;
    $('#schedule-estimate').textContent = group.disabled ? '主站分组不可用，仅可停用原计划' : '请更新失效的题目或对照账户，也可单独停用原计划。';
    $('#schedule-times').replaceChildren();
    save.disabled = !group.disabled && (plan.enabled || selected().length > 1);
  }

  form.oninput = (event) => {
    if (event.target === $('#schedule-group')) return;
    dirtyPlan = run.disabled = true;
    if (extras.contains(event.target)) renderScope();
    else update();
  };
  renderScope();
  form.onsubmit = guard(async (event) => {
    event.preventDefault();
    if (form.inert || save.disabled) return;
    const targets = selected();
    if (targets.length > 1 && !confirm(`将覆盖以下 ${targets.length} 个分组的计划和启用状态，确认保存？\n` + targets.map((g) => g.name).join('、'))) return;
    const schedule = save.formNoValidate ? { ...group.plan, enabled: false } : readScheduleForm(settings, pickedQuestions('schedule-'));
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
