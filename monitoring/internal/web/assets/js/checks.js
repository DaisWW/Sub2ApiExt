import { $, LatestRequest, api, escapeHTML as esc, formatMs, formatPct } from './shared.js';

const endpoint = '/api/v1/monitor/checks';
const timeOptions = {
  timeZone: 'Asia/Shanghai', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit'
};
const clock = new Intl.DateTimeFormat('zh-CN', timeOptions);
const time = (at) => clock.format(new Date(at));
const requestClock = new Intl.DateTimeFormat('zh-CN', { ...timeOptions, second: '2-digit' });
const requestTime = (at) => requestClock.format(new Date(at));
const confidence = (value) => value == null ? '—' : formatPct(value * 100);
const confidenceThreshold = 0.75;
const statuses = { queued: '排队中', running: '执行中', completed: '已完成', failed: '请求失败', incomplete: '未完成', interrupted: '已中断', cancelled: '已取消', skipped: '已跳过' };
const verdicts = { match: '匹配', mismatch: '型号不同', unknown: '库内未收录', low: '低置信度', abnormal: '样本异常' };
const marks = { pass: '人工通过', fail: '人工未通过', review: '人工待复核' };

function resultState(result, valid) {
  if (result.status === 'queued' || result.status === 'running' || result.status === 'waiting_retry') return 'active';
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
  return resultState(q, usable && (q.trial || q.correct !== false));
}

function accountSummary(account) {
  const { fingerprints = [], skipped } = account;
  const questions = questionsOf(account);
  let fpState;
  let matches = 0;
  let different = 0;
  let elapsed = 0;
  for (const f of fingerprints) {
    const match = f.status === 'completed' && f.verdict === 'match';
    fpState = mergeState(fpState, resultState(f, match));
    elapsed += f.duration_ms || 0;
    if (match) matches++;
    else if (fingerprints.length > 1 && fingerprintComparison(f, account.model).different) different++;
  }
  let questionsState;
  let completed = 0;
  for (const q of questions) {
    questionsState = mergeState(questionsState, questionState(q));
    elapsed += q.duration_ms || 0;
    if (q.status === 'completed') completed++;
  }
  const state = skipped ? 'skipped' : mergeState(fpState, questionsState) || 'skipped';
  return { account, state, fpState, questionsState, questions, completed, matches, different, elapsed };
}

function retryLabel({ status, attempts, next_retry_at }) {
  if (status === 'waiting_retry') return '等待重试' + (next_retry_at ? ' · ' + requestTime(next_retry_at) : '');
  if (!attempts?.length) return '';
  if (status === 'running') return '重试中';
  if (status === 'queued') return '重试排队中';
  if (status === 'completed' && attempts.length > 1) return '重试成功';
  return status === 'failed' || status === 'incomplete' ? '最终失败' : '';
}

function statusLabel(item) {
  return retryLabel(item) || statuses[item.status] || '未完成';
}

function retryNotes(items) {
  const notes = new Set();
  for (const item of items) {
    const label = retryLabel(item);
    if (label) notes.add(label);
  }
  return notes.size ? `<small>${esc([...notes].join('、'))}</small>` : '';
}

function attemptsDetail(item) {
  const total = '累计耗时 ' + formatMs(item.duration_ms);
  if (!item.attempts?.length) return `<small>${total}</small>`;
  return `<details class="check-attempts"><summary>${item.attempts.length} 次尝试 · ${total}</summary>
    <ol>${item.attempts.map((step) => `<li>${requestTime(step.at)} · ${esc(statuses[step.status] || '未完成')} · ${formatMs(step.duration_ms)}${step.reason ? ' · ' + esc(step.reason) : ''}</li>`).join('')}</ol>
  </details>`;
}

function reference({ previous }) {
  if (!previous) return '';
  const fingerprint = previous.skipped || (previous.fingerprints || []).map((fp) => {
    const { first, different } = fingerprintComparison(fp, previous.model);
    const label = fingerprintLabel(fp, different);
    return first ? label + ' · ' + first : label;
  }).join('、');
  const questions = questionsOf(previous).map((q) => `${q.name} · ${statusLabel(q)}`).join('、');
  const label = [previous.model, fingerprint, questions].filter(Boolean).join(' · ');
  return `<small class="check-previous">上轮参考 · ${time(previous.at)} · ${esc(label || '暂无结果')}</small>`;
}

function fingerprintComparison(fp, model) {
  if (fp.status !== 'completed') return { target: model };
  const first = fp.leader;
  if (fp.verdict === 'unknown' || fp.verdict === 'abnormal') return { target: model, first };
  // Older evaluators only identify the target through a match or the published top five.
  const ranked = !fp.target_model && first !== model && (fp.verdict === 'low' || fp.verdict === 'mismatch')
    ? fp.ranking?.find((c) => c.name === model) : null;
  const known = fp.target_model || (fp.verdict === 'match' && first) || ranked?.name;
  const target = known || model;
  const different = fp.verdict === 'mismatch' || (fp.verdict === 'low' && first && known && first !== known);
  const same = !different && first && first === target;
  const probability = fp.target_probability ?? (same ? fp.probability : ranked?.probability);
  return { target, first, same, different, probability };
}

function fingerprintLabel(fp, different) {
  if (fp.status !== 'completed') return statusLabel(fp);
  return [retryLabel(fp), different && fp.verdict === 'low' && verdicts.mismatch,
    verdicts[fp.verdict] || '仅排名'].filter(Boolean).join(' · ');
}

function fingerprintFacts(fp, model) {
  const { target, first, same, different, probability } = fingerprintComparison(fp, model);
  const tone = different ? 'mismatch' : resultState(fp, fp.verdict === 'match');
  const score = (name, value) => `<span>${esc(name || '—')}</span><b>${confidence(value)}</b>`;
  return `${model && model !== target ? `<dt>请求模型</dt><dd>${esc(model)}</dd>` : ''}
    <dt>目标模型</dt><dd class="check-score${same ? ' check-' + tone : ''}">${score(target, probability)}</dd>
    ${first && !same ? `<dt>第一候选</dt><dd class="check-score check-${tone}">${score(first, fp.probability)}</dd>` : ''}
    <dt>指纹识别</dt><dd class="check-${tone}">${esc(fingerprintLabel(fp, different))}</dd>`;
}

function canPreview(q) {
  return q.status === 'completed' && q.format === 'html' && q.preview_id;
}

function previewLink(index, label = '查看预览') {
  return `<button class="check-link" data-action="preview" data-index="${index}">${esc(label)}</button>`;
}

function thumbnail(q, index, previousAt) {
  const expired = previousAt ? `上轮 ${time(previousAt)} · 已过期` : '';
  const label = `放大预览 · ${esc(q.name)}` + (expired ? ' · ' + expired : '');
  return `<div class="check-thumb" data-preview="${Number(q.preview_id)}">
    <button data-action="${expired ? 'previous-preview' : 'preview'}" data-index="${index}" aria-label="${label}">放大 ↗</button>
    ${expired ? `<span class="check-expired">${expired}</span>` : ''}
  </div>`;
}

// Only titles are public. A duplicate title cannot identify the same question across rounds.
function uniqueHTML(questions) {
  const byName = new Map();
  for (const q of questions) {
    if (q.format === 'html') byName.set(q.name, byName.has(q.name) ? null : q);
  }
  return byName;
}

function previousThumbnail({ account, questions, questionsState }) {
  const { previous, model } = account;
  if (questionsState !== 'active' || !previous || previous.model !== model) return '';
  const last = questionsOf(previous);
  const previews = uniqueHTML(last);
  for (const q of uniqueHTML(questions).values()) {
    if (!q || questionState(q) !== 'active') continue;
    const old = previews.get(q.name);
    if (old && canPreview(old)) {
      return (questions.length > 1 ? `<br>${esc(q.name)}` : '') + thumbnail(old, last.indexOf(old), previous.at);
    }
  }
  return '';
}

function questionResult(q, index, inline = false) {
  let label;
  if (q.status === 'completed') {
    if (q.format === 'html') {
      label = !q.preview_id ? '无预览' : inline ? thumbnail(q, index) : previewLink(index);
    } else {
      label = q.characters ? `${esc(q.characters)} 字符` : '无正文 · 0 字符';
      if (typeof q.correct === 'boolean') label = (q.correct ? '答对' : '答错') + ' · ' + label;
      if (q.format === 'json') label += q.json_valid ? ' · JSON 可解析' : ' · JSON 无法解析';
    }
    const retry = retryLabel(q);
    if (retry) label = retry + ' · ' + label;
  } else label = esc(statusLabel(q));
  return label + (q.mark ? `<small>${esc(marks[q.mark])}</small>` : '');
}

function questionSummary(result) {
  const { questions, completed } = result;
  if (questions.length === 1) {
    const q = questions[0];
    const previous = previousThumbnail(result);
    return esc(q.name) + (previous ? ' · ' : '<br>') + questionResult(q, 0, true) + previous;
  }
  let graded = 0, correct = 0;
  let preview = '', links = '';
  for (const [i, q] of questions.entries()) {
    if (!q.trial && q.status === 'completed' && typeof q.correct === 'boolean') {
      graded++;
      if (q.correct) correct++;
    }
    if (canPreview(q)) {
      preview ||= thumbnail(q, i);
      links += previewLink(i, q.name);
    }
  }
  const score = graded ? ` · 首答正确 ${correct}/${graded}` : '';
  const summary = `已完成 ${completed}/${questions.length} 题${score}${retryNotes(questions)}`;
  return preview ? `${summary}<br>${links}${preview}` : summary + previousThumbnail(result);
}

function resultBlock(summary, stats) {
  const { account: a, fpState, questionsState, matches, different, elapsed, questions } = summary;
  if (a.skipped) {
    const note = `<p class="check-note">已跳过 · ${esc(a.skipped)}</p>`;
    return stats ? `${note}${confidenceSummary(stats, a.model)}` : note;
  }
  const fps = a.fingerprints || [];
  let facts = `<dt>请求模型</dt><dd>${esc(a.model || '—')}</dd>`;
  if (fps.length === 1) {
    facts = fingerprintFacts(fps[0], a.model);
  } else if (fps.length > 1) {
    facts += `<dt>指纹识别</dt><dd class="check-${different ? 'mismatch' : fpState}">${matches}/${fps.length} 轮匹配${different ? ' · ' + different + ' 轮型号不同' : ''}${retryNotes(fps)}</dd>
      <dt>置信度</dt><dd>详情中分轮查看</dd>`;
  }
  return `<div class="check-body">
    <div>
      <dl class="check-facts">
        ${facts}
        <dt>累计耗时</dt><dd>${elapsed ? formatMs(elapsed) : '—'}</dd>
      </dl>
      ${stats ? confidenceSummary(stats) : ''}
    </div>
    ${questions.length ? `<div class="check-question check-${questionsState}">${questionSummary(summary)}</div>` : ''}
  </div>`;
}

function accountCard(summary, stats) {
  const { account: a } = summary;
  return `<li data-account="${esc(a.account_id)}">
    <div class="check-heading">
      <strong>${esc(a.name)} <span>#${esc(a.account_id)}</span></strong>
      <div><button class="check-link" data-action="detail">详情</button> <button class="check-link" data-action="history">历史</button></div>
    </div>
    ${resultBlock(summary, stats)}${reference(a)}
  </li>`;
}

function detail(a) {
  if (a.skipped) return `<p class="check-note">已跳过 · ${esc(a.skipped)}</p>`;
  const rounds = (a.fingerprints || []).map((f, i) => {
    const ranking = (f.ranking || []).slice(0, 5).map((c) => `<li>${esc(c.name)}
      <b>${c.probability == null ? '排名分 ' + Number(c.score).toFixed(2) : confidence(c.probability)}</b></li>`).join('');
    return `<article class="chart-panel">
      <p class="eyebrow">指纹识别 · 第 ${i + 1} 轮</p>
      <dl class="check-facts">${fingerprintFacts(f, a.model)}</dl>
      ${f.samples ? `<small>有效样本 ${esc(f.used_outputs ?? 0)}/${esc(f.samples)}</small>` : ''}
      ${attemptsDetail(f)}
      ${ranking ? `<ol>${ranking}</ol>` : ''}${esc(marks[f.mark])}
    </article>`;
  });
  questionsOf(a).forEach((q, i) => rounds.push(`<article class="chart-panel">
    <p class="eyebrow">第 ${i + 1} 题${q.status === 'completed' ? ' · 已完成' : ''}</p>
    <strong>${esc(q.name)}</strong>
    <p class="check-${questionState(q)}">${questionResult(q, i)}</p>
    ${attemptsDetail(q)}
  </article>`));
  return `<div class="check-detail">${rounds.join('')}</div>${reference(a)}`;
}

function renderGroup(g, round, open, model, status) {
  const all = round?.accounts || [];
  const rows = [];
  const counts = { active: 0, review: 0, failed: 0, skipped: 0, complete: 0 };
  let fingerprints = 0, matched = 0, questions = 0, completed = 0;
  for (const a of all) {
    const summary = accountSummary(a);
    counts[summary.state]++;
    if (summary.fpState) {
      fingerprints++;
      if (summary.matches === a.fingerprints.length) matched++;
    }
    questions += summary.questions.length;
    completed += summary.completed;
    if ((!model || model === a.model) && (!status || status === summary.state)) {
      rows.push(accountCard(summary, modelConfidence(g, a)));
    }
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
    ${rows.length ? `<ul class="check-results" aria-label="账户检测结果">${rows.join('')}</ul>`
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
      const account = round.accounts.find((a) => String(a.account_id) === target.closest('[data-account]').dataset.account);
      if (target.dataset.action === 'history') return showHistory(group.group_id, account);
      if (target.dataset.action === 'previous-preview') {
        const previous = account.previous;
        return showPreview(previous.at, account, questionsOf(previous)[target.dataset.index], null, '上轮预览 · 已过期');
      }
      if (target.dataset.action === 'preview') showPreview(round.at, account, questionsOf(account)[target.dataset.index]);
      else showDetail(round.at, account, { groupID: group.group_id });
    });
    $('#checkDialog').addEventListener('close', () => {
      $('#closeCheck').onclick = null;
      $('#checkDialog').oncancel = null;
      $('#checkContent').replaceChildren();
      $('#checkContent').onclick = null;
      watchThumbnails($('#checkList'));
    });
    document.addEventListener('visibilitychange', () => watchThumbnails($('#checkDialog').open ? $('#checkContent') : $('#checkList')));
  }

  #changeDate() {
    this.#groups = [];
    this.#selected.clear();
    this.#html = '';
    $('#checkList').replaceChildren();
    watchThumbnails(null);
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
    if (html !== this.#html) {
      $('#checkList').innerHTML = this.#html = html;
      if (!$('#checkDialog').open) watchThumbnails($('#checkList'));
    }
  }
}

function openDialog(at, a, title, onBack) {
  watchThumbnails(null);
  const dialog = $('#checkDialog');
  const close = $('#closeCheck');
  close.title = onBack ? '返回上一级' : '关闭检测详情';
  close.setAttribute('aria-label', close.title);
  close.onclick = onBack || (() => dialog.close());
  dialog.oncancel = onBack ? (event) => {
    event.preventDefault();
    onBack();
  } : null;
  $('#checkTime').textContent = at ? `${time(at)} · ${a.model || '—'}` : '北京时间';
  $('#checkTitle').textContent = `${a.name} · ${title}`;
  if (!dialog.open) dialog.showModal();
  const content = $('#checkContent');
  content.onclick = null;
  return content;
}

function previewFrame(id, title) {
  const frame = document.createElement('iframe');
  frame.setAttribute('sandbox', 'allow-scripts');
  frame.referrerPolicy = 'no-referrer';
  frame.title = title;
  frame.src = endpoint + '/preview/' + Number(id);
  return frame;
}

// Remove offscreen documents so their animation loops stop, even in long histories.
let thumbnailObserver;
function watchThumbnails(root) {
  thumbnailObserver?.disconnect();
  thumbnailObserver?.takeRecords();
  document.querySelectorAll('.check-thumb iframe').forEach((frame) => frame.remove());
  if (!root || document.hidden) return;
  thumbnailObserver ??= new IntersectionObserver((entries) => {
    for (const { target, isIntersecting } of entries) {
      const current = target.querySelector('iframe');
      if (!isIntersecting) {
        current?.remove();
      } else if (!current) {
        const frame = previewFrame(target.dataset.preview, '题目缩略预览');
        frame.inert = true;
        frame.tabIndex = -1;
        target.prepend(frame);
      }
    }
  });
  root.querySelectorAll('.check-thumb').forEach((thumb) => thumbnailObserver.observe(thumb));
}

function showPreview(at, a, q, onBack, label = '预览') {
  const content = openDialog(at, a, q.name + ' · ' + label, onBack);
  content.replaceChildren(previewFrame(q.preview_id, $('#checkTitle').textContent));
}

function showDetail(at, a, { groupID, back }) {
  const content = openDialog(at, a, '账户详情', back);
  content.innerHTML = detail(a) + (back ? '' : '<button class="check-link" data-action="history">查看该账户最近 20 次检测</button>');
  content.onclick = ({ target }) => {
    if (target.dataset.action === 'preview') {
      showPreview(at, a, questionsOf(a)[target.dataset.index], back || (() => showDetail(at, a, { groupID })));
    }
    if (target.dataset.action === 'history') return showHistory(groupID, a);
  };
}

function modelConfidence(group, account) {
  return group.target_confidence_by_model?.[account.model]?.[account.account_id];
}

// Older summaries counted the first candidate, even when it was a different model.
function legacyConfidence(history, model) {
  let rounds = 0, passed = 0, total = 0;
  for (const { accounts: [account] } of history) {
    if (account.model !== model) continue;
    rounds++;
    if (account.skipped) continue;
    for (const fp of account.fingerprints || []) {
      const { probability } = fingerprintComparison(fp, model);
      if (!Number.isFinite(probability) || probability < 0 || probability > 1) continue;
      total++;
      if (probability > confidenceThreshold) passed++;
    }
  }
  return { rounds, passed, total };
}

function confidenceSummary({ rounds, passed, total }, model) {
  const scope = model ? `${esc(model)} · ${esc(rounds)} 次检测` : `同模型 ${esc(rounds)} 次`;
  return `<div class="check-confidence">
    <span>目标模型置信度 &gt; ${confidenceThreshold * 100}% 的占比 <strong>${total ? confidence(passed / total) : '—'}</strong></span>
    <span class="check-scope">${scope}</span>
    <span class="check-complete">通过 ${esc(passed)} 次</span>
    <span class="check-review">未通过 ${total - passed} 次</span>
  </div>`;
}

function historyList(history) {
  const cards = history.map(({ at, manual, accounts: [account] }, index) => {
    const when = time(at) + (manual ? ' · 手动' : '');
    return `<li data-index="${index}">
      <div class="check-heading">
        <strong>${when}</strong>
        <button class="check-link" data-action="detail" aria-label="${when} 详情">详情</button>
      </div>
      ${resultBlock(accountSummary(account))}
    </li>`;
  });
  return `<ul class="check-results" aria-label="账户检测历史">${cards.join('')}</ul>`;
}

function selectedPreview(account, { action, index }) {
  if (action === 'detail') return;
  const questions = questionsOf(account);
  if (action === 'preview') return questions[index];
  const previews = questions.filter(canPreview);
  if (previews.length === 1) return previews[0];
}

function renderHistory(list, group, a) {
  const history = group.rounds;
  const stats = modelConfidence(group, a) ?? legacyConfidence(history, a.model);
  const caption = `北京时间 · 最近 ${history.length} 次检测`;
  $('#checkTime').textContent = caption;
  list.innerHTML = confidenceSummary(stats, a.model) + historyList(history);
  watchThumbnails(list);
  list.onclick = ({ target }) => {
    const card = target.closest('li[data-index]');
    if (!card) return;
    const { at, accounts: [account] } = history[card.dataset.index];
    const scrollTop = $('#checkContent').scrollTop;
    const back = () => {
      const content = openDialog(null, a, '账户历史');
      content.replaceChildren(list);
      $('#checkTime').textContent = caption;
      content.scrollTop = scrollTop;
      watchThumbnails(list);
      target.focus?.({ preventScroll: true });
    };
    const question = selectedPreview(account, target.dataset);
    if (question) showPreview(at, account, question, back);
    else showDetail(at, account, { back });
  };
}

async function showHistory(groupID, a) {
  const list = document.createElement('div');
  list.className = 'check-history';
  list.textContent = '正在读取检测历史…';
  openDialog(null, a, '账户历史').replaceChildren(list);
  let group;
  try {
    const data = await api(endpoint + '?group_id=' + groupID + '&account_id=' + a.account_id);
    group = data.groups[0];
  } catch {
    list.innerHTML = '<button class="check-link">历史读取失败，点击重试</button>';
    list.onclick = () => showHistory(groupID, a);
    return;
  }
  if (!list.isConnected) return;
  if (!group?.rounds?.length) {
    list.textContent = '暂无检测历史';
    return;
  }
  renderHistory(list, group, a);
}
