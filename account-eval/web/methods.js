'use strict';

function pickedQuestions(prefix) {
  return [...$(`#${prefix}questions`).querySelectorAll('input:checked')].map((input) => input.question);
}

function fillQuestions(prefix, suites, ids, changed) {
  const box = $(`#${prefix}questions`), missing = new Set(ids), reset = [];
  const only = $(`#${prefix}only`);
  function filterSelected(enabled) {
    only.ariaPressed = String(enabled);
    only.textContent = enabled ? '查看全部' : '只看已选';
    box.className = 'question-picker' + (enabled ? ' only-picked' : '');
    if (enabled) for (const group of box.children) group.open = true;
    box.scrollTop = 0;
  }
  only.onclick = () => filterSelected(only.ariaPressed !== 'true');
  filterSelected(false);
  box.replaceChildren();
  box.scrollTop = 0;
  function group(name, questions, invalid = false) {
    const list = el('details', { class: invalid ? 'missing' : '' }), title = el('summary');
    const toggle = el('button', { type: 'button', class: 'subtle' }), count = el('span');
    title.append(toggle, count);
    list.append(title);
    const inputs = [];
    function sync() {
      const n = inputs.filter((input) => input.checked).length;
      count.textContent = `${name} · ${n}/${inputs.length}`;
      toggle.textContent = n === inputs.length ? '取消全选' : '全选';
      if (!n && only.ariaPressed === 'true' && !box.querySelector('input:checked')) filterSelected(false);
    }
    for (const q of questions) {
      const label = el('label', { class: 'fp-check' });
      const input = el('input', { type: 'checkbox', name: 'question_ids', value: q.id });
      input.checked = invalid || missing.delete(q.id);
      input.question = q;
      input.oninput = sync;
      inputs.push(input);
      const tag = invalid ? '失效' : q.benchmark === 'llmmap' ? '离线识别' : isGraded(q) ? '自动判分' : q.format === 'text' ? '文本' : q.format.toUpperCase();
      label.append(input, q.name, el('small', {}, tag));
      list.append(label);
      if (q.prompt) {
        const preview = el('details', { class: 'prompt' });
        preview.append(el('summary', {}, '查看题目'), el('pre', {}, q.prompt));
        list.append(preview);
      }
    }
    function selectAll(checked) {
      for (const input of inputs) input.checked = checked;
      sync();
    }
    toggle.onclick = (event) => {
      event.preventDefault();
      selectAll(inputs.some((input) => !input.checked));
      changed();
    };
    reset.push(() => selectAll(false));
    sync();
    list.open = invalid || inputs.some((input) => input.checked);
    if (invalid) box.prepend(list);
    else box.append(list);
  }
  for (const suite of suites) group(suite.name, suite.questions);
  if (missing.size) group('已失效，请取消勾选', [...missing].map((id) => ({ id, name: id })), true);
  $(`#${prefix}clear-questions`).onclick = () => { filterSelected(false); for (const clear of reset) clear(); changed(); };
  $(`#${prefix}question-hint`).textContent = suites.length ?
    '展开题组可逐题勾选，最多 100 题。' + (prefix === 'schedule-' ? '改题后下一轮生效。' : '支持跨组选择。') : '暂无已保存的题目，请先前往题库保存题组。';
  return missing;
}

function fillReferences(prefix, accounts, previous) {
  const select = $(`#${prefix}reference`);
  select.replaceChildren(el('option', { value: '' }, '请指定可信的对照账户'));
  for (const a of accounts) {
    const unavailable = prefix === 'schedule-' && accountStatus(a) !== 'active';
    select.append(el('option', { value: a.id }, `#${a.id} ${a.name}${unavailable ? '（当前不可调度）' : ''}`));
  }
  select.value = accounts.some((a) => a.id === Number(previous)) ? previous : '';
}

function fingerprintSummary(f) {
  return `指纹参数 · ${f.rounds} 轮 × ${f.count} 样本${f.strict ? ' · 严格' : ''}${f.tokenizer ? ' · 含分词器' : ''}`;
}

function methodSettings(prefix) {
  const met = $(`#${prefix}met`).checked, swap = $(`#${prefix}swap`).checked;
  $(`#${prefix}reference-label`).hidden = !met;
  $(`#${prefix}low-label`).hidden = !swap;
  return {
    ...(met ? { met_reference_id: Number($(`#${prefix}reference`).value) } : {}),
    ...(swap ? { swap_low: $(`#${prefix}low`).value } : {})
  };
}

function isGraded(q) { return !!q.expected || q.benchmark === 'logic'; }

function methodEstimate(questions, settings, accounts) {
  const { fingerprint: fp, met_reference_id: ref, swap_low: low, reasoning } = settings;
  const probes = questions.filter((q) => q.benchmark === 'llmmap').length;
  const repeated = questions.filter((q) => q.format !== 'html' && q.benchmark !== 'llmmap').length;
  const graded = questions.filter(isGraded).length;
  const levels = Object.keys(reasoningLabels);
  const unsupported = low && accounts.find((a) => {
    const info = a.model_metadata?.[settings.models?.[a.platform]];
    return info?.reasoning === false || (info?.supported_reasoning_levels?.length && !info.supported_reasoning_levels.includes(low));
  });
  const requests = questions.length + (fp ? fp.count * fp.rounds : 0) + (ref ? 2 * repeated : 0) + (low ? graded : 0);
  let issue = '';
  if (questions.length > 100) issue = '每次最多选择 100 道题';
  else if (!fp && !questions.length) issue = '请勾选指纹识别或至少一道题';
  else if (probes && probes !== 8) issue = 'LLMmap 需勾选同组全部 8 道题';
  else if (ref !== undefined && !repeated) issue = 'MET 需要文本或 JSON 题，LLMmap 除外';
  else if (ref !== undefined && (!ref || accounts.length < 2 || accounts.some((a) => a.platform !== accounts[0].platform || a.unsupported))) issue = 'MET 需选择同平台的对照账户和待测账户';
  else if (low && !graded) issue = 'SWAP 需要至少一道有标准答案的题';
  else if (low && accounts.some((a) => !['openai', 'openai_compatible'].includes(a.platform))) issue = 'SWAP 只支持 OpenAI 和 OpenAI Compatible';
  else if (low && levels.indexOf(low) >= levels.indexOf(reasoning)) issue = '请选择高于 SWAP 低档的推理强度';
  else if (unsupported) issue = `账户 #${unsupported.id} 不支持低档 ${low}，请选择其他 SWAP 等级`;
  const tips = [];
  if (ref && repeated === 1) tips.push('MET 只有一道可比较的题，难以检出分布差异。');
  if (low && graded < 8) tips.push('SWAP 少于 8 道可判分题，即使高档全胜也达不到证据阈值。');
  const breakdown = [fp && '指纹 ' + fp.count * fp.rounds, questions.length && '选题 ' + questions.length,
    ref && 'MET 加测 ' + 2 * repeated, low && 'SWAP 加测 ' + graded].filter(Boolean).join(' + ');
  return { requests, issue, note: tips.join(''), breakdown };
}
