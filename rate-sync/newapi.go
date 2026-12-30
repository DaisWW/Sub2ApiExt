package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

var errMarketScope = errors.New("上游 billing 仅返回市场 Key 作用域倍率")

type logLimitError struct{ retryAt int64 }

func (e logLimitError) Error() string {
	return "NewAPI 实时计费日志接口限流（HTTP 429）"
}

type marketLogPlan struct {
	retryAt, accountID, dueAt int64
}

// 先按域名选出到期最早的市场账号，再启动并发检查。仅有过限流的站点共用查账额度。
func (s *Syncer) planMarketLogs(channels []Channel) {
	plans := make(map[string]*marketLogPlan)
	for i := range channels {
		ch := &channels[i]
		_, host, err := s.config.rechargeDiscountForBaseURL(ch.BaseURL)
		if err != nil {
			continue
		}
		plan := plans[host]
		if plan == nil {
			plan = &marketLogPlan{}
			plans[host] = plan
		}
		ch.marketLogs = plan
		state := s.state.Rules[channelStateKeyForTarget(ch, "account")]
		if state == nil || (state.MarketLogCheckedAt == 0 && state.MarketLogQueuedAt == 0) ||
			state.Identity != channelIdentityForTarget(ch, "account") {
			continue
		}
		plan.retryAt = max(plan.retryAt, state.LogRetryAt)
		due := state.marketLogDue(ch)
		if plan.accountID == 0 || due < plan.dueAt {
			plan.accountID, plan.dueAt = ch.AccountID, due
		}
	}
}

func (state *RuleState) marketLogDue(ch *Channel) int64 {
	if state.MarketLogQueuedAt != 0 {
		return state.MarketLogQueuedAt
	}
	checked := state.MarketLogCheckedAt
	if checked == 0 || (ch.LastUsedAt != nil && ch.LastUsedAt.UnixMilli() >= checked) {
		return checked
	}
	due := checked + (15 * time.Minute).Milliseconds()
	if state.LogRetryAt > checked {
		return min(due, state.LogRetryAt)
	}
	return due
}

func (state *RuleState) logWait(now time.Time, ch *Channel, market bool) skipError {
	retryAt := state.LogRetryAt
	if market && ch.marketLogs != nil {
		retryAt = max(retryAt, ch.marketLogs.retryAt)
	}
	if now.UnixMilli() < retryAt {
		return skipError("计费日志限流，等待至 " + time.UnixMilli(retryAt).Format(time.DateTime))
	}
	if market && state.marketLogDue(ch) > now.UnixMilli() {
		return skipError("市场账号空闲，等待新请求或定期核账")
	}
	if market && ch.marketLogs != nil && ch.marketLogs.retryAt != 0 && ch.marketLogs.accountID != ch.AccountID {
		return skipError("同站市场账号轮流核账，等待下一轮")
	}
	return ""
}

const (
	newAPILogResponseLimit = 8 * 1024 * 1024
	newAPIConsumeLogType   = 2
	templateNewAPIRatio    = "newapi_pricing"
)

type groupRatioResponse struct {
	Success    bool               `json:"success"`
	Message    string             `json:"message"`
	GroupRatio map[string]float64 `json:"group_ratio"`
}

type newAPITokenLogResponse struct {
	Success bool             `json:"success"`
	Data    []newAPITokenLog `json:"data"`
}

type newAPITokenLog struct {
	ID        int64  `json:"id"`
	CreatedAt int64  `json:"created_at"`
	Type      int    `json:"type"`
	Group     string `json:"group"`
	Other     string `json:"other"`
}

type newAPILogDetails struct {
	GroupRatio *float64 `json:"group_ratio"`
}

func (s *Syncer) applyNewAPITemplate(ctx context.Context, channel *Channel, state *RuleState) (bool, error) {
	var pricing groupRatioResponse
	status, err := s.fetchUpstreamJSON(ctx, channel, "/api/pricing", "", &pricing)
	if err != nil {
		return false, err
	}
	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
		return false, nil
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden ||
		(status >= 200 && status < 300 && !pricing.Success && strings.TrimSpace(pricing.Message) != "") {
		return s.applyNewAPIBillingLog(ctx, channel, state, nil)
	}
	if status < 200 || status >= 300 {
		return false, fmt.Errorf("上游返回 HTTP %d", status)
	}
	if !pricing.Success {
		return false, nil
	}
	return s.applyNewAPIBillingLog(ctx, channel, state, pricing.GroupRatio)
}

func (s *Syncer) applyNewAPIBillingLog(ctx context.Context, channel *Channel, state *RuleState, ratios map[string]float64) (bool, error) {
	if _, exists := ratios[state.PriceKey]; ratios != nil && state.PriceKey != "" && !exists {
		state.resetPriceKey()
	}
	billingLog, err := s.fetchNewAPIBillingLog(ctx, channel)
	if err != nil {
		state.resetCandidate()
		return true, err
	}
	priceKey := strings.TrimSpace(billingLog.Group)
	upstreamRate, listed := ratios[priceKey]
	if listed {
		upstreamRate = round4(upstreamRate)
		if !validPositiveRate(upstreamRate) {
			state.resetCandidate()
			return true, fmt.Errorf("NewAPI group_ratio[%q] 无效", priceKey)
		}
	} else {
		// 市场或私有价格组可能不在公开价格表中，使用本轮已计费请求的倍率。
		upstreamRate, err = newAPILogGroupRatio(billingLog)
		if err != nil {
			state.resetPriceKey()
			return true, err
		}
		s.logger.Printf("[%s] 已读取最新计费日志: NewAPI 价格组 %s，实际计费倍率 %.4f", channelLabel(channel), priceKey, upstreamRate)
	}
	if state.PriceKey != priceKey {
		s.logger.Printf("[%s] 已通过真实请求日志确认 NewAPI 价格组: %s", channelLabel(channel), priceKey)
	}
	state.PriceKey = priceKey
	s.observeRate(channelLabel(channel), state, upstreamRate)
	return true, nil
}

func (s *Syncer) fetchNewAPIBillingLog(ctx context.Context, channel *Channel) (newAPITokenLog, error) {
	var logs newAPITokenLogResponse
	status, err := s.fetchUpstreamJSONWithLimit(ctx, channel, "/api/log/token", "", newAPILogResponseLimit, &logs)
	if err != nil {
		return newAPITokenLog{}, fmt.Errorf("读取 NewAPI Key 请求日志: %w", err)
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden ||
		status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
		return newAPITokenLog{}, fmt.Errorf("NewAPI 无法使用渠道 Key 读取实时计费日志（HTTP %d）", status)
	}
	if status < 200 || status >= 300 {
		return newAPITokenLog{}, fmt.Errorf("读取 NewAPI 实时计费日志返回 HTTP %d", status)
	}
	if !logs.Success {
		return newAPITokenLog{}, fmt.Errorf("NewAPI 实时计费日志响应无效")
	}
	return latestNewAPIBillingLog(logs.Data)
}

func latestNewAPIBillingLog(logs []newAPITokenLog) (newAPITokenLog, error) {
	latest := -1
	for i := range logs {
		if logs[i].Type != newAPIConsumeLogType {
			continue
		}
		if latest == -1 || logs[i].CreatedAt > logs[latest].CreatedAt ||
			(logs[i].CreatedAt == logs[latest].CreatedAt && logs[i].ID > logs[latest].ID) {
			latest = i
		}
	}
	if latest == -1 {
		return newAPITokenLog{}, fmt.Errorf("NewAPI 尚无已计费的真实请求日志，等待该 Key 产生正常请求")
	}
	if strings.TrimSpace(logs[latest].Group) == "" {
		return newAPITokenLog{}, fmt.Errorf("NewAPI 最新计费日志缺少价格组，无法完成本轮实时检查")
	}
	return logs[latest], nil
}

func newAPILogGroupRatio(billingLog newAPITokenLog) (float64, error) {
	if strings.TrimSpace(billingLog.Other) == "" {
		return 0, fmt.Errorf("NewAPI 最新计费日志缺少 other.group_ratio，无法完成本轮实时检查")
	}
	var details newAPILogDetails
	if err := json.Unmarshal([]byte(billingLog.Other), &details); err != nil {
		return 0, fmt.Errorf("NewAPI 最新计费日志 other 无法解析，无法完成本轮实时检查")
	}
	if details.GroupRatio == nil {
		return 0, fmt.Errorf("NewAPI 最新计费日志缺少 other.group_ratio，无法完成本轮实时检查")
	}
	upstreamRate := round4(*details.GroupRatio)
	if !validPositiveRate(upstreamRate) {
		return 0, fmt.Errorf("NewAPI 最新计费日志 other.group_ratio 无效，无法完成本轮实时检查")
	}
	return upstreamRate, nil
}
