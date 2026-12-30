package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

const templateUsageRatio = "sub2api_usage"

type Syncer struct {
	config            *Config
	source            ChannelSource
	client            *http.Client
	store             StateStore
	state             *State
	logger            *log.Logger
	upstreamClientsMu sync.Mutex
	upstreamClients   map[string]*http.Client
}

type skipError string

func (e skipError) Error() string {
	return string(e)
}

func NewSyncer(config *Config, source ChannelSource, client *http.Client, store StateStore, state *State, logger *log.Logger) *Syncer {
	return &Syncer{
		config:          config,
		source:          source,
		client:          client,
		store:           store,
		state:           state,
		logger:          logger,
		upstreamClients: make(map[string]*http.Client),
	}
}

func (s *Syncer) RunOnce(ctx context.Context, now time.Time) error {
	_, err := s.runCycle(ctx, now)
	return err
}

func (s *Syncer) runCycle(ctx context.Context, now time.Time) (bool, error) {
	startedAt := time.Now()
	if err := s.refreshAdminAPIKey(ctx); err != nil {
		return false, err
	}
	if s.config.AdminAPIKey == "" {
		s.logger.Printf("Admin API Key 尚未配置，本轮等待；配置后将自动开始同步")
		return false, nil
	}

	s.logger.Printf("开始自动发现并同步价格")
	channels, err := s.source.List(ctx)
	if err != nil {
		return false, fmt.Errorf("自动发现渠道: %w", err)
	}
	report := newSyncReport(s.syncTarget(), channels)
	if err := s.initializeImageCreaterRates(channels); err != nil {
		return false, err
	}
	previewGroup := s.config.DryRun && s.syncTarget() == "group"
	if previewGroup {
		original := s.state
		s.state = original.groupPreview()
		defer func() { s.state = original }()
	}
	stats := s.syncDiscoveredChannels(ctx, channels, now, report)
	if !previewGroup {
		if err := s.store.Save(s.state); err != nil {
			return false, err
		}
	}
	var summary string
	if report.target == "account" {
		summary = report.accountStatusSummary()
	} else {
		summary = fmt.Sprintf("检查正常=%d 暂不自动=%d 失败=%d", stats.normal, stats.skipped, stats.failed)
	}
	s.logger.Printf("同步检查完成: 可用绑定=%d 已检查=%d %s 耗时=%s",
		len(channels), stats.checked, summary, time.Since(startedAt).Round(time.Millisecond))
	s.logSyncReport(report)
	return report.healthy(), nil
}

func (s *Syncer) refreshAdminAPIKey(ctx context.Context) error {
	source, ok := s.source.(adminAPIKeySource)
	if !ok {
		return nil
	}
	adminAPIKey, err := source.AdminAPIKey(ctx)
	if err != nil {
		return err
	}
	s.config.AdminAPIKey = adminAPIKey
	return nil
}

func (s *Syncer) syncDiscoveredChannels(ctx context.Context, channels []Channel, now time.Time, report *syncReport) syncStats {
	handledGroups := make(map[int64]bool)
	if s.syncTarget() == "group" {
		handledGroups = s.syncSingleAccountGroups(ctx, channels, report)
		var usageErr error
		handledGroups, usageErr = s.syncGroupsFromUsage(ctx, channels, now, handledGroups, report)
		if usageErr != nil {
			report.markPendingGroups(reportStatusFailed, "等待下一轮", "分组用量统计失败")
			for groupID := range buildGroupBindings(channels) {
				handledGroups[groupID] = true
			}
			s.logger.Printf("分组历史成本校准失败: 本轮不探测上游，等待下一轮: %v", usageErr)
		}
		return s.runChannelChecks(ctx, channels, now, handledGroups, report)
	}
	channels, manualStats := s.filterManualAccounts(channels, report)
	handledAccounts, imageCreaterStats := s.syncImageCreaterAccounts(ctx, channels, now, report)
	remaining := make([]Channel, 0, len(channels))
	for _, channel := range channels {
		if !handledAccounts[channel.AccountID] {
			remaining = append(remaining, channel)
		}
	}
	s.planMarketLogs(remaining)
	regularStats := s.runChannelChecks(ctx, remaining, now, handledGroups, report)
	return syncStats{
		checked: manualStats.checked + imageCreaterStats.checked + regularStats.checked,
		normal:  imageCreaterStats.normal + regularStats.normal,
		skipped: manualStats.skipped + imageCreaterStats.skipped + regularStats.skipped,
		failed:  imageCreaterStats.failed + regularStats.failed,
	}
}

func (s *Syncer) filterManualAccounts(channels []Channel, report *syncReport) ([]Channel, syncStats) {
	if len(s.config.ManualAccountBaseURLs) == 0 {
		return channels, syncStats{}
	}
	remaining := make([]Channel, 0, len(channels))
	skipped := make(map[int64]bool)
	stats := syncStats{}
	for i := range channels {
		channel := &channels[i]
		baseURL, err := accountBaseKey(channel.BaseURL)
		if err != nil || !s.config.ManualAccountBaseURLs[baseURL] {
			remaining = append(remaining, *channel)
			continue
		}
		if skipped[channel.AccountID] {
			continue
		}
		skipped[channel.AccountID] = true
		stats.checked++
		stats.skipped++
		report.markChannel(channel, reportStatusManual)
		s.logger.Printf("[%s] 手动维护，保留当前账户倍率 %.4f", channelLabel(channel), channel.AccountRateMultiplier)
	}
	return remaining, stats
}
