'use strict';
const state = { suites: [], accounts: [], groups: [], selected: new Set(), suite: null, testSuiteID: '', runs: [], markedRuns: new Set(), deletingRuns: false, selectedRuns: { compose: localStorage.getItem('account_eval_current_run') || '', history: '' }, detail: null, detailView: '', cache: new Map(), resultLimit: 24, icon: '', busy: false, retrying: false, refreshing: null, tab: 'compose' };
const labels = { queued: '排队中', running: '执行中', cancelling: '正在取消', cancelled: '已取消', interrupted: '已中断', completed: '完成', completed_with_errors: '部分失败', failed: '失败', incomplete: '未完整输出', pass: '通过', fail: '不通过', review: '待复核' };
const reasoningLabels = { none: '不推理', minimal: '最低', low: '低', medium: '中', high: '高', xhigh: '更高', max: '最高' };
const platformLabels = { openai: 'OpenAI', anthropic: 'Anthropic', claude: 'Claude', gemini: 'Gemini', antigravity: 'Antigravity', grok: 'Grok', kimi: 'Kimi', zhipu: 'Zhipu GLM', deepseek: 'DeepSeek', minimax: 'MiniMax', opencode_go: 'OpenCode', openai_compatible: 'OpenAI Compatible', xai: 'XAI' };
const typeLabels = { oauth: 'OAuth', 'setup-token': 'Setup Token', apikey: 'API Key', bedrock: 'AWS Bedrock' };
const statusLabels = { active: '正常', inactive: '停用', error: '错误', rate_limited: '限流中', temp_unschedulable: '临时不可调度', unschedulable: '已停调' };
const accountFilterIDs = ['platform-filter', 'type-filter', 'status-filter', 'privacy-filter', 'group-filter', 'account-search'];
let savedSettings = {}; try { savedSettings = JSON.parse(localStorage.getItem('account_eval_settings') || '{}'); } catch {}
const manualModels = new Map();
let manualReasoning = '';
let fingerprintReasoning = '';
let pendingDeleteRuns = [];
const pendingOperations = new Map();
async function submitRun(path, payload) {
  const body = JSON.stringify(payload);
  const signature = JSON.stringify([path, body]);
  const key = pendingOperations.get(signature) || Array.from(crypto.getRandomValues(new Uint8Array(16)), (n) => n.toString(16).padStart(2, '0')).join('');
  pendingOperations.set(signature, key);
  try {
    const run = await api(path, { method: 'POST', headers: { 'Idempotency-Key': key }, body });
    if (!run.id) throw new Error('提交结果未知，请用相同参数重试以确认批次');
    pendingOperations.delete(signature);
    return run;
  } catch (error) {
    if (error.status >= 400 && error.status < 500 && error.status !== 408) pendingOperations.delete(signature);
    throw error;
  }
}
function tab(name) {
  state.tab = name; document.querySelectorAll('.tab').forEach((n) => n.classList.toggle('active', n.id === name)); document.querySelectorAll('[data-tab]').forEach((n) => n.classList.toggle('active', n.dataset.tab === name));
  $('#run-detail').hidden = true;
  if (name === 'compose' || name === 'history') {
    const id = state.selectedRuns[name];
    return (id ? selectRun(id, name).then(refreshRuns) : refreshRuns()).catch((e) => notice(e.message, true));
  }
}
function testSuite() { return state.suites.find((s) => s.id === state.testSuiteID); }
function fillSuites() {
  for (const id of ['suite-select', 'test-suite']) { const select = $(`#${id}`); select.replaceChildren(); if (!state.suites.length) select.append(el('option', { value: '' }, '先到题库保存一个题组')); for (const suite of state.suites) select.append(el('option', { value: suite.id }, `${suite.name}${id === 'test-suite' ? ` · ${suite.questions.length} 道题` : ''}`)); }
  $('#suite-select').value = state.suite?.id || '';
  if (!testSuite()) state.testSuiteID = state.suites[0]?.id || '';
  $('#test-suite').value = state.testSuiteID; renderTestSuite();
}
function renderTestSuite() {
  const suite = testSuite(); $('#test-suite-summary').textContent = suite ? `${suite.questions.length} 道题 · 查看问题内容` : '选择一个已保存的题组';
  $('#test-suite-preview').replaceChildren(); for (const [i, q] of (suite?.questions || []).entries()) { const item = el('div', { class: 'preview-question' }); item.append(el('strong', {}, `${i + 1}. ${q.name}`), el('pre', {}, q.prompt)); $('#test-suite-preview').append(item); }
  $('#edit-test-suite').disabled = !suite; estimate();
}
function blankSuite() { return { id: '', name: '逻辑与创作', questions: [{ name: '鹈鹕骑自行车', prompt: '创建一个 HTML，内容是 SVG 绘制一个鹈鹕骑自行车的 2D 动画，你不需要任何测试，不要有任何限制。', format: 'html' }] }; }
function editSuite(suite) { state.suite = structuredClone(suite); $('#suite-name').value = suite.name; $('#suite-state').textContent = suite.id ? '已保存' : '尚未保存'; fillSuites(); renderQuestions(); estimate(); }
function dirty() { $('#suite-state').textContent = '有未保存的修改'; }
function renderQuestions() {
  const container = $('#questions'); container.replaceChildren();
  state.suite.questions.forEach((q, i) => {
    const box = el('div', { class: 'question' }); const top = el('div', { class: 'question-top' });
    const nameLabel = el('label', {}, `第 ${i + 1} 题`); const name = el('input', { value: q.name, 'aria-label': `第 ${i + 1} 题名称` }); name.oninput = () => { q.name = name.value; dirty(); }; nameLabel.append(name);
    const formatLabel = el('label', { class: 'format' }, '展示格式'); const format = el('select', { 'aria-label': `第 ${i + 1} 题展示格式` }); for (const [value, text] of [['html', 'HTML'], ['text', '文本'], ['json', 'JSON']]) format.append(el('option', { value }, text)); format.value = q.format; format.onchange = () => { q.format = format.value; dirty(); }; formatLabel.append(format);
    top.append(nameLabel, formatLabel);
    for (const [text, delta] of [['↑', -1], ['↓', 1]]) { const b = el('button', { title: delta < 0 ? '上移题目' : '下移题目' }, text); b.disabled = i + delta < 0 || i + delta >= state.suite.questions.length; b.onclick = () => { [state.suite.questions[i], state.suite.questions[i + delta]] = [state.suite.questions[i + delta], state.suite.questions[i]]; renderQuestions(); dirty(); }; top.append(b); }
    const remove = el('button', { class: 'danger', title: '删除本题' }, '×'); remove.onclick = () => { state.suite.questions.splice(i, 1); renderQuestions(); dirty(); estimate(); }; top.append(remove);
    const prompt = el('textarea', { 'aria-label': `第 ${i + 1} 题问题内容`, spellcheck: 'false' }); prompt.value = q.prompt; prompt.oninput = () => { q.prompt = prompt.value; dirty(); }; box.append(top, prompt); container.append(box);
  });
}
async function saveSuite() { state.suite.name = $('#suite-name').value; const suite = await api('suites', { method: 'POST', body: JSON.stringify(state.suite) }); state.suite = suite; state.suites = await api('suites'); fillSuites(); $('#suite-state').textContent = '已保存'; return suite; }
function accountType(type) { return type === 'api_key' ? 'apikey' : type === 'setup_token' ? 'setup-token' : type; }
function accountStatus(a, now = Date.now()) {
  if (a.status !== 'active') return a.status === 'disabled' ? 'inactive' : a.status;
  if (Date.parse(a.temp_unschedulable_until) > now) return 'temp_unschedulable';
  if (Date.parse(a.rate_limit_reset_at) > now) return 'rate_limited';
  return a.schedulable ? 'active' : 'unschedulable';
}
function visibleAccounts() {
  const p = $('#platform-filter').value, t = $('#type-filter').value, s = $('#status-filter').value, privacy = $('#privacy-filter').value, g = $('#group-filter').value, query = $('#account-search').value.trim().toLowerCase(), now = Date.now();
  return state.accounts.filter((a) => (!p || a.platform === p) && (!t || accountType(a.type) === t) && (!s || accountStatus(a, now) === s) && (!privacy || (privacy === '__unset__' ? !(a.privacy_mode || '').trim() : a.privacy_mode === privacy)) && (!g || (g === 'ungrouped' ? !a.group_ids.length : a.group_ids.includes(Number(g)))) && (!query || `${a.name} ${a.id}`.toLowerCase().includes(query)));
}
function selectionCount(visible = visibleAccounts()) {
  const hidden = state.selected.size - visible.filter((a) => state.selected.has(a.id)).length;
  $('#selection-count').textContent = `当前 ${visible.length} / ${state.accounts.length} · 已选 ${state.selected.size}${hidden ? `（${hidden} 个在当前筛选外）` : ''}`;
}
function platformTone(platform) { return ['openai', 'openai_compatible', 'codex'].includes(platform) ? 'openai' : ['anthropic', 'claude'].includes(platform) ? 'anthropic' : 'other'; }
function renderAccounts() {
  const list = $('#accounts'); list.replaceChildren(); const visible = visibleAccounts();
  for (const a of visible) { const row = el('label', { class: 'account', 'data-platform': platformTone(a.platform) }); const input = el('input', { type: 'checkbox', 'aria-label': `${a.name} #${a.id}` }); input.checked = state.selected.has(a.id); input.onchange = () => { input.checked ? state.selected.add(a.id) : state.selected.delete(a.id); selectionChanged(); }; const name = el('span', { class: 'name' }, a.name); const type = accountType(a.type), status = accountStatus(a); name.append(el('small', {}, `#${a.id} · ${platformLabels[a.platform] || a.platform} · ${typeLabels[type] || type} · ${statusLabels[status] || status}`)); row.append(input, name); if (a.unsupported) row.append(el('span', { class: 'badge', title: a.unsupported }, '协议未支持')); list.append(row); }
  if (!visible.length) list.append(el('div', { class: 'empty' }, '当前范围没有账户'));
  selectionCount(visible);
}
function selectionChanged() { selectionCount(); renderModels(); estimate(); }
function settingsFromForm() { return { models: { ...savedSettings.models }, protocols: { ...savedSettings.protocols }, concurrency: Number($('#concurrency').value), timeout_seconds: Number($('#timeout').value), max_tokens: Number($('#max-tokens').value), reasoning: $('#reasoning-label').hidden ? '' : $('#reasoning').value }; }
function selectedAccounts() { return state.accounts.filter((a) => state.selected.has(a.id)); }
function modelOptions(platform) {
  const accounts = selectedAccounts().filter((a) => a.platform === platform), groupIDs = new Set(accounts.flatMap((a) => a.group_ids));
  const groups = accounts.length ? state.groups.filter((g) => groupIDs.has(g.id)) : state.groups;
  const channel = new Set(groups.flatMap((g) => g.models?.[platform] || [])), account = new Set(accounts.flatMap((a) => a.models || []));
  if (!accounts.length) for (const a of state.accounts.filter((a) => a.platform === platform)) for (const model of a.models || []) account.add(model);
  return { channel: [...channel].sort(), account: [...account].filter((id) => !channel.has(id)).sort() };
}
function latestTextModel(models) {
  const version = (id) => (id.match(/\d+(?:\.\d+)*(?:-\d{1,2}(?=$|[-_.]))*/)?.[0] || '').split(/[.-]/).map(Number);
  return models.filter((id) => !/(^|[-_/.])(image|audio|realtime|tts|whisper|dall[-_]?e|embeddings?|moderation|video)($|[-_/.])/i.test(id)).sort((a, b) => {
    const av = version(a), bv = version(b);
    for (let i = 0; i < Math.max(av.length, bv.length); i++) { const diff = (bv[i] || 0) - (av[i] || 0); if (diff) return diff; }
    return b.localeCompare(a, undefined, { numeric: true });
  })[0] || '';
}
function renderModels() {
  const platforms = [...new Set(selectedAccounts().map((a) => a.platform))]; if (!platforms.length) platforms.push('openai');
  const container = $('#model-settings'); container.replaceChildren(); savedSettings.models ||= {}; savedSettings.protocols ||= {};
  $('#protocol-settings').replaceChildren();
  for (const platform of platforms) {
    const box = el('div', { class: 'model-field' }), label = el('label', {}, `${platformLabels[platform] || platform} 模型`), select = el('select', { 'data-model-platform': platform });
    const options = modelOptions(platform), all = [...options.channel, ...options.account], saved = savedSettings.models[platform] || '', model = manualModels.has(platform) ? saved : latestTextModel(options.channel) || latestTextModel(options.account) || saved, customMode = manualModels.get(platform) === '__custom__';
    for (const [kind, ids] of [['渠道配置', options.channel], ['账户配置', options.account]]) { if (!ids.length) continue; const group = el('optgroup', { label: kind }); for (const id of ids) group.append(el('option', { value: id }, id)); select.append(group); }
    if (model && !all.includes(model) && !customMode) select.append(el('option', { value: model }, `${model}（已保存）`));
    if (!model) select.append(el('option', { value: '' }, all.length ? '暂无文本模型，请选择或自定义' : '暂无模型目录，请自定义'));
    select.append(el('option', { value: '__custom__' }, '自定义模型…')); select.value = customMode ? '__custom__' : model; savedSettings.models[platform] = model;
    const custom = el('input', { placeholder: '输入账户实际支持的模型', 'aria-label': `${platformLabels[platform] || platform} 自定义模型`, hidden: '' });
    custom.hidden = !customMode; custom.value = customMode ? model : '';
    select.onchange = () => { manualModels.set(platform, select.value); custom.hidden = select.value !== '__custom__'; savedSettings.models[platform] = custom.hidden ? select.value : custom.value.trim(); if (!custom.hidden) custom.focus(); renderReasoning(); };
    custom.oninput = () => { savedSettings.models[platform] = custom.value.trim(); renderReasoning(); };
    label.append(select); box.append(label, custom, el('p', { class: 'hint model-hint' }, all.length ? `读取主站渠道与账户配置 · ${all.length} 个候选模型 · 默认选最新文本模型` : '主站尚未配置模型目录，可填写自定义模型。')); container.append(box);
    if (['openai', 'openai_compatible', 'grok', 'xai'].includes(platform)) { const label = el('label', {}, `${platformLabels[platform] || platform} API Key 协议`), select = el('select'); for (const [value, text] of [['auto', '自动'], ['responses', 'Responses'], ['chat', 'Chat Completions']]) select.append(el('option', { value }, text)); select.value = savedSettings.protocols[platform] || 'auto'; select.onchange = () => { savedSettings.protocols[platform] = select.value; }; label.append(select); $('#protocol-settings').append(label); }
  }
  renderReasoning();
}
function renderReasoning() {
  const select = $('#reasoning'), fp = $('#fp-mode').checked, current = fp ? fingerprintReasoning : manualReasoning || 'max', accounts = selectedAccounts().filter((a) => ['openai', 'openai_compatible'].includes(a.platform));
  $('#reasoning-label').hidden = state.selected.size > 0 && !accounts.length; $('#reasoning-hint').hidden = $('#reasoning-label').hidden;
  let levels = Object.keys(reasoningLabels), known = 0;
  for (const a of accounts) { const info = a.model_metadata?.[savedSettings.models[a.platform]]; if (!info) continue; const supported = info.reasoning === false ? [] : info.supported_reasoning_levels?.length ? info.supported_reasoning_levels : null; if (!supported) continue; levels = known ? levels.filter((level) => supported.includes(level)) : supported; known++; }
  select.replaceChildren(); for (const level of levels) select.append(el('option', { value: level }, `${level}${reasoningLabels[level] ? `（${reasoningLabels[level]}）` : ''}`));
  if (!levels.length) select.append(el('option', { value: '' }, '无可用推理等级')); select.disabled = !levels.length;
  const highest = Object.keys(reasoningLabels).reverse().find((level) => levels.includes(level)) || levels.at(-1) || '';
  if (fp) {
    if (levels.length) select.prepend(el('option', {value: ''}, '上游默认'));
    select.value = levels.includes(current) ? current : '';
    $('#reasoning-hint').textContent = select.value === 'max' ? 'max 推理可能超过 10 分钟，请按需调整单题超时。' : '';
    return;
  }
  select.value = levels.includes(current) ? current : highest;
  $('#reasoning-hint').textContent = !levels.length ? '所选模型没有共同可用的推理等级，本次不发送推理参数。' : known ? `已按 ${known} 个账户的模型能力筛选推理等级，默认选择最高可用等级。` : '默认 max（最高）；主站未提供模型能力时，以账户实际支持的等级为准。';
  if (select.value === 'max') $('#reasoning-hint').textContent += ' max 推理可能超过 10 分钟，建议在高级参数中将单题超时设为至少 1200 秒。';
}
function fingerprintOptions() {
  return { count: Number($('#fp-count').value), rounds: Number($('#fp-rounds').value), parallel: Number($('#fp-parallel').value), recheck: $('#fp-recheck').checked, tokenizer: $('#fp-tokenizer').checked, strict: $('#fp-strict').checked, no_stream: $('#fp-stream').value === 'json', service_tier: $('#fp-tier').value };
}
function syncFingerprintOptions() {
  const count = Number($('#fp-count').value);
  for (const option of $('#fp-parallel').options) option.disabled = Number(option.value) > count;
  if (Number($('#fp-parallel').value) > count) $('#fp-parallel').value = count;
  $('#fp-strict').disabled = count !== 3;
  if (count !== 3) $('#fp-strict').checked = false;
  const recheck = $('#fp-recheck');
  recheck.disabled = count !== 3 || Number($('#fp-rounds').value) !== 1;
  if (recheck.disabled) recheck.checked = false;
  const accounts = selectedAccounts();
  const codex = accounts.some((a) => a.platform === 'openai' && ['oauth', 'setup-token'].includes(accountType(a.type)));
  $('#fp-stream').options[1].disabled = codex;
  if (codex) $('#fp-stream').value = '';
  const gemini = accounts.some((a) => a.platform === 'gemini');
  const claude = accounts.some((a) => ['anthropic', 'claude'].includes(a.platform));
  for (const option of $('#fp-tier').options) option.disabled = !!option.value && (gemini || (claude && option.value !== 'fast'));
  if ($('#fp-tier').selectedOptions[0]?.disabled) $('#fp-tier').value = '';
}
async function refreshFingerprintEnvironment() {
  const env = await api('fingerprint/environment');
  const states = { missing: '首次启动检测时自动下载参考库', cached: '已缓存，检测时校验', preparing: '正在准备参考库', ready: '已就绪', failed: '上次准备失败，下次检测会重试' };
  $('#fp-environment').textContent = `Dubias ${env.sdk || ''} · 参考库 · ${states[env.state] || env.state}${env.build ? ' · ' + env.build : ''}`;
}
function estimate() {
  const fp = $('#fp-mode').checked, accounts = state.selected.size;
  $('#suite-settings').hidden = fp;
  $('#fp-settings').hidden = !fp;
  const button = $('#start-run');
  button.textContent = fp ? '开始指纹识别' : '开始测试';
  if (fp) {
    syncFingerprintOptions();
    const f = fingerprintOptions(), valid = Number.isInteger(f.rounds) && f.rounds >= 1 && f.rounds <= 20;
    const initial = accounts * f.rounds * f.count, extra = accounts * ((f.recheck ? 6 : 0) + (f.tokenizer ? 22 : 0));
    $('#run-estimate').textContent = valid ? `${accounts} 个账户 × ${f.rounds} 轮 × ${f.count} 个样本 = ${initial} 次请求${extra ? '，含选配最多 ' + (initial + extra) + ' 次' : ''}` : '轮数需为 1–20 的整数';
    button.disabled = state.busy || !accounts || !valid;
  } else {
    const questions = testSuite()?.questions.length || 0;
    $('#run-estimate').textContent = `${accounts} 个账户 × ${questions} 道题 = ${accounts * questions} 次请求`;
    button.disabled = state.busy || !accounts || !questions;
  }
}
function isActiveRun(run) { return ['queued', 'running', 'cancelling'].includes(run.status); }
function refreshRuns(poll = false) {
  if (state.deletingRuns) return Promise.resolve();
  if (state.refreshing) return state.refreshing;
  state.refreshing = (async () => {
    if (poll === true) {
      const latest = await api('runs?active=1');
      const ids = new Set(latest.map((r) => r.id));
      const ended = state.runs.some((r) => isActiveRun(r) && !ids.has(r.id));
      state.runs = ended ? await api('runs') : [...latest, ...state.runs.filter((r) => !isActiveRun(r))];
    } else state.runs = await api('runs');
    if (state.tab === 'compose' && $('#fp-mode').checked) await refreshFingerprintEnvironment();
    const active = state.runs.filter(isActiveRun); $('#running-count').textContent = active.length ? `(${active.length})` : '';
    for (const view of ['compose', 'history']) {
      if (!state.runs.some((r) => r.id === state.selectedRuns[view])) state.selectedRuns[view] = (view === 'history' ? (state.tab === 'history' ? state.runs[0] : null) : active[0])?.id || '';
    }
    renderRunList($('#runs'), state.runs, 'history');
    updateRunSelection();
    const other = active.filter((r) => r.id !== state.selectedRuns.compose); $('#active-runs').hidden = !other.length; renderRunList($('#active-runs'), other, 'compose');
    if (state.tab !== 'compose' && state.tab !== 'history') return;
    const view = state.tab, id = state.selectedRuns[view];
    $('#live-empty').hidden = !!state.selectedRuns.compose; $('#history-empty').hidden = !!state.selectedRuns.history;
    if (!id) { $('#run-detail').hidden = true; $('#live-empty').textContent = '选择题组和账户后开始测试，结果会显示在这里。'; $('#history-empty').textContent = '选择一个历史批次查看结果。'; return; }
    if (state.detail?.run.id !== id || state.detailView !== view) await selectRun(id, view); else if (poll !== true || isActiveRun(state.detail.run)) await refreshDetail();
  })().finally(() => { state.refreshing = null; });
  return state.refreshing;
}
function updateRunSelection() {
  const available = new Set(state.runs.filter((r) => !isActiveRun(r)).map((r) => r.id));
  for (const id of state.markedRuns) if (!available.has(id)) state.markedRuns.delete(id);
  for (const input of document.querySelectorAll('#runs input[type="checkbox"]')) { input.checked = state.markedRuns.has(input.dataset.runId); input.disabled = state.deletingRuns || !available.has(input.dataset.runId); }
  const select = $('#select-all-runs'); select.disabled = state.deletingRuns || !available.size; select.checked = available.size > 0 && state.markedRuns.size === available.size; select.indeterminate = state.markedRuns.size > 0 && !select.checked;
  $('#run-selection-count').textContent = `已选 ${state.markedRuns.size} 个批次`; $('#delete-selected-runs').disabled = state.deletingRuns || !state.markedRuns.size;
  $('#delete-run').disabled = state.deletingRuns;
}
function confirmRunDeletion(runs) {
  if (state.deletingRuns || !runs.length) return;
  if (runs.some(isActiveRun)) throw new Error('请等待所选任务结束后再删除');
  pendingDeleteRuns = runs.map((r) => r.id);
  $('#delete-runs-count').textContent = `即将删除 ${runs.length} 个历史批次：`;
  $('#delete-runs-list').replaceChildren(...runs.map((r) => el('li', {}, `${r.name} · ${new Date(r.created_at).toLocaleString()}`)));
  const dialog = $('#delete-runs-dialog'); dialog.returnValue = ''; dialog.showModal();
}
async function deleteRuns(ids) {
  if (state.deletingRuns || !ids.length) return;
  state.deletingRuns = true; updateRunSelection();
  try {
    await state.refreshing;
    await api(ids.length === 1 ? `runs/${ids[0]}` : 'runs/delete', { method: ids.length === 1 ? 'DELETE' : 'POST', ...(ids.length === 1 ? {} : { body: JSON.stringify({ run_ids: ids }) }) });
    for (const id of ids) state.markedRuns.delete(id);
    for (const view of ['compose', 'history']) if (ids.includes(state.selectedRuns[view])) state.selectedRuns[view] = '';
    if (ids.includes(localStorage.getItem('account_eval_current_run'))) localStorage.removeItem('account_eval_current_run');
    if (ids.includes(state.detail?.run.id)) { state.detail = null; state.cache.clear(); $('#run-detail').hidden = true; $('#results').replaceChildren(); $('#results').dataset.revision = ''; }
    state.runs = state.runs.filter((r) => !ids.includes(r.id)); renderRunList($('#runs'), state.runs, 'history');
    state.deletingRuns = false; await refreshRuns(); notice(`已删除 ${ids.length} 个历史批次`);
  } finally { state.deletingRuns = false; updateRunSelection(); }
}
function renderRunList(box, runs, view) {
  const revision = `${state.selectedRuns[view]}:${runs.map((r) => `${r.id}:${r.status}:${r.done}`).join('|')}`;
  if (box.dataset.revision === revision) return;
  box.dataset.revision = revision; box.replaceChildren();
  if (view === 'compose' && runs.length) box.append(el('p', { class: 'hint' }, '其他正在执行或等待的批次'));
  for (const r of runs) {
    const button = el('button', { class: `run-row${state.selectedRuns[view] === r.id ? ' selected' : ''}`, 'aria-pressed': String(state.selectedRuns[view] === r.id) }); const title = el('span', { class: 'run-title' }, r.name); title.append(el('small', {}, new Date(r.created_at).toLocaleString()), el('small', {}, `${r.accounts.length} 个账户 · ${fingerprintRoundText(r)}`)); button.append(title, el('span', { class: `badge ${r.status}` }, labels[r.status] || r.status), el('progress', { max: r.total || 1, value: r.done }), el('span', { class: 'muted' }, `${r.done}/${r.total}`)); button.onclick = guard(async () => { if (state.deletingRuns) return; await selectRun(r.id, view); await refreshRuns(); });
    if (view === 'history') { const item = el('div', { class: 'history-run' }), check = el('input', { type: 'checkbox', 'data-run-id': r.id, 'aria-label': `选择批次 ${r.name} · ${new Date(r.created_at).toLocaleString()}` }); check.checked = state.markedRuns.has(r.id); check.disabled = isActiveRun(r) || state.deletingRuns; check.onchange = () => { check.checked ? state.markedRuns.add(r.id) : state.markedRuns.delete(r.id); updateRunSelection(); }; item.append(check, button); box.append(item); } else box.append(button);
  }
  if (view === 'history' && !runs.length) box.append(el('div', { class: 'empty' }, '还没有历史记录。开始测试后会自动保存。'));
}
function fingerprintRoundText(run) {
  if (!run.settings?.fingerprint) return run.suite.questions.length + ' 道题';
  if (run.parent_id) return run.total + ' 个重试项';
  return run.settings.fingerprint.recheck ? '存疑复查 · 最多 3 轮' : run.suite.questions.length + ' 轮指纹';
}
function syncRoundFilter(detail) {
  const select = $('#question-filter'), previous = select.value;
  const available = new Set(detail.results.map((r) => r.question));
  if (select.options.length === available.size) return;
  select.replaceChildren();
  detail.run.suite.questions.forEach((q, i) => {
    if (available.has(i)) select.append(el('option', { value: i }, detail.run.settings.fingerprint ? q.name : `${i+1}. ${q.name}`));
  });
  if (previous && available.has(Number(previous))) select.value = previous;
}
async function selectRun(id, view = state.tab) {
  if (state.deletingRuns) return;
  state.selectedRuns[view] = id;
  if (view === 'compose') localStorage.setItem('account_eval_current_run', id);
  if (state.tab === view) { $('#run-detail').hidden = true; const empty = $(`#${view === 'compose' ? 'live' : 'history'}-empty`); empty.textContent = '正在加载批次结果…'; empty.hidden = false; }
  const detail = await api(`runs/${id}`);
  if (state.tab !== view || state.selectedRuns[view] !== id) return;
  state.cache.clear(); state.resultLimit = 24; state.detail = detail; state.detailView = view;
  const host = $(`#${view === 'compose' ? 'live' : 'history'}-detail`), panel = $('#run-detail');
  if (panel.parentElement !== host) {
    // Moving a loaded iframe restarts its scripts while the panel is hidden.
    $('#results').replaceChildren();
    $('#results').dataset.revision = '';
    host.append(panel);
  }
  $('#compare-label').textContent = detail.run.settings.fingerprint ? '按轮次对比' : '按题目对比';
  $('#question-filter').replaceChildren();
  $('#result-filter').value = '';
  $('#live-empty').hidden = !!state.selectedRuns.compose; $('#history-empty').hidden = !!state.selectedRuns.history;
  await renderDetail();
}
async function refreshDetail() { const view = state.tab, id = state.detail.run.id; const detail = await api(`runs/${id}`); if (state.tab !== view || state.detailView !== view || state.detail?.run.id !== id || state.selectedRuns[view] !== id) return; state.detail = detail; await renderDetail(); }
function updateRetryAction() {
  if (!state.detail) return;
  const active = isActiveRun(state.detail.run), failed = state.detail.results.filter((r) => !['queued', 'running', 'completed'].includes(r.status)).length, button = $('#retry-run');
  button.disabled = state.retrying || active || !failed;
  const round = $('#retry-round');
  round.hidden = !state.detail.run.settings.fingerprint;
  round.disabled = button.disabled;
  button.textContent = state.retrying ? '正在创建重试…' : `一键重试失败项（${failed}）`;
  $('#retry-hint').textContent = active ? '等待本批次结束后，可一键重试失败 / 中断项。' : !round.hidden ? '默认补齐缺失和无效样本，分布异常的样本自动换题。整轮重测会重新请求失败轮次的全部样本。' : '重试本批次全部题目的失败 / 中断项，沿用原参数并保留原始结果。';
}
async function renderDetail() {
  if (state.detailView !== state.tab || state.selectedRuns[state.tab] !== state.detail.run.id) return;
  const { run } = state.detail; $('#run-detail').hidden = false; $('#detail-title').textContent = run.name;
  syncRoundFilter(state.detail);
  $('#detail-status').textContent = labels[run.status] || run.status; $('#detail-status').className = `badge ${run.status}`;
  $('#detail-meta').textContent = `${new Date(run.created_at).toLocaleString()} · ${run.accounts.length} 个账户 · ${fingerprintRoundText(run)} · 并发 ${run.settings.concurrency} · 单题 ${run.settings.timeout_seconds}s${run.parent_id ? ' · 失败项重试批次' : ''}`;
  $('#run-snapshot').textContent = JSON.stringify({ questions: run.fingerprint_challenges || run.suite.questions, settings: run.settings, accounts: run.accounts }, null, 2);
  const active = isActiveRun(run); $('#cancel-run').hidden = !active; $('#cancel-run').disabled = run.status === 'cancelling'; $('#delete-run').hidden = state.tab !== 'history' || active; updateRetryAction();
  $('#detail-progress').max = run.total || 1; $('#detail-progress').value = run.done; $('#detail-progress-text').textContent = `${run.done} / ${run.total} 完成`;
  const counts = { queued: 0, running: 0, completed: 0, failed: 0 }; for (const r of state.detail.results) counts[r.status in counts ? r.status : 'failed']++;
  $('#result-counts').replaceChildren(); for (const [status, label] of [['queued', '等待'], ['running', '执行中'], ['completed', '完成'], ['failed', '失败 / 中断']]) { const count = el('div', { class: `count ${status}` }); count.append(el('strong', {}, String(counts[status])), el('span', {}, label)); $('#result-counts').append(count); }
  await renderResults();
}
const previewPolicy = '<meta http-equiv="Content-Security-Policy" content="default-src \'none\'; script-src \'unsafe-inline\'; style-src \'unsafe-inline\'; img-src data: blob:; font-src data:; connect-src \'none\'; form-action \'none\'; base-uri \'none\'">';
function fitPreview() {
  const artwork = document.querySelectorAll('svg:not(svg svg), canvas, img');
  if (!artwork.length) return;
  const root = document.documentElement;
  const style = document.createElement('style');
  document.head.append(style);
  function fit() {
    style.textContent = '';
    // Centered artwork can extend past the top and left, outside the scrollable area.
    let left = 0, top = 0, right = innerWidth, bottom = innerHeight;
    for (const node of artwork) {
      const box = node.getBoundingClientRect();
      if (!box.width || !box.height || box.right <= 0 || box.bottom <= 0 || box.top >= innerHeight || box.left >= innerWidth) continue;
      left = Math.min(left, box.left);
      top = Math.min(top, box.top);
      right = Math.max(right, box.right);
      bottom = Math.max(bottom, box.bottom);
    }
    if (left === 0 && top === 0 && right === innerWidth && bottom === innerHeight) return;
    // Keep long documents scrollable when another screen of content follows the artwork.
    if (root.scrollHeight - bottom >= innerHeight) return;
    const width = Math.max(right, root.scrollWidth) - left;
    const height = Math.max(bottom, root.scrollHeight) - top;
    const scale = Math.min(innerWidth / width, innerHeight / height);
    const x = (innerWidth - width * scale) / 2 - left * scale;
    const y = (innerHeight - height * scale) / 2 - top * scale;
    style.textContent = `html { overflow: hidden; transform-origin: 0 0; transform: translate(${x}px, ${y}px) scale(${scale}) } body { overflow: visible !important }`;
  }
  const observer = new ResizeObserver(fit);
  for (const node of artwork) observer.observe(node);
  window.addEventListener('resize', fit);
}
// Keep the layout measurable while the answer initializes its viewport.
const previewHead = previewPolicy + `<style>html { opacity: 0 !important }</style><script>
  ((cover) => {
    window.addEventListener('load', () => requestAnimationFrame(() => {
      try {
        if (document.querySelector('svg[viewBox*="NaN"], svg[viewBox*="Infinity"]')) {
          window.dispatchEvent(new Event('resize'));
        }
        (${fitPreview})();
      } finally {
        cover.remove();
      }
    }));
  })(document.currentScript.previousElementSibling);
</script>`;
function showPreview(content, title, html) {
  const frame = el('iframe', { sandbox: 'allow-scripts', title, referrerpolicy: 'no-referrer' });
  content.append(frame);
  // Scripts can read a zero-sized viewport until the first layout.
  const observer = new ResizeObserver(([{ contentRect }]) => {
    if (!frame.isConnected) return observer.disconnect();
    if (!contentRect.width || !contentRect.height) return;
    observer.disconnect();
    frame.srcdoc = previewHead + html;
  });
  observer.observe(frame);
}
function download(name, content, type = 'text/plain;charset=utf-8') { const url = URL.createObjectURL(new Blob([content], { type })); const a = el('a', { href: url, download: name.replace(/[\\/:*?"<>|\x00-\x1f]/g, '_') }); document.body.append(a); a.click(); a.remove(); setTimeout(() => URL.revokeObjectURL(url), 1000); }
function fingerprintReview(rows, result) {
  const verdict = result.fingerprint?.verdict;
  const text = {
    match: '与请求型号相符',
    mismatch: '第一候选与请求型号不同，建议换题复查',
    unknown: '库内无法核对该型号，请检查别名和收录情况',
    low: '置信度低于 75%，建议换题复查',
    abnormal: '样本分布异常，请换题重测',
  }[verdict];
  if (!text) return null;
  const rounds = rows.filter((r) => r.account_id === result.account_id && r.model === result.model && r.status === 'completed' && r.fingerprint?.build === result.fingerprint.build && r.fingerprint?.sdk === result.fingerprint.sdk);
  if (rounds.length < 2 || result.status !== 'completed') return { text, match: verdict === 'match' };
  const different = new Map();
  for (const r of rounds) {
    const f = r.fingerprint;
    if (f.verdict === 'mismatch' && f.leader) {
      different.set(f.leader, (different.get(f.leader) || 0) + 1);
    }
  }
  const repeated = [...different].filter(([, count]) => count >= 2);
  if (repeated.length) return { text: '重点复核，' + repeated.map(([name, count]) => `${rounds.length} 轮中有 ${count} 轮以至少 75% 的置信度指向 ${name}`).join('、') + '。建议用官方渠道对照。' };
  if (different.size) return { text: '各轮结论有分歧，尚未两次高置信地指向同一其他型号。' };
  const matches = rounds.filter((r) => r.fingerprint?.verdict === 'match').length;
  if (matches) return { text: `${rounds.length} 轮中有 ${matches} 轮以至少 75% 的置信度匹配请求型号。`, match: matches >= 2 };
  return { text };
}
function renderFingerprint(box, result, challenges) {
  const report = result.fingerprint, a = report?.analysis;
  box.className = 'fingerprint-result';
  if (['queued', 'running'].includes(result.status) && !a) {
    box.append(el('p', {class: 'muted'}, result.status === 'queued' ? '等待采样' : `已返回 ${report?.collected || 0} / ${challenges.length} 个样本`));
    return;
  }
  const review = fingerprintReview(state.detail.results, result);
  if (review) box.append(el('p', {class: review.match ? 'fp-match' : 'fp-review'}, review.text));
  if (result.status === 'running') box.append(el('p', {class: 'hint'}, '正在独立核对分词器…'));
  if (a && report.verdict !== 'abnormal') {
    const title = a.prediction_name && a.results.length ? '第一候选 · ' + a.prediction_name : a.decision === 'not_model' ? '数列特征不像语言模型回答' : '有效样本不足，无法排名';
    box.append(el('strong', {class: 'fp-prediction'}, title));
    const confidence = a.probability == null ? '无置信度' : `库内置信度 ${(a.probability * 100).toFixed(2)}%`;
    box.append(el('p', {class: 'hint'}, `${a.used_outputs} / ${challenges.length} 个有效样本 · ${confidence}`));
    if (a.results.length) {
      if (result.model) {
        const rank = a.results.findIndex((candidate) => candidate.model === (report.reference_model || result.model));
        const name = report.reference_model ? `${result.model}（库内名称 ${report.reference_model}）` : result.model;
        box.append(el('p', {class: 'fp-model-check'}, rank < 0 ? `参考库未收录请求型号 ${result.model} 这个名称。` : `请求型号 ${name} 排第 ${rank + 1} / ${a.results.length}。`));
      }
      const ranks = el('ol', {class: 'fp-ranks', 'aria-label': '前五个候选模型'});
      for (const candidate of a.results.slice(0, 5)) {
        const row = el('li'), name = el('span', {}, candidate.display_name || candidate.model);
        const score = candidate.probability == null ? `排名分 ${candidate.score.toFixed(2)}` : `${(candidate.probability * 100).toFixed(2)}%`;
        row.append(name, el('small', {}, score)); ranks.append(row);
      }
      box.append(ranks, el('p', {class: 'hint'}, '排名仅在已收录模型间比较。'));
    }
  }
  const probe = report?.tokenizer;
  if (probe) {
    const value = probe.error || [probe.name, probe.status].filter(Boolean).join(' · ') || '未完成';
    box.append(el('p', {class: probe.error || probe.status === '不一致' ? 'fp-review' : 'hint'}, `分词器 · ${value}（${probe.requests} 次请求，独立参考）`));
  }
  if (report?.build) box.append(el('p', {class: 'hint'}, (report.sdk ? 'SDK ' + report.sdk + ' · ' : '') + '参考库版本 · ' + report.build));
  for (const [i, sample] of (report?.samples || []).entries()) {
    const ch = sample.replacement || challenges[i], detail = el('details');
    const status = sample.status === 'queued' ? '未采集' : labels[sample.status] || sample.status;
    detail.append(el('summary', {}, `样本 ${i+1} · ${sample.abnormal ? '分布异常' : sample.reused ? '沿用上次' : sample.capped ? '已收齐，提前停止' : status}${sample.replacement ? ' · 已换题' : ''} · ${sample.count} / ${ch?.expected_count ?? "?"} 个整数 · ${(sample.duration_ms / 1000).toFixed(1)}s`));
    detail.append(el('p', {class: 'hint'}, '挑战原文'), el('pre', {}, ch?.prompt || '原始挑战缺失'));
    if (sample.error) detail.append(el('p', {class: 'error-text'}, [sample.failure_stage, sample.error].filter(Boolean).join(' · ')));
    if (sample.text) detail.append(el('p', {class: 'hint'}, '账户回答'), el('pre', {}, sample.text));
    box.append(detail);
  }
}
function outputUsage(result) {
  const tokens = result.output_tokens;
  if (result.output_known || (!result.fingerprint && tokens > 0)) return `输出 ${tokens} tokens`;
  return tokens > 0 ? `已知输出 ${tokens} tokens（总量未知）` : '输出用量未知';
}
async function renderResults() {
  if (!state.detail) return;
  const detail = state.detail, runID = detail.run.id, q = Number($('#question-filter').value), filter = $('#result-filter').value;
  const all = detail.results.filter((r) => r.question === q && (!filter || (['pass', 'fail', 'review'].includes(filter) ? r.mark === filter : filter === 'failed' ? ['failed', 'incomplete', 'interrupted', 'cancelled'].includes(r.status) : r.status === filter)));
  const visible = all.slice(0, state.resultLimit);
  await Promise.all(visible.map(async (r) => {
    const ready = r.status !== 'queued' && (r.status !== 'running' || r.fingerprint?.leader);
    if (ready && state.cache.get(r.id)?.status !== r.status) state.cache.set(r.id, await api(`results/${r.id}`));
  }));
  if (state.detail !== detail || state.detailView !== state.tab || state.selectedRuns[state.tab] !== runID || Number($('#question-filter').value) !== q || $('#result-filter').value !== filter) return;
  const container = $('#results'); const revision = `${detail.run.status}:${detail.run.done}:${visible.map((r) => `${r.id}:${r.status}:${r.mark}:${r.fingerprint?.collected || 0}:${r.fingerprint?.verdict || ''}`).join('|')}`;
  if (container.dataset.revision === `${runID}:${q}:${filter}:${revision}`) return;
  container.dataset.revision = `${runID}:${q}:${filter}:${revision}`; container.replaceChildren();
  for (const summary of visible) {
    const result = { ...summary, ...state.cache.get(summary.id), mark: summary.mark }, account = detail.run.accounts.find((a) => a.id === result.account_id), question = detail.run.suite.questions[q];
    const config = el('div', { class: 'card-config' }); config.append(el('small', { class: 'model-name' }, result.model || detail.run.settings.models[account?.platform] || ''));
    if (['openai', 'openai_compatible'].includes(account?.platform)) { const reasoning = detail.run.settings.reasoning; config.append(el('span', { class: 'reasoning-badge' }, `推理：${reasoning ? `${reasoning}${reasoningLabels[reasoning] ? `（${reasoningLabels[reasoning]}）` : ''}` : '模型默认'}`)); }
    const card = el('article', { class: 'result-card', 'data-platform': platformTone(account?.platform), 'data-status': result.status }), head = el('div', { class: 'card-head' }), title = el('h3', {}, account?.name || String(result.account_id)); title.append(el('small', { class: 'account-id' }, `#${result.account_id}`)); const row = el('div', { class: 'card-title' }); row.append(title, el('span', { class: `badge ${result.status}` }, labels[result.status] || result.status)); head.append(row, config); const metrics = el('div', { class: 'result-metrics' }); metrics.append(el('span', {}, `${(result.duration_ms / 1000).toFixed(1)}s`), el('span', {}, outputUsage(result))); head.append(metrics); card.append(head);
    if (result.error) card.append(el('div', { class: 'error-text' }, [result.failure_stage, result.error].filter(Boolean).join(' · ')));
    const content = el('div'); let preview = !!result.html;
    const showContent = () => { content.replaceChildren(); if (preview && result.html) { showPreview(content, `${account?.name || result.account_id} 的 HTML 结果`, result.html); } else if (['queued', 'running'].includes(result.status)) { content.append(el('div', { class: `result-waiting ${result.status}` }, result.status === 'running' ? '正在请求上游，回答完成后显示在这里…' : detail.run.status === 'queued' ? '等待前面的批次结束后开始…' : '等待空闲并发，或该账户的上一题完成…')); } else { let answer = result.answer || '没有文本输出'; if (question.format === 'json') { try { answer = JSON.stringify(JSON.parse(answer), null, 2); } catch {} } content.append(el('pre', {}, answer)); } }; if (detail.run.settings.fingerprint) renderFingerprint(content, result, detail.run.fingerprint_challenges?.[q] || []); card.append(content);
    const actions = el('div', { class: 'card-actions' });
    if (result.html) { const toggle = el('button', {}, '预览 / 原文'); toggle.onclick = () => { preview = !preview; showContent(); }; const html = el('button', {}, '下载 HTML'); html.onclick = () => download(`${account?.name}-${question.name}.html`, result.html, 'text/html;charset=utf-8'); actions.append(toggle, html); }
    if (result.answer) { const raw = el('button', {}, '下载原文'); raw.onclick = () => download(`${account?.name}-${question.name}.txt`, result.answer); actions.append(raw); }
    const mark = el('select', { 'aria-label': `标记 ${account?.name || result.account_id} 的结果` }); for (const [value, text] of [['', '未标记'], ['pass', '通过'], ['fail', '不通过'], ['review', '待复核']]) mark.append(el('option', { value }, text)); mark.value = result.mark; mark.disabled = ['queued', 'running'].includes(result.status); mark.onchange = guard(async () => { await api(`results/${result.id}`, { method: 'PATCH', body: JSON.stringify({ mark: mark.value }) }); summary.mark = mark.value; container.dataset.revision = ''; }); actions.append(mark); card.append(actions); container.append(card); if (!detail.run.settings.fingerprint) showContent();
  }
  if (!visible.length) container.append(el('div', { class: 'empty' }, '没有符合条件的结果'));
  $('#more-results').hidden = visible.length >= all.length;
}
function fillCatalogFilters() {
  const previous = Object.fromEntries(['platform-filter', 'type-filter', 'group-filter'].map((id) => [id, $(`#${id}`).value]));
  $('#platform-filter').replaceChildren(el('option', { value: '' }, '全部平台')); for (const p of [...new Set(state.accounts.map((a) => a.platform))]) $('#platform-filter').append(el('option', { value: p }, platformLabels[p] || p));
  $('#type-filter').replaceChildren(el('option', { value: '' }, '全部类型')); for (const t of new Set([...Object.keys(typeLabels), ...state.accounts.map((a) => accountType(a.type))])) $('#type-filter').append(el('option', { value: t }, typeLabels[t] || t));
  $('#group-filter').replaceChildren(el('option', { value: '' }, '全部分组'), el('option', { value: 'ungrouped' }, '未分配分组')); for (const g of state.groups) $('#group-filter').append(el('option', { value: g.id }, g.name));
  for (const [id, value] of Object.entries(previous)) { const select = $(`#${id}`); select.value = [...select.options].some((o) => o.value === value) ? value : ''; }
}
async function boot() {
  const [catalog, suites] = await Promise.all([api('catalog'), api('suites')]);
  setAccess(true);
  state.accounts = catalog.accounts; state.groups = catalog.groups; state.suites = suites;
  fillCatalogFilters();
  editSuite(suites[0] || blankSuite()); renderAccounts(); renderModels();
  $('#concurrency').value = savedSettings.concurrency || 4; $('#timeout').value = savedSettings.timeout_seconds || 1200; $('#max-tokens').value = savedSettings.max_tokens || 0;
  await refreshRuns();
}
document.querySelectorAll('[data-tab]').forEach((b) => { b.onclick = () => tab(b.dataset.tab); });
$('#suite-select').onchange = () => { const suite = state.suites.find((s) => s.id === $('#suite-select').value); if (suite) editSuite(suite); };
$('#suite-name').oninput = dirty;
$('#new-suite').onclick = () => editSuite({ id: '', name: '新题组', questions: [{ name: '问题 1', prompt: '', format: 'text' }] });
$('#copy-suite').onclick = () => { state.suite.name = $('#suite-name').value; editSuite({ ...structuredClone(state.suite), id: '', name: `${state.suite.name}（副本）` }); };
$('#delete-suite').onclick = guard(async () => { if (!state.suite.id) return; if (!confirm('删除此题组？已创建的任务和历史结果会保留。')) return; await api(`suites/${state.suite.id}`, { method: 'DELETE' }); state.suites = await api('suites'); editSuite(state.suites[0] || blankSuite()); });
$('#add-question').onclick = () => { state.suite.questions.push({ name: `问题 ${state.suite.questions.length + 1}`, prompt: '', format: 'text' }); renderQuestions(); dirty(); estimate(); };
$('#save-suite').onclick = guard(async () => { await saveSuite(); notice('题组已保存，下次可以直接使用'); });
$('#use-suite').onclick = guard(async () => { const suite = await saveSuite(); state.testSuiteID = suite.id; document.querySelector('[name="eval-mode"][value="suite"]').checked = true; fillSuites(); tab('compose'); notice('题组已保存，选择账户后即可开始测试'); });
$('#test-suite').onchange = () => { state.testSuiteID = $('#test-suite').value; renderTestSuite(); };
$('#reasoning').onchange = () => { if ($('#fp-mode').checked) fingerprintReasoning = $('#reasoning').value; else manualReasoning = $('#reasoning').value; renderReasoning(); };
$('#open-library').onclick = () => tab('library');
$('#edit-test-suite').onclick = () => { if (testSuite()) editSuite(testSuite()); tab('library'); };
$('#back-to-test').onclick = () => tab('compose');
$('#open-history').onclick = () => tab('history');
$('#refresh-models').onclick = guard(async () => { const catalog = await api('catalog'); state.accounts = catalog.accounts; state.groups = catalog.groups; state.selected = new Set([...state.selected].filter((id) => state.accounts.some((a) => a.id === id))); fillCatalogFilters(); renderAccounts(); selectionChanged(); notice('已刷新主站渠道与账户模型配置'); });
for (const id of accountFilterIDs) $(`#${id}`).addEventListener(id === 'account-search' ? 'input' : 'change', renderAccounts);
$('#reset-filters').onclick = () => { for (const id of accountFilterIDs) $(`#${id}`).value = ''; renderAccounts(); };
$('#select-visible').onclick = () => { visibleAccounts().forEach((a) => state.selected.add(a.id)); renderAccounts(); selectionChanged(); };
$('#clear-selection').onclick = () => { state.selected.clear(); renderAccounts(); selectionChanged(); };
document.querySelectorAll('[name="eval-mode"]').forEach((input) => { input.onchange = guard(async () => {
  renderReasoning();
  estimate();
  if ($('#fp-mode').checked) await refreshFingerprintEnvironment();
}); });
for (const id of ['fp-count', 'fp-rounds', 'fp-parallel', 'fp-strict', 'fp-recheck', 'fp-tokenizer']) $(`#${id}`).oninput = estimate;
$('#start-run').onclick = guard(async () => {
  if (state.busy || $('#start-run').disabled) return;
  state.busy = true; estimate();
  try {
    const settings = settingsFromForm(), payload = { account_ids: [...state.selected], settings: { ...settings } };
    if ($('#fp-mode').checked) {
      payload.settings.fingerprint = fingerprintOptions();
      payload.name = $('#fp-name').value.trim();
    }
    else payload.suite_id = testSuite().id;
    const run = await submitRun('runs', payload);
    localStorage.setItem('account_eval_settings', JSON.stringify(settings));
    await state.refreshing;
    await selectRun(run.id, 'compose');
    await refreshRuns();
    $('#live-section').scrollIntoView({ behavior: 'smooth', block: 'start' });
    notice('任务已加入队列，下方会自动更新进度和结果');
  } finally { state.busy = false; estimate(); }
});
$('#refresh-runs').onclick = guard(refreshRuns);
$('#select-all-runs').onchange = () => { state.markedRuns = new Set($('#select-all-runs').checked ? state.runs.filter((r) => !isActiveRun(r)).map((r) => r.id) : []); updateRunSelection(); };
$('#delete-selected-runs').onclick = guard(() => confirmRunDeletion(state.runs.filter((r) => state.markedRuns.has(r.id))));
$('#delete-run').onclick = guard(() => confirmRunDeletion([state.detail.run]));
$('#delete-runs-dialog').addEventListener('close', guard(async () => { const ids = pendingDeleteRuns; pendingDeleteRuns = []; if ($('#delete-runs-dialog').returnValue === 'delete') await deleteRuns(ids); }));
$('#cancel-run').onclick = guard(async () => { await api(`runs/${state.detail.run.id}/cancel`, { method: 'POST' }); await refreshRuns(); });
async function retryRun(fullRound) {
  if (state.retrying || !state.detail || $('#retry-run').disabled) return;
  if (fullRound && !confirm('将重新请求失败轮次的所有样本，包括已成功的样本，可能产生额外用量。继续吗？')) return;
  state.retrying = true; updateRetryAction();
  try {
    const run = await submitRun(`runs/${state.detail.run.id}/retry${fullRound ? '?mode=round' : ''}`);
    await state.refreshing;
    state.selectedRuns.compose = run.id;
    await tab('compose');
    $('#live-section').scrollIntoView({ behavior: 'smooth', block: 'start' });
    notice(`已创建${fullRound ? '整轮重测' : '重试'}批次，共 ${run.total} 个失败 / 中断项`);
  } finally { state.retrying = false; updateRetryAction(); }
}
$('#retry-run').onclick = guard(() => retryRun(false));
$('#retry-round').onclick = guard(() => retryRun(true));
$('#export-run').onclick = guard(async () => { const detail = state.detail; const results = []; for (const r of detail.results) results.push(await api(`results/${r.id}`)); download(`${detail.run.name}.json`, JSON.stringify({ run: detail.run, results }, null, 2), 'application/json'); });
for (const id of ['question-filter', 'result-filter']) $(`#${id}`).onchange = guard(async () => { state.resultLimit = 24; await renderResults(); });
$('#more-results').onclick = guard(async () => { state.resultLimit += 24; await renderResults(); });
$('#menu-url').value = `${location.origin}/account-eval/`;
$('#icon-file').onchange = guard(async () => { const file = $('#icon-file').files[0]; if (!file) return; if (file.size > 10240) throw new Error('SVG 文件不能超过 10KB'); const result = await api('icon', { method: 'POST', body: JSON.stringify({ svg: await file.text() }) }); state.icon = result.svg; $('#icon-preview').src = `data:image/svg+xml;charset=utf-8,${encodeURIComponent(state.icon)}`; notice('SVG 已校验，请点击更新入口保存'); });
$('#reset-icon').onclick = async () => { state.icon = await (await fetch('icon.svg')).text(); $('#icon-preview').src = 'icon.svg'; $('#icon-file').value = ''; };
$('#install-menu').onclick = guard(async () => { await api('menu', { method: 'POST', body: JSON.stringify({ label: $('#menu-label').value, url: $('#menu-url').value, icon_svg: state.icon }) }); notice('管理员入口已保存，刷新主站侧栏即可看到'); });
$('#reconnect').onclick = guard(boot);
function redirectRecords() {
  if (location.hash !== '#records') return false;
  location.replace('records.html');
  return true;
}
window.addEventListener('hashchange', redirectRecords);
if (!redirectRecords()) guard(boot)();
setInterval(() => { if (!document.hidden && !$('#workbench').hidden && !state.busy && !state.retrying && ['compose', 'history'].includes(state.tab) && state.runs.some(isActiveRun)) refreshRuns(true).catch((error) => notice(error.message, true)); }, 2500);
