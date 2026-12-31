'use strict';

function scheduleTimes(start, end, interval) {
  const minutes = (time) => Number(time.slice(0, 2)) * 60 + Number(time.slice(3));
  if (!start || !end || !Number.isInteger(interval) || interval < 1 || interval > 1440) return [];
  const times = [], stop = minutes(end);
  for (let t = minutes(start); t < stop; t += interval) {
    times.push(String(Math.floor(t / 60)).padStart(2, '0') + ':' + String(t % 60).padStart(2, '0'));
  }
  return times;
}

function scheduleQuestions(saved, suites) {
  const choices = [{ source: '默认', question: blankSuite().questions[0] }];
  if (saved) choices.unshift({ source: '已保存快照', question: saved });
  for (const suite of suites) {
    for (const question of suite.questions) {
      if (question.format === 'html') choices.push({ source: suite.name, question });
    }
  }
  return choices;
}

function scheduleMembers(accounts, groupIDs) {
  return accounts.filter((a) => !a.unsupported && a.group_ids.some((id) => groupIDs.includes(id)));
}

async function loadSchedules() {
  const form = $('#schedule-form'), status = $('#schedule-status'), picker = $('#schedule-group');
  if (form.inert) return;
  form.hidden = true;
  status.hidden = false;
  status.textContent = '正在读取检测计划…';
  form.inert = true;
  try {
    const { items } = await api('schedules');
    const plans = new Map(items.map((p) => [p.group_id, p]));
    const groups = state.groups.filter((g) => !g.disabled || plans.has(g.id));
    for (const id of plans.keys()) {
      if (!groups.some((g) => g.id === id)) groups.push({ id, name: '已删除分组 #' + id, disabled: true });
    }
    if (!groups.length) {
      status.textContent = '暂无可配置的启用分组。';
      return;
    }
    const selected = Number(picker.value);
    picker.replaceChildren();
    for (const g of groups) {
      const p = plans.get(g.id);
      const detail = p ? `${p.enabled ? '已启用' : '已停用'} · ${p.start}–${p.end} · 每 ${p.interval_minutes} 分钟` : '未设置';
      picker.append(el('option', { value: g.id }, `${g.name}${g.disabled ? '（主站不可用）' : ''} · ${detail}`));
    }
    picker.value = groups.some((g) => g.id === selected) ? selected : groups[0].id;
    picker.onchange = () => editSchedule(groups, plans, Number(picker.value));
    picker.onchange();
    status.hidden = true;
    form.hidden = false;
  } catch (error) {
    status.textContent = '读取计划失败，请刷新重试。';
    throw error;
  } finally { form.inert = false; }
}

function editSchedule(groups, plans, id) {
  const form = $('#schedule-form'), group = groups.find((g) => g.id === id), saved = plans.get(id);
  const settings = structuredClone(saved?.settings || { reasoning: 'max', concurrency: 4, timeout_seconds: 1200, max_tokens: 0 });
  const selections = new Map(Object.entries(settings.models || {}));
  const fp = settings.fingerprint || { count: 3, rounds: 1, parallel: 3 };
  const choices = scheduleQuestions(saved?.pelican, state.suites);
  const enabled = $('#schedule-enabled'), run = $('#schedule-run'), copy = $('#schedule-copy');
  enabled.checked = !!saved?.enabled && !group.disabled;
  enabled.disabled = !!group.disabled;
  run.disabled = !saved || !!group.disabled;
  $('#schedule-start').value = saved?.start || '08:00';
  $('#schedule-end').value = saved?.end || '22:00';
  $('#schedule-interval').value = saved?.interval_minutes || 120;
  $('#schedule-fp').checked = !saved || !!settings.fingerprint;
  $('#schedule-count').value = fp.count;
  $('#schedule-rounds').value = fp.rounds;
  $('#schedule-parallel').value = fp.parallel;
  $('#schedule-strict').checked = !!fp.strict;
  $('#schedule-pelican').checked = !saved || !!saved.pelican;
  $('#schedule-question').replaceChildren(...choices.map(({ source, question }, i) => el('option', { value: i }, source + ' · ' + question.name)));
  $('#schedule-concurrency').value = settings.concurrency;
  $('#schedule-timeout').value = settings.timeout_seconds;
  $('#schedule-max-tokens').value = settings.max_tokens;

  const days = $('#schedule-days'), extras = $('#schedule-groups');
  days.replaceChildren(el('legend', {}, '执行日期'));
  for (const [i, day] of [...'一二三四五六日'].entries()) {
    const label = el('label'), check = el('input', { type: 'checkbox', value: i + 1 });
    check.checked = !saved || saved.weekdays.includes(i + 1);
    label.append(check, '周' + day); days.append(label);
  }
  extras.replaceChildren();
  for (const g of groups.filter((g) => !g.disabled && g.id !== id)) {
    const label = el('label', { class: 'fp-check' });
    label.append(el('input', { type: 'checkbox', value: g.id }), g.name + (plans.has(g.id) ? '（已有计划）' : ''));
    extras.append(label);
  }
  copy.hidden = !!group.disabled || !extras.children.length;
  copy.open = false;
  const checked = (box) => [...box.querySelectorAll('input:checked')].map((n) => Number(n.value));
  const groupIDs = () => [id, ...checked(extras)];
  let accounts;
  function renderScope() {
    const ids = groupIDs(), scope = groups.filter((g) => !g.disabled && ids.includes(g.id));
    accounts = scheduleMembers(state.accounts, scope.map((g) => g.id));
    const openAI = accounts.filter((a) => ['openai', 'openai_compatible'].includes(a.platform));
    const reasoning = $('#schedule-reasoning');
    $('#schedule-reasoning-label').hidden = !openAI.length;
    reasoning.onchange = () => { settings.reasoning = reasoning.value; };
    renderModelFields('schedule-', accounts, scope, settings, selections, () => {
      const { levels } = fillReasoningLevels(reasoning, openAI, settings.models);
      if (levels.length) reasoning.prepend(el('option', { value: '' }, '上游默认'));
      reasoning.value = levels.includes(settings.reasoning) ? settings.reasoning : '';
    });
    $('#schedule-save').textContent = ids.length > 1 ? `保存到 ${ids.length} 个分组` : '保存设置';
    updateEstimate();
  }

  function readPlan() {
    const fingerprint = $('#schedule-fp').checked ? {
      count: Number($('#schedule-count').value), rounds: Number($('#schedule-rounds').value),
      parallel: Number($('#schedule-parallel').value), strict: $('#schedule-strict').checked
    } : null;
    const pelican = $('#schedule-pelican').checked ? choices[$('#schedule-question').value].question : null;
    return {
      enabled: enabled.checked, weekdays: checked(days), start: $('#schedule-start').value, end: $('#schedule-end').value,
      interval_minutes: Number($('#schedule-interval').value), pelican,
      settings: { models: settings.models, protocols: settings.protocols, fingerprint,
        reasoning: $('#schedule-reasoning-label').hidden ? settings.reasoning : $('#schedule-reasoning').value,
        concurrency: Number($('#schedule-concurrency').value), timeout_seconds: Number($('#schedule-timeout').value), max_tokens: Number($('#schedule-max-tokens').value) }
    };
  }

  function updateEstimate() {
    const count = Number($('#schedule-count').value), parallel = $('#schedule-parallel');
    for (const option of parallel.options) option.disabled = Number(option.value) > count;
    if (Number(parallel.value) > count) parallel.value = count;
    $('#schedule-strict').disabled = count !== 3;
    if (count !== 3) $('#schedule-strict').checked = false;
    const plan = readPlan(), f = plan.settings.fingerprint;
    $('#schedule-fp-options').hidden = $('#schedule-fp-options').disabled = !f;
    $('#schedule-pelican-options').hidden = !plan.pelican;
    $('#schedule-prompt').textContent = plan.pelican?.prompt || '';
    const times = scheduleTimes(plan.start, plan.end, plan.interval_minutes);
    const total = accounts.filter((a) => accountStatus(a) === 'active').length;
    const requests = times.length * total * ((f ? f.count * f.rounds : 0) + Number(!!plan.pelican));
    const issue = !plan.weekdays.length ? '请至少选择一天' : !times.length ? '开始时间须早于结束时间，间隔为 1–1440 分钟' :
      !f && !plan.pelican ? '请至少选择一个检测项目' : f && !$('#schedule-rounds').validity.valid ? '检测轮数应为 1–20 的整数' : '';
    $('#schedule-estimate').textContent = group.disabled ? '主站分组不可用，仅可停用原计划' : issue ||
      `${plan.enabled ? '' : '启用后 · '}每个执行日 ${times.length} 轮 · 当前 ${total} 个可用账户 · 约 ${requests} 次请求`;
    const visible = times.length > 10 ? [...times.slice(0, 8), '…', times.at(-1)] : times;
    $('#schedule-times').replaceChildren(...(issue || group.disabled ? [] : visible.map((t) => el('span', {}, t))));
    $('#schedule-save').disabled = !!issue;
  }
  form.oninput = (event) => {
    if (event.target === $('#schedule-group')) return;
    run.disabled = true;
    updateEstimate();
  };
  extras.onchange = renderScope;
  renderScope();
  form.onsubmit = guard(async (event) => {
    event.preventDefault();
    if (form.inert || $('#schedule-save').disabled) return;
    const ids = groupIDs();
    if (ids.length > 1 && !confirm(`将覆盖以下 ${ids.length} 个分组的计划和启用状态，确认保存？\n` + groups.filter((g) => ids.includes(g.id)).map((g) => g.name).join('、'))) return;
    form.inert = true;
    try {
      await api('schedules', { method: 'PUT', body: JSON.stringify({ group_ids: ids, schedule: group.disabled ? { ...saved, enabled: false } : readPlan() }) });
    } finally { form.inert = false; }
    notice('已保存检测设置');
    await loadSchedules();
  });
  run.onclick = guard(async () => {
    if (form.inert || run.disabled || !confirm(`立即按「${group.name}」已保存的设置运行一次？即使计划停用或不在执行时段，也会产生上游用量。`)) return;
    form.inert = true;
    try {
      await submitRun(`schedules/${id}/run`, {});
      notice('检测已提交，可在渠道监控或历史记录查看进度');
    } finally { form.inert = false; }
  });
}

$('#schedule-refresh').onclick = guard(loadSchedules);
