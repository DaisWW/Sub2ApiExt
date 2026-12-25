'use strict';

const recordLabels = { success: '成功', failed: '失败', interrupted: '中断', unknown: '未知' };
const recordKinds = {
  user: '用户文本已识别',
  continuation: '自动续跑 · 没有新用户输入',
  redacted: '敏感输入已隐藏',
  skipped: '摘要未记录 · 旧记录原因不可追溯',
  unassigned: '旧记录原因不可追溯',
  skipped_too_large: '请求体超出 2 MiB 限制',
  skipped_unassigned: '已补回用户归属，原输入摘要未保留',
  skipped_busy: '采集缓冲繁忙',
  skipped_incomplete: '请求体未完整读取',
  skipped_encoding: '压缩格式不支持',
  skipped_decode: '请求体解压失败',
  skipped_invalid_json: '请求体不是有效 JSON',
  skipped_unrecognized: '输入格式暂不支持',
  skipped_no_text: '没有可提取的用户文本',
};
const recordDate = new Intl.DateTimeFormat('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false }).format;
const recordUser = (user) => user.UID ? (user.Username || '用户') + ' #' + user.UID : '未识别用户';
const recordThread = (thread) => thread ? '对话 ' + thread.slice(0, 8) : '未归类请求';
const recordPost = (data) => api('records/search', { method: 'POST', body: JSON.stringify(data) });
let recordConfig, selectedRecordUser, selectedConversation = null;
let settingsVersion = 0, userSearchVersion = 0, listVersion = 0, timelineVersion = 0;
let userSearchTimer, userOptions = [], activeUserOption = -1, timelineCursors = [null];

async function openRecords() {
  const version = timelineVersion;
  if (!await loadRecordSettings() || version !== timelineVersion) return;
  const users = await searchRecordUsers('', false);
  if (!users || version !== timelineVersion) return;
  const user = selectedRecordUser || users[0];
  if (user) await selectRecordUser(user, selectedConversation);
  else showRecordEmpty();
}

async function loadRecordSettings(options) {
  const version = ++settingsVersion;
  const cfg = await api('records', options);
  if (version !== settingsVersion) return false;
  setAccess(true);
  recordConfig = cfg;
  $('#record-enabled').checked = cfg.enabled;
  $('#record-days').value = cfg.days;
  const status = !cfg.enabled ? '记录已关闭' : cfg.connected ? '记录中' : '等待网关连接，请稍后刷新';
  $('#record-status').textContent = status + ' · 保留 ' + cfg.days + ' 天 · 仅管理员可见' + (cfg.dropped ? ' · 本次运行漏记 ' + cfg.dropped + ' 条' : '');
  return true;
}

function pageButtons(target, page, more, load, previous, next) {
  target.replaceChildren();
  if (!page && !more) return;
  const back = el('button', {}, previous), forward = el('button', {}, next);
  back.disabled = !page;
  forward.disabled = !more;
  back.onclick = guard(() => load(page - 1));
  forward.onclick = guard(() => load(page + 1));
  target.append(back, el('small', {}, '第 ' + (page + 1) + ' 页'), forward);
}

function closeUserOptions() {
  clearTimeout(userSearchTimer);
  $('#record-user-options').hidden = true;
  $('#record-user-search').setAttribute('aria-expanded', 'false');
  $('#record-user-search').removeAttribute('aria-activedescendant');
  activeUserOption = -1;
}

function clearRecords() {
  ++settingsVersion;
  ++userSearchVersion;
  ++listVersion;
  ++timelineVersion;
  clearTimeout(userSearchTimer);
  recordConfig = undefined;
  selectedRecordUser = undefined;
  selectedConversation = null;
  userOptions = [];
  timelineCursors = [null];
  $('#record-user-search').value = '';
  for (const id of ['record-user-options', 'record-list', 'record-pages', 'record-title', 'record-detail', 'detail-pages']) $('#' + id).replaceChildren();
  closeUserOptions();
}

function showRecordEmpty() {
  $('#record-title').replaceChildren(el('h2', {}, '请选择用户'));
  const hint = recordConfig?.enabled === false ? '在「记录设置」中开启采集后，可查看用户请求时间线。' : '保留期内还没有用户请求记录。';
  $('#record-detail').replaceChildren(el('div', { class: 'empty' }, hint));
}

async function searchRecordUsers(query, open = true) {
  const version = ++userSearchVersion;
  const target = $('#record-user-options');
  userOptions = [];
  activeUserOption = -1;
  $('#record-user-search').removeAttribute('aria-activedescendant');
  target.replaceChildren(el('p', { class: 'hint' }, '正在查找用户…'));
  target.hidden = !open;
  $('#record-user-search').setAttribute('aria-expanded', String(open));
  const users = await recordPost({ View: 'users', User: query });
  if (version !== userSearchVersion) return;
  userOptions = users.slice(0, 50);
  target.replaceChildren();
  for (const [i, user] of userOptions.entries()) {
    const button = el('button', { id: 'record-user-option-' + i, role: 'option', 'aria-selected': String(user.UID === selectedRecordUser?.UID) });
    button.append(el('span', {}, recordUser(user)));
    button.onclick = guard(() => selectRecordUser(user));
    target.append(button);
  }
  if (!users.length) target.append(el('p', { class: 'hint' }, '没有匹配的用户'));
  if (users.length > 50) target.append(el('p', { class: 'hint' }, '结果较多，请输入用户名或用户 ID 缩小范围。'));
  return userOptions;
}

async function selectRecordUser(user, conversation = null) {
  ++userSearchVersion;
  clearTimeout(userSearchTimer);
  selectedRecordUser = user;
  selectedConversation = conversation;
  $('#record-user-search').value = recordUser(user);
  closeUserOptions();
  timelineCursors = [null];
  await Promise.all([loadConversations(0), showTimeline(0)]);
}

async function loadConversations(page) {
  const version = ++listVersion;
  const uid = selectedRecordUser.UID;
  const unassigned = uid === 0;
  const target = $('#record-list');
  target.replaceChildren(el('p', { class: 'hint' }, '正在读取对话框…'));
  $('#record-pages').replaceChildren();
  const groups = await recordPost({ View: 'conversations', UID: uid, Page: page });
  if (version !== listVersion) return;
  target.replaceChildren();
  for (const c of groups.slice(0, 40)) {
    const button = el('button', { class: 'record-item', 'data-thread': c.Thread, 'aria-pressed': String(c.Thread === selectedConversation?.Thread) });
    button.append(el('strong', {}, c.Preview || recordThread(c.Thread)), el('small', {}, recordThread(c.Thread)),
      el('span', {}, '首次 ' + recordDate(c.First) + ' → 最近 ' + recordDate(c.Latest)),
      el('small', {}, c.Count + ' 次请求 · 失败/中断 ' + c.Failures),
      el('small', {}, `可关联费用 $${Number(c.Cost || 0).toFixed(5)} · ${Number(c.Tokens || 0).toLocaleString('zh-CN')} tokens`),
      el('small', { class: 'record-kind-summary' }, `${unassigned ? '用户未关联 · ' : ''}用户输入 ${c.UserInputs} · 自动续跑 ${c.Continuations} · 敏感隐藏 ${c.Redacted} · 未提取 ${c.Skipped}`));
    button.onclick = guard(() => selectConversation(c));
    target.append(button);
  }
  if (!groups.length) target.append(el('p', { class: 'hint' }, '保留期内没有对话'));
  pageButtons($('#record-pages'), page, groups.length > 40, loadConversations, '上一页', '下一页');
}

async function selectConversation(conversation) {
  selectedConversation = conversation;
  timelineCursors = [null];
  await showTimeline(0);
}

async function showTimeline(page) {
  const version = ++timelineVersion;
  const user = selectedRecordUser, conversation = selectedConversation;
  const unassigned = user.UID === 0;
  $('#record-all').setAttribute('aria-pressed', String(!conversation));
  for (const button of $('#record-list').querySelectorAll('[data-thread]')) button.setAttribute('aria-pressed', String(button.dataset.thread === conversation?.Thread));
  $('#record-title').replaceChildren(el('h2', {}, recordUser(user)), el('small', {}, conversation ? recordThread(conversation.Thread) : '全部对话'));
  $('#record-detail').replaceChildren(el('p', { class: 'hint' }, '正在加载时间线…'));
  $('#detail-pages').replaceChildren();
  const records = await recordPost({ UID: user.UID, Thread: conversation?.Thread, After: timelineCursors[page] });
  if (version !== timelineVersion) return;
  const visible = records.slice(0, 100);
  $('#record-detail').replaceChildren(el('p', { class: 'hint' }, '从早到晚 · 每页最多 100 次请求 · 带轮次 ID 的请求显示本轮总数，不合并无 ID 请求'));
  const totals = visible.reduce((count, record) => {
    count.requests++;
    count[record.Outcome] = (count[record.Outcome] || 0) + 1;
    return count;
  }, { requests: 0 });
  if (totals.requests) $('#record-detail').append(el('div', { class: 'record-summary' }, `本页 ${totals.requests} 次请求 · 成功 ${totals.success || 0} · 失败 ${totals.failed || 0} · 中断 ${totals.interrupted || 0}`));
  const reasons = new Map();
  for (const record of visible) {
    const reason = unassigned ? '用户未关联 · ' + (recordKinds[record.Kind] || '原因未知') : (recordKinds[record.Kind] || '记录类型未识别');
    reasons.set(reason, (reasons.get(reason) || 0) + 1);
  }
  if (reasons.size) $('#record-detail').append(el('p', { class: 'record-reason-summary' }, '本页分类 · ' + Array.from(reasons, ([reason, count]) => reason + ' ' + count).join(' · ')));
  if (!records.length) $('#record-detail').append(el('div', { class: 'empty' }, recordConfig?.enabled === false ? '保留期内没有请求记录。采集已关闭，可在「记录设置」中开启。' : '保留期内没有请求记录。'));
  const summarizedTurns = new Set();
  for (const record of visible) {
    const turnKey = record.Thread + '\u0000' + record.Turn;
    const summarizeTurn = record.Turn && record.TurnRequests && record.TurnKinds && !summarizedTurns.has(turnKey);
    if (summarizeTurn) summarizedTurns.add(turnKey);
    $('#record-detail').append(renderRecordEvent(record, summarizeTurn));
  }
  if (visible.length) {
    const last = visible.at(-1);
    timelineCursors[page + 1] = { Started: last.Started, ID: last.ID };
  }
  pageButtons($('#detail-pages'), page, records.length > 100, showTimeline, '更早请求', '后续请求');
}

function renderRecordEvent(record, summarizeTurn) {
  const row = el('article', { class: 'record-event', 'data-started': record.Started, 'data-id': record.ID });
  const header = el('div', { class: 'record-event-header' });
  header.append(el('time', { datetime: new Date(record.Started).toISOString() }, recordDate(record.Started)));
  if (record.Thread) {
    const button = el('button', { class: 'record-thread', title: record.Thread }, recordThread(record.Thread));
    button.onclick = guard(() => selectConversation({ Thread: record.Thread }));
    header.append(button);
  } else header.append(el('small', {}, '未归类请求'));
  if (summarizeTurn) header.append(el('small', { class: 'record-turn-summary' }, recordTurnSummary(record)));
  header.append(el('span', { class: 'record-' + record.Outcome }, recordLabels[record.Outcome] || '未知'));
  let kind = recordKinds[record.Kind] || '记录类型未识别';
  if (selectedRecordUser?.UID === 0) kind = '用户未关联 · ' + (recordKinds[record.Kind] || '原因未知') + ' · 输入及会话标识已隐藏';
  row.append(header, el('p', { class: 'record-prompt' }, record.Preview || kind));
  const meta = [record.Status ? 'HTTP ' + record.Status : '无状态码', record.Duration + ' ms', record.Model, record.Account,
    record.KeyID ? (record.KeyName || 'Key') + ' #' + record.KeyID : '', record.Tokens ? record.Tokens + ' tokens' : '',
    record.Cost ? '$' + record.Cost.toFixed(5) : ''];
  const detail = el('details');
  detail.append(el('summary', {}, '请求详情'), el('p', { class: 'hint' }, meta.filter(Boolean).join(' · ')));
  row.append(detail);
  return row;
}

function recordTurnSummary(record) {
  const labels = { user: '用户输入', continuation: '自动续跑', redacted: '敏感隐藏', unassigned: '未关联用户' };
  const skipped = Object.entries(record.TurnKinds).filter(([kind]) => kind.startsWith('skipped'));
  const parts = Object.entries(record.TurnKinds).filter(([kind]) => !kind.startsWith('skipped')).map(([kind, count]) => (labels[kind] || '其他') + ' ' + count);
  if (skipped.length) parts.push('未提取 ' + skipped.reduce((sum, [, count]) => sum + count, 0) + '（' + skipped.map(([kind, count]) => (recordKinds[kind] || '原因未知') + ' ' + count).join('、') + '）');
  return '本轮 ' + record.TurnRequests + ' 次请求 · ' + parts.join(' · ') + ' · 失败/中断 ' + record.TurnFailures;
}

function recordUserQuery() {
  const input = $('#record-user-search').value.trim();
  return selectedRecordUser && input === recordUser(selectedRecordUser) ? '' : input;
}
$('#record-user-search').onfocus = guard(() => searchRecordUsers(recordUserQuery()));
$('#record-user-search').oninput = () => {
  ++userSearchVersion;
  clearTimeout(userSearchTimer);
  userOptions = [];
  activeUserOption = -1;
  $('#record-user-search').removeAttribute('aria-activedescendant');
  $('#record-user-options').replaceChildren();
  userSearchTimer = setTimeout(guard(() => searchRecordUsers($('#record-user-search').value.trim())), 200);
};
$('#record-user-toggle').onclick = guard(async () => {
  if ($('#record-user-options').hidden) await searchRecordUsers(recordUserQuery());
  else closeUserOptions();
});
$('#record-user-search').onkeydown = guard(async (event) => {
  if (event.key === 'Escape') closeUserOptions();
  if (event.key === 'Enter' && activeUserOption >= 0 && !$('#record-user-options').hidden) {
    event.preventDefault();
    await selectRecordUser(userOptions[activeUserOption]);
  }
  if (['ArrowDown', 'ArrowUp'].includes(event.key) && userOptions.length && !$('#record-user-options').hidden) {
    event.preventDefault();
    const forward = event.key === 'ArrowDown';
    activeUserOption = activeUserOption < 0 ? (forward ? 0 : userOptions.length - 1) : (activeUserOption + (forward ? 1 : userOptions.length - 1)) % userOptions.length;
    const options = $('#record-user-options').children;
    for (const [i, option] of Array.from(options).entries()) option.classList.toggle('active', i === activeUserOption);
    $('#record-user-search').setAttribute('aria-activedescendant', 'record-user-option-' + activeUserOption);
    options[activeUserOption].scrollIntoView({ block: 'nearest' });
  }
});
$('.record-user-picker').addEventListener('focusout', (event) => { if (!$('.record-user-picker').contains(event.relatedTarget)) closeUserOptions(); });
document.addEventListener('pointerdown', (event) => { if (!$('.record-user-picker').contains(event.target)) closeUserOptions(); });
$('#record-all').onclick = guard(() => selectedRecordUser && selectConversation(null));
$('#record-config').onclick = () => {
  const form = $('#record-settings');
  form.hidden = !form.hidden;
  $('#record-config').setAttribute('aria-expanded', String(!form.hidden));
};
$('#record-settings').onsubmit = guard(async (event) => {
  event.preventDefault();
  if (!recordConfig) throw new Error('请先刷新记录设置');
  const days = Number($('#record-days').value), enabled = $('#record-enabled').checked;
  if (days < recordConfig.days && !confirm('将清理超过 ' + days + ' 天的输入和结果，清理后无法恢复。继续保存？')) return;
  if (!await loadRecordSettings({ method: 'PUT', body: JSON.stringify({ enabled, days }) })) return;
  notice('记录设置已保存，网关将在数秒内同步');
  if (selectedRecordUser) await selectRecordUser(selectedRecordUser, selectedConversation);
});
document.addEventListener('accessdenied', clearRecords);
const refreshRecords = guard(openRecords);
$('#record-refresh').onclick = refreshRecords;
$('#reconnect').onclick = refreshRecords;
document.addEventListener('DOMContentLoaded', refreshRecords);
