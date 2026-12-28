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
let recordConfig, selectedRecordUser, selectedThread, selectedGroup, recordGroups, recordMode = 'overview';
const messagePageSize = 40, requestPageSize = 100;
let settingsVersion = 0, userSearchVersion = 0, listVersion = 0, timelineVersion = 0;
let userSearchTimer, userOptions = [], activeUserOption = -1;

async function openRecords() {
  const version = timelineVersion;
  if (!await loadRecordSettings() || version !== timelineVersion) return;
  return refreshRecordUser();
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

function pageButtons(target, page, more, load) {
  target.replaceChildren();
  if (!page && !more) return;
  const back = el('button', {}, '上一页'), forward = el('button', {}, '下一页');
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
  recordConfig = undefined;
  selectedRecordUser = undefined;
  selectedThread = undefined;
  selectedGroup = undefined;
  recordGroups = undefined;
  recordMode = 'overview';
  userOptions = [];
  $('#record-user-search').value = '';
  for (const id of ['record-user-options', 'record-list', 'record-pages', 'record-title', 'record-context', 'record-detail', 'detail-pages']) $('#' + id).replaceChildren();
  closeUserOptions();
}

async function searchRecordUsers(query) {
  const version = ++userSearchVersion;
  const target = $('#record-user-options');
  userOptions = [];
  activeUserOption = -1;
  $('#record-user-search').removeAttribute('aria-activedescendant');
  target.replaceChildren(el('p', { class: 'hint' }, '正在查找用户…'));
  target.hidden = false;
  $('#record-user-search').setAttribute('aria-expanded', 'true');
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

function selectRecordUser(user, thread) {
  selectedRecordUser = user;
  selectedThread = thread;
  selectedGroup = undefined;
  recordMode = user?.UID === 0 ? 'raw' : thread === undefined ? 'overview' : 'messages';
  return refreshRecordUser();
}

function refreshRecordUser() {
  ++userSearchVersion;
  const page = selectedGroup?.page || 0;
  selectedGroup = undefined;
  recordGroups = undefined;
  $('#record-user-search').value = selectedRecordUser ? recordUser(selectedRecordUser) : '';
  $('#record-list-title').textContent = selectedRecordUser ? '对话列表' : '最近对话';
  $('#record-home').hidden = $('#record-all').hidden = !selectedRecordUser;
  closeUserOptions();
  return Promise.all([loadConversations(page), showTimeline()]);
}

// Keep the wording of the saved inputs. A greeting or a short confirmation
// should not replace an available task description.
function conversationFocus(c) {
  const clean = (s) => s.replace(/\s+/g, ' ').trim().replace(/^[a-z]:\\\S+\s+/i, '').replace(/^(请帮我|帮我|麻烦你)\s*/, '');
  const first = clean(c.Preview || '');
  const recent = (c.Recent || []).map(clean);
  if (!c.Thread) return { topic: '未归类消息', steps: recent.slice(0, 1) };
  if (c.UserInputs <= 3 && recent.length === c.UserInputs) recent.pop();
  const useful = (s) => s && !/^(你好|你是谁|继续|好[的吧]?|可以|嗯|是的|谢谢|ok|continue)[！。？!?.,，]*$/i.test(s);
  const parts = [...new Set([first, ...recent.reverse()].filter(useful))];
  const topic = parts[0] || first || (c.Redacted ? recordKinds.redacted : '没有可读发言');
  const label = topic.match(/^[【\[]([^】\]]+)[】\]]/)?.[1];
  const subject = label || (parts[0] && topic.length >= 5 && topic.length < 64 ? topic : '');
  return { topic, steps: parts.slice(1), subject };
}

const conversationDate = (c) => recordDate(c.LastInput || c.Latest).slice(0, -3);
const firstRecordHint = '保留期内最早的请求，实际创建时间可能更早';
const usageHint = '费用和 tokens 只统计已关联的用量，未匹配的请求仍计入请求数';

function conversationMeta(c) {
  const meta = el('small', { class: 'record-meta' });
  if (c.First != null) meta.append(el('time', { title: firstRecordHint }, '首次记录 ' + recordDate(c.First).slice(0, -3)));
  meta.append(el('b', { title: usageHint }, c.Count + ' 次请求 · ' + recordCost(c)));
  return meta;
}

function excerpt(text, limit) {
  const chars = Array.from(text);
  return chars.length > limit ? chars.slice(0, limit).join('') + '…' : text;
}

async function loadConversations(page) {
  const version = ++listVersion;
  const user = selectedRecordUser;
  const target = $('#record-list');
  target.replaceChildren(el('p', { class: 'hint' }, '正在读取对话…'));
  $('#record-pages').replaceChildren();
  let groups;
  try {
    groups = await recordPost(user ? { View: 'conversations', UID: user.UID, Page: page } : { View: 'activity' });
  } catch (error) {
    if (version !== listVersion) return;
    const retry = el('button', {}, '重新加载对话');
    retry.onclick = guard(() => loadConversations(page));
    target.replaceChildren(retry);
    if (recordMode === 'overview') $('#record-detail').replaceChildren(el('p', { class: 'hint' }, '对话读取失败，请重试。'));
    throw error;
  }
  if (version !== listVersion) return;
  recordGroups = (user ? groups.slice(0, 40) : groups).map((c) => ({ ...c, page, ...conversationFocus(c) }));
  target.replaceChildren();
  for (const c of user ? recordGroups : [...recordGroups].sort((a, b) => b.Latest - a.Latest)) {
    const button = el('button', { class: 'record-item', 'data-thread': c.Thread, 'aria-pressed': String(c.Thread === selectedThread), title: recordThread(c.Thread) });
    const count = (c.UserInputs || 0) + (c.Redacted || 0);
    button.append(el('strong', {}, user?.UID === 0 ? '未关联用户的请求' : c.topic));
    if (user && c.steps.length) button.append(el('span', {}, c.steps.at(-1)));
    const activity = (c.LastInput || !user ? '发言 ' : '请求 ') + conversationDate(c);
    button.append(el('small', {}, [user ? '' : recordUser(c), activity, user?.UID === 0 ? '' : count + ' 条发言'].filter(Boolean).join(' · ')), conversationMeta(c));
    button.onclick = guard(() => openConversation(c));
    target.append(button);
    if (c.Thread === selectedThread) button.scrollIntoView({ block: 'nearest', inline: 'nearest' });
  }
  if (!groups.length) target.append(el('p', { class: 'hint' }, '保留期内没有对话'));
  if (user) pageButtons($('#record-pages'), page, groups.length > 40, loadConversations);
  if (recordMode === 'overview') renderOverview();
  else renderConversationStats();
}

function openConversation(c) {
  if (selectedRecordUser) return selectConversation(c.Thread);
  return selectRecordUser({ UID: c.UID, Username: c.Username }, c.Thread);
}

function renderOverview() {
  const target = $('#record-detail');
  target.replaceChildren();
  target.scrollTop = 0;
  if (!recordGroups) {
    target.append(el('p', { class: 'hint' }, '正在加载…'));
    return;
  }
  if (!recordGroups.length) {
    const hint = selectedRecordUser ? '保留期内没有对话。' : '暂无可读发言，可从左侧搜索用户查看请求。';
    target.append(el('div', { class: 'empty' }, hint + (recordConfig?.enabled === false ? '采集已关闭，可在「记录设置」中开启。' : '')));
    return;
  }
  const sections = new Map();
  for (const c of recordGroups) {
    let section = sections.get(c.UID);
    if (!section) {
      section = el('section', { class: 'record-person' });
      if (!selectedRecordUser) {
        const person = el('button', { class: 'record-person-link' });
        person.append(el('strong', {}, recordUser(c)), el('span', {}, c.Threads + ' 个对话有正文 · 查看全部 ›'));
        person.onclick = guard(() => selectRecordUser({ UID: c.UID, Username: c.Username }));
        section.append(person);
      }
      target.append(section);
      sections.set(c.UID, section);
    }
    const item = el('button', { class: 'record-topic' });
    item.append(el('strong', {}, excerpt(c.topic, 42)), el('time', {}, (c.LastInput || !selectedRecordUser ? '最近发言 ' : '最近请求 ') + conversationDate(c)));
    if (c.steps.length) item.append(el('span', {}, (c.Thread ? '后续 · ' : '最近 · ') + c.steps.map((s) => excerpt(s, 32)).join(' → ')));
    item.append(conversationMeta(c));
    item.onclick = guard(() => openConversation(c));
    section.append(item);
  }
}

function selectConversation(thread) {
  selectedThread = thread;
  if (recordMode === 'overview') recordMode = 'messages';
  return showTimeline();
}

function renderTimelineTitle(user, thread) {
  const title = $('#record-title');
  if (!user) {
    title.replaceChildren(el('h2', {}, '大家最近在做什么'), el('small', {}, '摘自用户发言 · 最近 20 人，每人最多 3 个对话'));
    return;
  }
  const all = thread === undefined;
  $('#record-all').setAttribute('aria-pressed', String(all));
  for (const button of $('#record-list').querySelectorAll('[data-thread]')) {
    button.setAttribute('aria-pressed', String(button.dataset.thread === thread));
    if (button.dataset.thread === thread) button.scrollIntoView({ block: 'nearest', inline: 'nearest' });
  }
  title.replaceChildren(el('h2', {}, recordUser(user)), el('small', {}, all ? '全部对话' : thread ? '当前对话' : '未归类消息'));
  if (!user.UID) return;
  const modes = el('div', { class: 'record-modes' });
  for (const [label, mode] of [['对话概览', 'overview'], ['用户消息', 'messages'], ['全部请求', 'raw']]) {
    if (!all && mode === 'overview') continue;
    const button = el('button', { 'aria-pressed': String(recordMode === mode) }, label);
    button.onclick = guard(() => {
      recordMode = mode;
      return showTimeline();
    });
    modes.append(button);
  }
  title.append(modes);
}

function renderConversationStats() {
  const target = $('#record-context');
  target.replaceChildren();
  if (!selectedRecordUser) return;
  const unassigned = !selectedRecordUser.UID;
  const thread = unassigned ? '' : selectedThread;
  // The list can page independently of the open conversation.
  const c = recordGroups?.find((item) => item.Thread === thread) || (selectedGroup?.Thread === thread ? selectedGroup : undefined);
  selectedGroup = c;
  if (!c) return;
  const stats = el('details');
  stats.append(el('summary', {}, '统计明细'),
    el('p', {}, recordThread(c.Thread) + ' · 失败/中断 ' + c.Failures),
    el('p', {}, `${unassigned ? '用户未关联 · ' : ''}用户输入 ${c.UserInputs} · 自动续跑 ${c.Continuations} · 敏感隐藏 ${c.Redacted} · 未提取 ${c.Skipped}`));
  if (recordMode === 'messages' && c.Thread && c.steps.length) {
    const focus = el('div', { class: 'record-focus' });
    focus.append(el('strong', {}, excerpt(c.topic, 32)), el('span', {}, c.steps.map((s) => excerpt(s, 24)).join(' → ')));
    target.append(focus);
  }
  const totals = el('div', { class: 'record-totals', title: usageHint });
  if (!unassigned) totals.append(el('span', {}, ((c.UserInputs || 0) + (c.Redacted || 0)) + ' 条发言'));
  totals.append(el('strong', {}, '合计 ' + c.Count + ' 次请求 · ' + recordUsage(c)));
  if (c.Failures) totals.append(el('span', { class: 'record-failed' }, '失败/中断 ' + c.Failures));
  if (c.Skipped) totals.append(el('span', {}, c.Skipped + ' 次请求未提取到正文'));
  target.append(totals);
  if (c.First != null) target.append(el('time', { title: firstRecordHint }, '首次记录 ' + recordDate(c.First)));
  if (c.Latest != null) target.append(el('time', {}, '最近请求 ' + recordDate(c.Latest)));
  target.append(stats);
  if (c.subject && recordMode === 'messages') {
    for (const other of recordGroups.filter((item) => item !== c && item.subject === c.subject).slice(0, 2)) {
      const name = other.topic === c.topic ? other.steps.at(-1) || conversationDate(other) : other.topic;
      const link = el('button', { class: 'record-thread' }, '相关对话 · ' + name);
      link.onclick = guard(() => selectConversation(other.Thread));
      target.append(link);
    }
  }
}

function recordCursor({ Started, ID }) {
  return { Started, ID };
}

// Each list owns its cursors. Changing the timeline invalidates all its open details.
function loadRecordPages(target, pager, query, render) {
  const cursors = [null];
  const size = query.View === 'messages' ? messagePageSize : requestPageSize;
  async function load(page = 0) {
    if (!query.Message) ++timelineVersion;
    const version = timelineVersion;
    pager.replaceChildren();
    target.replaceChildren(el('p', { class: 'hint' }, '正在加载…'));
    let records;
    try {
      records = await recordPost({ ...query, After: cursors[page] });
    } catch (error) {
      if (version !== timelineVersion) return;
      const retry = el('button', {}, '重新加载');
      retry.onclick = guard(() => load(page));
      target.replaceChildren(retry);
      notice(error.message, true);
      return;
    }
    if (version !== timelineVersion) return;
    const more = records.length > size;
    if (more) cursors[page + 1] = recordCursor(records[size - 1]);
    target.replaceChildren();
    render(records.slice(0, size));
    pageButtons(pager, page, more, load);
    target.scrollTop = 0;
  }
  return load();
}

function showTimeline() {
  const user = selectedRecordUser;
  renderTimelineTitle(user, selectedThread);
  renderConversationStats();
  if (recordMode === 'overview') {
    ++timelineVersion;
    $('#detail-pages').replaceChildren();
    return renderOverview();
  }
  const target = $('#record-detail');
  const rawTimeline = recordMode === 'raw';
  const query = { View: rawTimeline ? undefined : 'messages', UID: user.UID, Thread: selectedThread };
  return loadRecordPages(target, $('#detail-pages'), query, (records) => {
    if (!records.length) {
      const hint = rawTimeline ? '保留期内没有请求记录。' : '保留期内未识别到用户消息，可在「全部请求」查看记录。';
      target.append(el('div', { class: 'empty' }, hint + (recordConfig?.enabled === false ? '采集已关闭，可在「记录设置」中开启。' : '')));
    } else if (rawTimeline) {
      renderRequestTimeline(target, records, user.UID === 0);
    } else {
      for (const message of records) target.append(renderMessage(message, user));
    }
  });
}

function renderMessage(message, user) {
  const row = el('article', { class: 'record-message', 'data-id': message.ID });
  const header = recordHeader(message);
  header.append(el('strong', {}, user.Username || recordUser(user)));
  const hidden = message.Kind === 'redacted';
  row.append(header, el('p', { class: hidden ? 'record-prompt muted' : 'record-prompt' }, hidden ? recordKinds.redacted : message.Preview || '未保留输入摘要'));
  const details = el('details');
  const summary = el('summary', { title: usageHint });
  summary.append(el('strong', {}, 'AI 回复'), el('span', {}, message.Count + ' 次请求'), el('span', {}, recordUsage(message)));
  if (message.Failed || message.Interrupted) summary.append(el('span', { class: 'record-failed' }, '失败/中断 ' + (message.Failed + message.Interrupted)));
  const breakdown = el('p', { class: 'record-breakdown' });
  const unknown = message.Count - message.Success - message.Failed - message.Interrupted;
  for (const [outcome, count] of [['success', message.Success], ['failed', message.Failed], ['interrupted', message.Interrupted], ['unknown', unknown]]) {
    if (count) breakdown.append(el('span', { class: 'record-' + outcome }, recordLabels[outcome] + ' ' + count));
  }
  details.append(summary, breakdown);
  const version = timelineVersion;
  details.ontoggle = guard(() => {
    if (!details.open || details.children.length > 2 || version !== timelineVersion) return;
    const body = el('div', { class: 'record-requests' }), pager = el('div', { class: 'row' });
    details.append(body, pager);
    const query = { View: 'requests', UID: user.UID, Message: recordCursor(message) };
    return loadRecordPages(body, pager, query, (records) => {
      if (!records.length) body.append(el('p', { class: 'hint' }, '请求记录已变化，请刷新。'));
      for (const record of records) body.append(renderMessageRequest(record));
    });
  });
  row.append(details);
  return row;
}

function recordOutcome(outcome) {
  return el('span', { class: 'record-' + outcome }, recordLabels[outcome] || '未知');
}

function renderMessageRequest(r) {
  const item = el('div', { class: 'record-request', 'data-id': r.ID });
  item.append(el('time', {}, recordDate(r.Started)), recordOutcome(r.Outcome),
    el('span', {}, recordKinds[r.Kind] || '记录类型未识别'), el('small', {}, requestMeta(r)));
  return item;
}

function renderRequestTimeline(target, records, unassigned) {
  const totals = { success: 0, failed: 0, interrupted: 0 };
  const reasons = new Map(), summarizedTurns = new Set();
  const rows = records.map((record) => {
    if (Object.hasOwn(totals, record.Outcome)) totals[record.Outcome]++;
    const reason = unassigned ? '用户未关联 · ' + (recordKinds[record.Kind] || '原因未知') : (recordKinds[record.Kind] || '记录类型未识别');
    reasons.set(reason, (reasons.get(reason) || 0) + 1);
    let summary;
    if (record.TurnKinds) {
      const key = record.Thread + '\u0000' + record.Turn;
      if (!summarizedTurns.has(key)) {
        summarizedTurns.add(key);
        summary = recordTurnSummary(record);
      }
    }
    const prompt = unassigned ? reason + ' · 输入及会话标识已隐藏' : record.Preview || reason;
    return renderRecordEvent(record, prompt, summary);
  });
  target.append(el('p', { class: 'hint' }, `从早到晚 · 每页最多 ${requestPageSize} 次请求 · 带轮次 ID 的请求显示本轮总数，不合并无 ID 请求`),
    el('div', { class: 'record-summary' }, `本页 ${records.length} 次请求 · 成功 ${totals.success} · 失败 ${totals.failed} · 中断 ${totals.interrupted}`),
    el('p', { class: 'record-reason-summary' }, '本页分类 · ' + Array.from(reasons, ([reason, count]) => reason + ' ' + count).join(' · ')), ...rows);
}

function recordHeader(record) {
  const header = el('div', { class: 'record-event-header' });
  header.append(el('time', { datetime: new Date(record.Started).toISOString() }, recordDate(record.Started)));
  if (selectedThread !== undefined) return header;
  if (record.Thread) {
    const group = recordGroups?.find((c) => c.Thread === record.Thread);
    const button = el('button', { class: 'record-thread', title: record.Thread }, group?.topic || recordThread(record.Thread));
    button.onclick = guard(() => selectConversation(record.Thread));
    header.append(button);
  } else header.append(el('small', {}, '未归类请求'));
  return header;
}

function recordCost(record) {
  return record.Cost || record.Tokens ? '$' + Number(record.Cost || 0).toFixed(5) : '费用待确认';
}

function recordUsage(record) {
  if (!record.Cost && !record.Tokens) return '费用待确认';
  return `可关联费用 ${recordCost(record)} · ${Number(record.Tokens || 0).toLocaleString('zh-CN')} tokens`;
}

function requestMeta(record) {
  const meta = [record.Status ? 'HTTP ' + record.Status : '无状态码', record.Duration + ' ms', record.Model, record.Account,
    record.KeyID ? (record.KeyName || 'Key') + ' #' + record.KeyID : '', record.Tokens ? record.Tokens + ' tokens' : '',
    record.Cost ? '$' + record.Cost.toFixed(5) : ''];
  return meta.filter(Boolean).join(' · ');
}

function renderRecordEvent(record, prompt, summary) {
  const row = el('article', { class: 'record-event', 'data-id': record.ID });
  const header = recordHeader(record);
  if (summary) header.append(el('small', { class: 'record-turn-summary' }, summary));
  header.append(recordOutcome(record.Outcome));
  row.append(header, el('p', { class: 'record-prompt' }, prompt));
  const detail = el('details');
  detail.append(el('summary', {}, '请求详情'), el('p', { class: 'hint' }, requestMeta(record)));
  row.append(detail);
  return row;
}

function recordTurnSummary(record) {
  const labels = { user: '用户输入', continuation: '自动续跑', redacted: '敏感隐藏', unassigned: '未关联用户' };
  const parts = [], skipped = [];
  let missing = 0;
  for (const [kind, count] of Object.entries(record.TurnKinds)) {
    if (kind.startsWith('skipped')) {
      missing += count;
      skipped.push((recordKinds[kind] || '原因未知') + ' ' + count);
    } else parts.push((labels[kind] || '其他') + ' ' + count);
  }
  if (missing) parts.push('未提取 ' + missing + '（' + skipped.join('、') + '）');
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
$('#record-home').onclick = guard(() => selectRecordUser());
$('#record-all').onclick = guard(() => {
  selectedThread = undefined;
  if (recordMode !== 'raw') recordMode = 'overview';
  return showTimeline();
});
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
  await refreshRecordUser();
});
document.addEventListener('accessdenied', clearRecords);
const refreshRecords = guard(openRecords);
$('#record-refresh').onclick = refreshRecords;
$('#reconnect').onclick = refreshRecords;
document.addEventListener('DOMContentLoaded', refreshRecords);
