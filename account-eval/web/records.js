'use strict';

const recordLabels = { success: '成功', failed: '失败', interrupted: '中断', unknown: '未知' };
const recordKinds = { continuation: '自动续跑', redacted: '已隐藏敏感输入', skipped: '未提取摘要', unassigned: '用户未确认，已隐藏输入' };
const recordDate = (ms) => new Date(ms).toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false });
const recordUser = (c) => c.UID ? (c.Username || '用户') + ' #' + c.UID : '未识别用户';
const recordThread = (c) => c.Thread ? '对话 ' + c.Thread.slice(0, 8) : '未归类请求';
let recordConfig, recordQuery = {}, recordVersion = 0, detailVersion = 0;
const recordPost = (data) => api('records/search', { method: 'POST', body: JSON.stringify(data) });

function recordSettings(cfg) {
  recordConfig = cfg;
  $('#record-enabled').checked = cfg.enabled;
  $('#record-days').value = cfg.days;
  const status = !cfg.enabled ? '记录已关闭' : cfg.connected ? '记录中' : '等待网关连接，请稍后刷新';
  $('#record-status').textContent = status + ' · 保留 ' + cfg.days + ' 天 · 仅管理员可见' + (cfg.dropped ? ' · 本次运行漏记 ' + cfg.dropped + ' 条' : '');
}

async function openRecords() {
  recordSettings(await api('records'));
  await searchRecords(0);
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

function clearRecords() {
  ++recordVersion;
  ++detailVersion;
  for (const id of ['record-list', 'record-pages', 'record-title', 'record-detail', 'detail-pages']) $('#' + id).replaceChildren();
}

async function searchRecords(page) {
  clearRecords();
  const version = recordVersion;
  const list = $('#record-list');
  list.replaceChildren(el('p', { class: 'hint' }, '正在查询…'));
  const groups = await recordPost({ ...recordQuery, Page: page });
  if (version !== recordVersion) return;
  list.replaceChildren();
  if (!groups.length) {
    list.append(el('p', { class: 'hint' }, '没有匹配的对话'));
    $('#record-detail').append(el('div', { class: 'empty' }, recordConfig.enabled ? '新请求结束后会在这里显示。可调整筛选条件或稍后刷新。' : '在「记录设置」中开启采集后，可在这里查看用户提问与请求结果。'));
    return;
  }
  for (const c of groups.slice(0, 40)) {
    const button = el('button', { class: 'record-item', 'aria-pressed': 'false' });
    button.append(el('strong', {}, recordUser(c)), el('small', {}, recordDate(c.Latest)), el('span', {}, c.Preview || recordThread(c)),
      el('small', {}, recordThread(c) + ' · 匹配 ' + c.Count + ' 次'), el('small', { class: c.Failures ? 'record-error' : '' }, c.Failures ? c.Failures + ' 次异常' : ''));
    button.onclick = guard(() => showConversation(c, button, 0));
    list.append(button);
  }
  pageButtons($('#record-pages'), page, groups.length > 40, searchRecords, '上一页', '下一页');
  await showConversation(groups[0], list.firstChild, 0);
}

function groupRequests(items, thread) {
  const groups = [];
  for (const item of items) {
    const previous = groups.at(-1);
    const first = previous?.[0];
    const continuation = item.Kind === 'continuation' && ['continuation', 'user', 'redacted'].includes(first?.Kind);
    if (thread && first && first.Turn === item.Turn && (item.Turn || continuation)) previous.push(item);
    else groups.push([item]);
  }
  return groups;
}

async function showConversation(c, button, page) {
  const version = ++detailVersion;
  for (const b of $('#record-list').children) b.setAttribute('aria-pressed', String(b === button));
  const detail = $('#record-detail');
  $('#record-title').replaceChildren(el('h2', {}, recordUser(c)), el('small', {}, recordThread(c)));
  $('#detail-pages').replaceChildren();
  detail.replaceChildren(el('p', { class: 'hint' }, '正在加载…'));
  const records = await recordPost({ UID: c.UID, Thread: c.Thread, Page: page });
  if (version !== detailVersion) return;
  detail.replaceChildren(el('p', { class: 'hint' }, c.Thread ? '按发送时间排列，每页最多 100 次请求。展开提问查看本页的自动续跑和重试。' : '请求缺少可靠对话标识，以下记录按时间独立展示。'));
  for (const group of groupRequests(records.slice(0, 100).reverse(), c.Thread)) {
    const first = group[0], last = group.at(-1);
    const row = el('details', { class: 'record-turn' }), head = el('summary');
    const prompt = group.find((r) => r.Preview)?.Preview || recordKinds[first.Kind] || '无摘要';
    const failures = group.filter((r) => ['failed', 'interrupted'].includes(r.Outcome)).length;
    head.append(el('small', {}, recordDate(first.Started) + ' · ' + (first.Model || '未知模型')), el('strong', {}, prompt),
      el('span', { class: 'record-' + last.Outcome }, (group.length > 1 ? '末次' : '') + recordLabels[last.Outcome] + ' · ' + group.length + ' 次请求' + (failures && group.length > 1 ? ' · ' + failures + ' 次异常' : '')));
    row.append(head);
    for (const r of group) {
      const meta = [recordDate(r.Started), recordLabels[r.Outcome], r.Status ? 'HTTP ' + r.Status : '无状态码', r.Duration + ' ms', r.Model, r.Account, r.KeyID ? (r.KeyName || 'Key') + ' #' + r.KeyID : '', r.Tokens ? r.Tokens + ' tokens' : '', r.Cost ? '$' + r.Cost.toFixed(5) : ''];
      const p = el('p', { class: 'hint' }, meta.filter(Boolean).join(' · '));
      if (r.Preview && r.Preview !== prompt) p.append(el('strong', {}, r.Preview));
      row.append(p);
    }
    detail.append(row);
  }
  pageButtons($('#detail-pages'), page, records.length > 100, (p) => showConversation(c, button, p), '更新请求', '更早请求');
}

$('#record-config').onclick = () => {
  const form = $('#record-settings');
  form.hidden = !form.hidden;
  $('#record-config').setAttribute('aria-expanded', String(!form.hidden));
};
$('#record-settings').onsubmit = guard(async (e) => {
  e.preventDefault();
  const days = Number($('#record-days').value), enabled = $('#record-enabled').checked;
  if (days < recordConfig.days && !confirm('将清理超过 ' + days + ' 天的输入和结果，清理后无法恢复。继续保存？')) return;
  recordSettings(await api('records', { method: 'PUT', body: JSON.stringify({ enabled, days }) }));
  notice('记录设置已保存，网关将在数秒内同步');
  await searchRecords(0);
});
$('#record-filters').onsubmit = guard(async (e) => {
  e.preventDefault();
  const { from, to, ...fields } = Object.fromEntries(new FormData(e.target));
  if (from && to && to < from) throw new Error('结束日期不能早于开始日期');
  const end = to && new Date(to + 'T00:00:00');
  recordQuery = { ...fields, Since: from ? Date.parse(from + 'T00:00:00') : 0, Until: end ? end.setDate(end.getDate() + 1) : 0 };
  await searchRecords(0);
});
$('#record-filters').onreset = guard(async () => { recordQuery = {}; await searchRecords(0); });
$('#record-refresh').onclick = guard(openRecords);
