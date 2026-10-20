import {
  $,
  LatestRequest,
  api,
  escapeHTML,
  formatCount,
  formatMs,
  formatPct,
  formatTime,
  latencyMetricClass,
  normalizeStatus,
  slowLatencyThresholdMs,
  sourceLabel
} from './shared.js';
import { renderShareDonut } from './usage.js';

export class HistoryDialog {
  #requests = new LatestRequest();
  #dialog;

  constructor() {
    this.#dialog = $('#historyDialog');
    $('#closeDialog').addEventListener('click', () => this.close());
    this.#dialog.addEventListener('close', () => this.#requests.invalidate());
    this.#dialog.addEventListener('cancel', () => this.#requests.invalidate());
    this.#dialog.addEventListener('click', (event) => {
      if (event.target === this.#dialog) this.close();
    });
  }

  close() {
    this.#dialog.close();
  }

  async open(target, name, { startAt, endAt, periodLabel = '最近 24 小时' } = {}) {
    const requestId = this.#requests.begin();
    const groupHistory = String(target || '').startsWith('group:');
    $('#dialogTitle').textContent = name;
    setAccountColumnVisible(groupHistory);
    $('#historyBody').innerHTML = `<tr><td colspan="${groupHistory ? 4 : 3}">读取历史中...</td></tr>`;
    $('#historySummary').textContent = '';
    $('#historyAccountDistribution').hidden = true;
    $('#historyAccountDonutLayout').innerHTML = '';
    if (!this.#dialog.open) this.#dialog.showModal();
    try {
      const params = new URLSearchParams({ target, limit: '240' });
      if (startAt && endAt) {
        params.set('start_at', startAt);
        params.set('end_at', endAt);
      }
      const data = await api(`/api/v1/monitor/history?${params}`);
      if (!this.#requests.isCurrent(requestId) || !this.#dialog.open) return;
      this.#render(data, target, periodLabel);
    } catch (error) {
      if (!this.#requests.isCurrent(requestId) || !this.#dialog.open) return;
      $('#historyBody').innerHTML = `<tr><td colspan="${groupHistory ? 4 : 3}">${escapeHTML(error.message)}</td></tr>`;
    }
  }

  #render(data, target, periodLabel) {
    const items = data.items || [];
    const groupHistory = String(target || '').startsWith('group:');
    setAccountColumnVisible(groupHistory);
    const successful = items.filter(isSuccessful).length;
    const rateLimited = items.filter((item) => item?.health_reason === 'rate_limited').length;
    const availability = items.length ? successful * 100 / items.length : null;
    const availabilityLabel = groupHistory ? '真实请求可用率' : '记录可用率';
    const availabilityValue = availability === null ? '—' : formatPct(availability);
    const totalRequests = groupHistory ? Number(data.requests || 0) : items.length;
    const windowLabel = data.start_at && data.end_at
      ? `${periodLabel} · ${formatTime(data.start_at)} — ${formatTime(data.end_at)}`
      : periodLabel;
    $('#historySummary').innerHTML = `
      <span>${escapeHTML(windowLabel)} · ${groupHistory ? '分组真实请求记录' : '账户健康记录'} ${formatCount(totalRequests)}</span>
      <span>${groupHistory ? '展示记录' : ''}${availabilityLabel} ${availabilityValue}</span>
      ${groupHistory && totalRequests > items.length ? `<span>展示最近 ${formatCount(items.length)} 条请求</span>` : ''}
      ${rateLimited ? `<span>阶段性限速 ${rateLimited} 条</span>` : ''}
      <span>${groupHistory ? '每条真实请求标注实际经由账户' : '真实请求为首字，主动探测为首字节近似值'}</span>`;
    $('#historyBody').innerHTML = items.length
      ? items.map((item) => renderHistoryRow(item, groupHistory)).join('')
      : `<tr><td colspan="${groupHistory ? 4 : 3}">当前时间段没有历史记录</td></tr>`;
    $('#historyAccountDistribution').hidden = !groupHistory;
    if (groupHistory) {
      const accounts = (data.accounts || []).map((account) => ({
        name: historyAccountLabel(account, true),
        requests: account.requests
      }));
      renderShareDonut('historyAccountDonutLayout', accounts, { requests: totalRequests }, '当前时间段没有真实请求', '账户', 'requests');
    }
  }
}

function setAccountColumnVisible(groupHistory) {
  const header = $('#historyAccountHeader');
  if (header) header.hidden = !groupHistory;
}

function isSuccessful(item) {
  const status = displayHistoryStatus(item);
  return status === 'operational' || status === 'degraded';
}

function renderHistoryRow(item, groupHistory) {
  const status = displayHistoryStatus(item);
  const message = String(item.message || '请求失败');
  const account = historyAccountLabel(item, groupHistory);
  const firstByteTone = latencyMetricClass(item.first_byte_ms);
  const errorDetail = status === 'failed'
    ? `<small class="history-error" title="${escapeHTML(message)}">${escapeHTML(message)}</small>`
    : '';
  const reason = historyReasonLabel(item?.health_reason);
  const reasonDetail = reason ? `<small class="history-reason">${escapeHTML(reason)}</small>` : '';
  return `<tr>
    <td>${formatTime(item.checked_at)}<small class="history-source">${sourceLabel(item.source)}</small>${reasonDetail}${errorDetail}</td>
    ${groupHistory ? `<td class="history-account" title="${escapeHTML(account)}">${escapeHTML(account)}</td>` : ''}
    <td class="latency-value${firstByteTone ? ` ${firstByteTone}` : ''}">${formatMs(item.first_byte_ms)}</td>
    <td class="latency-value">${formatMs(item.latency_ms)}</td>
  </tr>`;
}

function historyAccountLabel(item, groupHistory) {
  const accountName = String(item?.account_name || '').trim();
  const accountID = Number(item?.account_id);
  if (accountName && Number.isSafeInteger(accountID) && accountID > 0 && accountName !== `账户 #${accountID}`) {
    return `${accountName} (#${accountID})`;
  }
  if (accountName) return accountName;
  if (Number.isSafeInteger(accountID) && accountID > 0) return `账户 #${accountID}`;
  return groupHistory ? '未知账户' : '当前账户';
}

function displayHistoryStatus(item) {
  const normalized = normalizeStatus(item?.status);
  if (normalized === 'failed' || normalized === 'error' || normalized === 'disabled') return 'failed';
  if (normalized === 'unknown') return 'unknown';
  if (item?.health_reason === 'rate_limited') return 'degraded';
  const latency = Number(item?.first_byte_ms);
  if (Number.isFinite(latency) && latency > 0) {
    return latency >= slowLatencyThresholdMs ? 'degraded' : 'operational';
  }
	if (normalized === 'degraded') return 'degraded';
	return 'operational';
}

function historyReasonLabel(reason) {
  if (reason === 'rate_limited') return '阶段性限速';
  if (reason === 'slow') return '首字延迟偏高';
  if (reason === 'upstream_error') return '上游错误';
  return '';
}
