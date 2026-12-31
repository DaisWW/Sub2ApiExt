import { $, LatestRequest, api, escapeHTML as esc, formatMs, formatPct } from './shared.js';

const endpoint = '/api/v1/monitor/checks';
const clock = new Intl.DateTimeFormat('zh-CN', {
  timeZone: 'Asia/Shanghai', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit'
});
const time = (at) => clock.format(new Date(at));
const confidence = (value) => value == null ? '—' : formatPct(value * 100);
const statuses = { queued: '排队中', running: '执行中', completed: '已完成', failed: '请求失败', incomplete: '未完成', interrupted: '已中断', cancelled: '已取消', skipped: '已跳过' };
const verdicts = { match: '匹配', mismatch: '型号不同', unknown: '库内未收录', low: '低置信度', abnormal: '样本异常' };
const marks = { pass: '人工通过', fail: '人工未通过', review: '人工待复核' };

function resultState(result, valid) {
  if (result.status === 'queued' || result.status === 'running') return 'active';
  if (result.status === 'skipped') return 'skipped';
  if (result.status !== 'completed') return 'failed';
  return !valid || result.mark === 'fail' || result.mark === 'review' ? 'review' : 'complete';
}

function mergeState(left, right) {
  if (!left || left === right) return right;
  if (!right) return left;
  if (left === 'active' || right === 'active') return 'active';
  // 全部跳过才算跳过，部分跳过按未完成处理。
  if (left === 'failed' || right === 'failed' || left === 'skipped' || right === 'skipped') return 'failed';
  return 'review';
}

function questionsOf(account) {
  return account.questions ?? (account.pelican ? [{ ...account.pelican, name: 'HTML 题目', format: 'html' }] : []);
}

function questionState(q) {
  const usable = q.format === 'html' ? q.preview_id : q.characters > 0 && (q.format === 'text' || q.json_valid);
  return resultState(q, usable);
}

function accountSummary(account) {
  const { fingerprints = [], skipped } = account;
  const questions = questionsOf(account);
  let fpState;
  let matches = 0;
  let allMatched = fingerprints.length > 0;
  let elapsed = 0;
  for (const f of fingerprints) {
    const match = f.verdict === 'match';
    fpState = mergeState(fpState, resultState(f, match));
    elapsed += f.duration_ms || 0;
    if (match) matches++;
    if (!match || f.status !== 'completed') allMatched = false;
  }
  let questionsState;
  let completed = 0;
  for (const q of questions) {
    questionsState = mergeState(questionsState, questionState(q));
    elapsed += q.duration_ms || 0;
    if (q.status === 'completed') completed++;
  }
  const state = skipped ? 'skipped' : mergeState(fpState, questionsState) || 'skipped';
  return { state, fpState, questionsState, questions, completed, matches, allMatched, elapsed };
}

function fingerprintLabel(fp) {
  if (fp.status !== 'completed') return statuses[fp.status] || '未完成';
  return [verdicts[fp.verdict] || '仅排名', fp.leader].filter(Boolean).join(' · ');
}

function questionResult(q, index) {
  let label = esc(statuses[q.status] || '未完成');
  if (q.status === 'completed') {
    if (q.format === 'html') {
      label = q.preview_id ? `<button class="check-link" data-action="preview" data-index="${index}">查看预览</button>` : '无预览';
    } else {
      label = q.characters ? `${esc(q.characters)} 字符` : '无正文 · 0 字符';
      if (q.format === 'json') label += q.json_valid ? ' · JSON 可解析' : ' · JSON 无法解析';
    }
  }
  return label + (q.mark ? `<small>${esc(marks[q.mark])}</small>` : '');
}

function accountRow(a, { fpState, questionsState, questions, completed, matches, elapsed }) {
  const result = questions.length > 1 ? `已完成 ${completed}/${questions.length} 题`
    : questions.length ? `${esc(questions[0].name)}<br>${questionResult(questions[0], 0)}` : '—';
  const fps = a.fingerprints || [];
  const fingerprint = fps.length > 1 ? `${matches}/${fps.length} 轮匹配`
    : fps.length ? esc(fingerprintLabel(fps[0])) : '—';
  return `<tr data-account="${esc(a.account_id)}">
    <td><strong>${esc(a.name)}</strong><small>#${esc(a.account_id)}</small></td><td>${esc(a.model || '—')}</td>
    ${a.skipped ? `<td colspan="4" class="muted">已跳过 · ${esc(a.skipped)}</td>` : `
    <td class="check-${fpState || 'skipped'}">${fingerprint}</td>
    <td>${fps.length > 1 ? '分轮查看' : confidence(fps[0]?.probability)}</td>
    <td class="check-${questionsState || 'skipped'}">${result}</td>
    <td>${elapsed ? formatMs(elapsed) : '—'}</td>
    `}
    <td><button class="check-link" data-action="detail">详情</button></td>
  </tr>`;
}

function detail(a) {
  if (a.skipped) return `<p class="check-note">已跳过 · ${esc(a.skipped)}</p>`;
  const rounds = (a.fingerprints || []).map((f, i) => {
    const ranking = (f.ranking || []).slice(0, 5).map((c) => `<li>${esc(c.name)}
      <b>${c.probability == null ? '排名分 ' + Number(c.score).toFixed(2) : confidence(c.probability)}</b></li>`).join('');
    return `<article class="chart-panel">
      <p class="eyebrow">指纹识别 · 第 ${i + 1} 轮</p>
      <strong>${esc(fingerprintLabel(f))}</strong>
      <p>库内置信度 ${confidence(f.probability)}${f.samples ? ` · 有效样本 ${esc(f.used_outputs ?? 0)}/${esc(f.samples)}` : ''} · ${formatMs(f.duration_ms)}</p>
      ${ranking ? `<ol>${ranking}</ol>` : ''}${esc(marks[f.mark])}
    </article>`;
  });
  questionsOf(a).forEach((q, i) => rounds.push(`<article class="chart-panel">
    <p class="eyebrow">第 ${i + 1} 题 · ${esc(statuses[q.status])} · ${formatMs(q.duration_ms)}</p>
    <strong>${esc(q.name)}</strong>
    <p class="check-${questionState(q)}">${questionResult(q, i)}</p>
  </article>`));
  return `<div class="check-detail">${rounds.join('')}</div>`;
}

function renderGroup(g, round, open, model, status) {
  const all = round?.accounts || [];
  const rows = [];
  const counts = { active: 0, review: 0, failed: 0, skipped: 0, complete: 0 };
  let fingerprints = 0, matched = 0, questions = 0, completed = 0;
  for (const a of all) {
    const summary = accountSummary(a);
    counts[summary.state]++;
    if (summary.fpState) fingerprints++;
    if (summary.allMatched) matched++;
    questions += summary.questions.length;
    completed += summary.completed;
    if ((!model || model === a.model) && (!status || status === summary.state)) rows.push(accountRow(a, summary));
  }
  const { review, failed, skipped } = counts;
  const done = all.length - counts.active;
  const plan = g.enabled ? `${esc(g.start)}–${esc(g.end)} · 每 ${esc(g.interval_minutes)} 分钟${g.next_at ? ' · 下次 ' + time(g.next_at) : ''}` : '计划已停用';
  const rounds = (g.rounds || []).map((r) => `<option value="${esc(r.at)}"${r === round ? ' selected' : ''}>${time(r.at)}${r.manual ? ' · 手动' : ''}</option>`).join('');
  return `<details class="check-group" data-group="${esc(g.group_id)}"${open ? ' open' : ''}>
    <summary><span><strong>${esc(g.name)}</strong><small>${plan}</small></span>
      <span class="check-stats">
        ${g.question_error ? `<b class="check-failed">${esc(g.question_error)}</b>` : ''}
        ${round ? `<span>${time(round.at)}${round.manual ? ' · 手动' : ''}</span>` : '暂无记录'}
        ${all.length ? `<b>已结束 ${done}/${all.length}</b>` : ''}
        ${fingerprints ? `<span>指纹匹配 ${matched}/${fingerprints}</span>` : ''}
        ${questions ? `<span>题目完成 ${completed}/${questions}</span>` : ''}
        ${review ? `<b class="check-review">待复核 ${review}</b>` : ''}
        ${failed ? `<b class="check-failed">失败 ${failed}</b>` : ''}
        ${skipped ? `<span>跳过 ${skipped}</span>` : ''}
      </span>
    </summary>
    <div class="check-round select-wrap">
      <span>显示 ${rows.length} / ${all.length} 个账户</span>
      ${g.rounds?.length > 1 ? `<label>检测批次 <select>${rounds}</select></label>` : ''}
    </div>
    ${rows.length ? `<div class="check-table"><table>
      <thead><tr><th>账户</th><th>请求模型</th><th>指纹识别</th><th>库内置信度</th><th>题库检测</th><th>累计耗时</th><th>操作</th></tr></thead>
      <tbody>${rows.join('')}</tbody></table></div>`
    : `<p class="check-note">${all.length ? '没有符合筛选条件的账户' : round ? '本轮没有可检测的账户' : '当前没有检测记录'}</p>`}
  </details>`;
}

function options(select, entries, label) {
  const before = select.value;
  if (select.options?.length === entries.size + 1 && [...entries].every(([value, name], i) =>
    select.options[i + 1].value === value && select.options[i + 1].text === name)) return;
  select.replaceChildren(new Option(label, ''), ...Array.from(entries, ([value, name]) => new Option(name, value)));
  if (entries.has(before)) select.value = before;
}

export class ChecksPanel {
  #requests = new LatestRequest();
  #groups = [];
  #html = '';
  #selected = new Map();
  #open = new Map();

  constructor() {
    for (const key of ['Group', 'Model', 'Status']) $('#check' + key).addEventListener('change', () => this.#render());
    $('#checkDate').addEventListener('change', () => this.#changeDate());
    $('#latestChecks').addEventListener('click', () => {
      $('#checkDate').value = '';
      this.#changeDate();
    });
    $('#checkList').addEventListener('toggle', ({ target }) => {
      if (target.isConnected) this.#open.set(target.dataset.group, target.open);
    }, true);
    $('#checkList').addEventListener('change', ({ target }) => {
      this.#selected.set(target.closest('details').dataset.group, target.value);
      this.#render();
    });
    $('#checkList').addEventListener('click', ({ target }) => {
      if (!target.dataset.action) return;
      const group = this.#groups.find((g) => String(g.group_id) === target.closest('details').dataset.group);
      const round = this.#round(group);
      const account = round.accounts.find((a) => String(a.account_id) === target.closest('tr').dataset.account);
      if (target.dataset.action === 'preview') showPreview(group.group_id, round.at, account, target.dataset.index);
      else showDetail(group.group_id, round.at, account);
    });
    $('#closeCheck').addEventListener('click', () => $('#checkDialog').close());
    $('#checkDialog').addEventListener('close', () => {
      $('#checkContent').replaceChildren();
      $('#checkContent').onclick = null;
    });
  }

  #changeDate() {
    this.#groups = [];
    this.#selected.clear();
    this.#html = '';
    $('#checkList').replaceChildren();
    void this.load();
  }

  async load({ silent = false } = {}) {
    const date = $('#checkDate').value;
    if (silent && (document.hidden || $('#checkDialog').open || document.activeElement?.matches('#checksSection select, #checkDate'))) return;
    const id = this.#requests.begin();
    $('#latestChecks').setAttribute('aria-pressed', String(!date));
    if (!silent) $('#checkInfo').textContent = '正在读取检测结果…';
    try {
      const data = await api(endpoint + (date ? '?date=' + encodeURIComponent(date) : ''));
      if (!this.#requests.isCurrent(id)) return;
      this.#groups = data.groups || [];
      const models = new Map();
      for (const g of this.#groups) for (const r of g.rounds || []) {
        for (const a of r.accounts || []) if (a.model) models.set(a.model, a.model);
      }
      options($('#checkGroup'), new Map(this.#groups.map((g) => [String(g.group_id), g.name])), '全部分组');
      options($('#checkModel'), models, '全部模型');
      $('#checkInfo').textContent = `${date || '各组最新一轮'} · ${this.#groups.length} 个分组`;
      this.#render();
    } catch (error) {
      if (!this.#requests.isCurrent(id)) return;
      $('#checkInfo').textContent = error.message + (this.#groups.length ? '，显示上次读取结果' : '');
    }
  }

  #round(g) {
    return g.rounds?.find((r) => r.at === this.#selected.get(String(g.group_id))) || g.rounds?.[0];
  }

  #render() {
    const group = $('#checkGroup').value;
    const model = $('#checkModel').value;
    const status = $('#checkStatus').value;
    const groups = this.#groups.filter((g) => !group || String(g.group_id) === group);
    const html = groups.map((g, index) => renderGroup(g, this.#round(g),
      this.#open.get(String(g.group_id)) ?? index === 0, model, status)).join('') ||
      '<div class="empty-state">暂无定时检测计划</div>';
    if (html !== this.#html) $('#checkList').innerHTML = this.#html = html;
  }
}

function openDialog(at, a, title) {
  const dialog = $('#checkDialog');
  $('#checkTime').textContent = `${time(at)} · ${a.model || '—'}`;
  $('#checkTitle').textContent = `${a.name} · ${title}`;
  if (!dialog.open) dialog.showModal();
  return $('#checkContent');
}

function showPreview(groupID, at, a, index) {
  const q = questionsOf(a)[index];
  const content = openDialog(at, a, q.name + ' · 预览');
  const back = document.createElement('button');
  back.className = 'check-link';
  back.textContent = '返回账户详情';
  back.onclick = () => showDetail(groupID, at, a);
  const frame = document.createElement('iframe');
  frame.setAttribute('sandbox', 'allow-scripts');
  frame.referrerPolicy = 'no-referrer';
  frame.title = $('#checkTitle').textContent;
  frame.src = endpoint + '/preview/' + Number(q.preview_id);
  content.onclick = null;
  content.replaceChildren(back, frame);
}

function showDetail(groupID, at, a) {
  const content = openDialog(at, a, '账户详情');
  content.innerHTML = detail(a) + '<button class="check-link" data-action="history">查看该账户最近 20 次检测</button>';
  content.onclick = ({ target }) => {
    if (target.dataset.action === 'preview') showPreview(groupID, at, a, target.dataset.index);
    if (target.dataset.action === 'history') return showHistory(target, groupID, a.account_id);
  };
}

async function showHistory(target, groupID, accountID) {
  target.disabled = true;
  try {
    const data = await api(endpoint + '?group_id=' + groupID + '&account_id=' + accountID);
    if (!target.isConnected) return;
    const history = data.groups[0]?.rounds || [];
    const list = document.createElement('div');
    list.className = 'check-history';
    list.innerHTML = '<h3>最近检测</h3>' + history.map((r, index) => {
      const item = r.accounts[0];
      const label = item.skipped || (item.fingerprints || []).map(fingerprintLabel).join('、') || '—';
      const questions = questionsOf(item).map((q) => `${q.name} · ${statuses[q.status] || '未完成'}`);
      return `<button class="check-link" data-index="${index}"><span>${time(r.at)}</span>
        <span>${esc(item.model)}</span><span>${esc(label)}</span>
        <span>${esc(questions.join('、') || '—')}</span></button>`;
    }).join('');
    list.onclick = (event) => {
      const row = event.target.closest('button');
      if (!row) return;
      const selected = history[row.dataset.index];
      showDetail(groupID, selected.at, selected.accounts[0]);
    };
    target.replaceWith(list);
  } catch {
    target.disabled = false;
    target.textContent = '历史读取失败，点击重试';
  }
}
