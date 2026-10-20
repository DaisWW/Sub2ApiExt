package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/DaisWW/Sub2ApiExt/monitoring/internal/model"
)

const historyQuery = `
WITH authorized_target AS (
    SELECT target_key, kind, entity_id, source_updated_at,
           last_channel_error_at, last_channel_error_class,
           last_channel_error_status_code, last_channel_error_resolved_at
    FROM monitoring_targets
    WHERE target_key = $1 AND active = TRUE AND kind = 'account'
    UNION ALL
    SELECT $1, 'group',
           CASE WHEN SPLIT_PART($1, ':', 2) = 'unassigned' THEN NULL
                ELSE SPLIT_PART($1, ':', 2)::bigint END,
           NULL::timestamptz, NULL::timestamptz, NULL::text,
           NULL::integer, NULL::timestamptz
    WHERE SPLIT_PART($1, ':', 1) = 'group'
), account_error_events AS (
    SELECT auth.target_key, auth.entity_id AS account_id,
           auth.last_channel_error_at AS created_at,
           auth.last_channel_error_status_code AS status_code,
           NULLIF(BTRIM(auth.last_channel_error_class), '') AS error_class
    FROM authorized_target auth
    WHERE auth.kind = 'account'
      AND auth.last_channel_error_at IS NOT NULL
      AND auth.last_channel_error_at >= $3 AND auth.last_channel_error_at < $4
      AND (auth.source_updated_at IS NULL
           OR auth.last_channel_error_at >= auth.source_updated_at - INTERVAL '2 minutes')
      AND (auth.last_channel_error_resolved_at IS NULL
           OR auth.last_channel_error_at > auth.last_channel_error_resolved_at)
), combined AS NOT MATERIALIZED (
SELECT monitoring_checks.target_key, monitoring_checks.kind, monitoring_checks.entity_id, monitoring_checks.group_id,
       NULL::bigint AS account_id, '' AS account_name,
       monitoring_checks.status, monitoring_checks.health_reason, monitoring_checks.latency_ms, monitoring_checks.first_byte_ms,
       monitoring_checks.status_code, monitoring_checks.error_class, monitoring_checks.message,
       monitoring_checks.checked_at, monitoring_checks.source
FROM monitoring_checks
JOIN authorized_target auth ON auth.target_key = monitoring_checks.target_key
WHERE monitoring_checks.checked_at >= $3 AND monitoring_checks.checked_at < $4
  AND auth.kind = 'account'
  AND monitoring_checks.source IN ('probe', 'request_error')
UNION ALL
SELECT 'account:' || usage_logs.account_id::text, 'account', usage_logs.account_id, usage_logs.group_id,
       usage_logs.account_id,
       COALESCE(NULLIF(BTRIM(a.name), ''), CASE
           WHEN usage_logs.account_id IS NULL THEN '未知账户'
           ELSE '账户 #' || usage_logs.account_id::text
       END),
       CASE WHEN usage_logs.first_token_ms >= 20000 THEN 'degraded' ELSE 'operational' END,
       CASE WHEN usage_logs.first_token_ms >= 20000 THEN 'slow' ELSE '' END,
       usage_logs.duration_ms, usage_logs.first_token_ms, NULL::integer, '', '真实请求历史', usage_logs.created_at, 'history'
FROM usage_logs
LEFT JOIN accounts a ON a.id = usage_logs.account_id
JOIN authorized_target auth ON TRUE
WHERE auth.kind = 'account'
  AND auth.entity_id = usage_logs.account_id
  AND usage_logs.actual_cost > 0
  AND usage_logs.created_at >= $3 AND usage_logs.created_at < $4
UNION ALL
SELECT auth.target_key, 'group', COALESCE(usage_logs.group_id, -1), usage_logs.group_id,
       usage_logs.account_id,
       COALESCE(NULLIF(BTRIM(a.name), ''), CASE
           WHEN usage_logs.account_id IS NULL THEN '未知账户'
           ELSE '账户 #' || usage_logs.account_id::text
       END),
       CASE WHEN usage_logs.first_token_ms >= 20000 THEN 'degraded' ELSE 'operational' END,
       CASE WHEN usage_logs.first_token_ms >= 20000 THEN 'slow' ELSE '' END,
       usage_logs.duration_ms, usage_logs.first_token_ms, NULL::integer, '', '真实请求历史', usage_logs.created_at, 'history'
FROM usage_logs
LEFT JOIN accounts a ON a.id = usage_logs.account_id
JOIN authorized_target auth ON TRUE
WHERE auth.kind = 'group'
  AND (auth.entity_id = usage_logs.group_id
       OR (auth.entity_id IS NULL AND usage_logs.group_id IS NULL))
  AND usage_logs.actual_cost > 0
  AND usage_logs.created_at >= $3 AND usage_logs.created_at < $4
UNION ALL
SELECT errors.target_key, 'account', errors.account_id, NULL::bigint,
       errors.account_id,
       COALESCE(NULLIF(BTRIM((SELECT name FROM accounts WHERE id = errors.account_id)), ''), CASE
           WHEN errors.account_id IS NULL THEN '未知账户'
           ELSE '账户 #' || errors.account_id::text
       END),
       'failed', 'upstream_error',
       NULL::integer, NULL::integer, errors.status_code, COALESCE(errors.error_class, ''),
       '真实请求报错', errors.created_at, 'request_error'
FROM account_error_events errors
WHERE NOT EXISTS (
    SELECT 1
    FROM monitoring_checks consumed
    WHERE consumed.target_key = errors.target_key
      AND consumed.kind = 'account'
      AND consumed.source = 'request_error'
      AND consumed.checked_at = errors.created_at
)
), account_usage AS (
    SELECT account_id, account_name, COUNT(*)::bigint AS requests
    FROM combined
    WHERE kind = 'group' AND source = 'history'
    GROUP BY account_id, account_name
), recent AS (
SELECT target_key, kind, entity_id, group_id, account_id, account_name, status, health_reason, latency_ms, first_byte_ms,
       status_code, error_class, message, checked_at, source
FROM combined
ORDER BY checked_at DESC,
         CASE WHEN source = 'history' THEN 0 ELSE 1 END
LIMIT $2
)
SELECT COALESCE((SELECT jsonb_agg(recent ORDER BY checked_at DESC,
                    CASE WHEN source = 'history' THEN 0 ELSE 1 END) FROM recent), '[]'::jsonb),
       COALESCE((SELECT jsonb_agg(account_usage ORDER BY requests DESC, account_id) FROM account_usage), '[]'::jsonb),
       COALESCE((SELECT SUM(requests) FROM account_usage), 0)::bigint`

func (s *Store) InsertResults(ctx context.Context, results []model.ProbeResult) error {
	if len(results) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const query = `INSERT INTO monitoring_checks
    (target_key, kind, entity_id, group_id, status, health_reason, latency_ms, first_byte_ms, status_code, error_class, message, checked_at, source)
    VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`
	for _, result := range results {
		if _, err := tx.ExecContext(
			ctx, query, result.TargetKey, result.Kind, result.EntityID, result.GroupID,
			result.Status, result.HealthReason, result.LatencyMs, result.FirstByteMs, result.StatusCode,
			result.ErrorClass, result.Message, result.CheckedAt, result.Source,
		); err != nil {
			return fmt.Errorf("insert monitoring result: %w", err)
		}
		if err := markObservedAccountEvidence(ctx, tx, result); err != nil {
			return err
		}
		if probeResolvesChannelError(result) {
			if _, err := tx.ExecContext(ctx, clearResolvedChannelErrorQuery, result.TargetKey, result.CheckedAt); err != nil {
				return fmt.Errorf("clear resolved channel error for %s: %w", result.TargetKey, err)
			}
		}
	}
	return tx.Commit()
}

func markObservedAccountEvidence(ctx context.Context, tx *sql.Tx, result model.ProbeResult) error {
	if result.Kind != model.KindAccount {
		return nil
	}
	column := observedEvidenceColumn(result.Source)
	if column == "" {
		return nil
	}
	query := `UPDATE monitoring_targets SET ` + column + ` = CASE
        WHEN ` + column + ` IS NULL OR ` + column + ` < $2 THEN $2
        ELSE ` + column + ` END
WHERE target_key = $1 AND kind = 'account'`
	if _, err := tx.ExecContext(ctx, query, result.TargetKey, result.CheckedAt); err != nil {
		return fmt.Errorf("advance %s evidence watermark for %s: %w", result.Source, result.TargetKey, err)
	}
	return nil
}

func observedEvidenceColumn(source string) string {
	switch source {
	case "history":
		return "last_observed_activity_at"
	case "request_error":
		return "last_observed_channel_error_at"
	default:
		return ""
	}
}

const clearResolvedChannelErrorQuery = `
UPDATE monitoring_targets
SET last_channel_error_resolved_at = CASE
        WHEN last_channel_error_at IS NOT NULL AND last_channel_error_at >= $2
        THEN last_channel_error_resolved_at
        WHEN last_channel_error_resolved_at IS NULL OR last_channel_error_resolved_at < $2
        THEN $2
        ELSE last_channel_error_resolved_at
    END,
    last_channel_error_at = CASE
        WHEN last_channel_error_at IS NOT NULL AND last_channel_error_at < $2 THEN NULL
        ELSE last_channel_error_at
    END,
    last_channel_error_class = CASE
        WHEN last_channel_error_at IS NOT NULL AND last_channel_error_at < $2 THEN ''
        ELSE last_channel_error_class
    END,
    last_channel_error_status_code = CASE
        WHEN last_channel_error_at IS NOT NULL AND last_channel_error_at < $2 THEN NULL
        ELSE last_channel_error_status_code
    END
WHERE target_key = $1
  AND kind = 'account'`

func probeResolvesChannelError(result model.ProbeResult) bool {
	return result.Source == "probe" &&
		(result.Status == model.StatusOperational || result.Status == model.StatusDegraded)
}

const pruneChecksQuery = `
DELETE FROM monitoring_checks old_check
WHERE old_check.checked_at < $1
  AND EXISTS (
      SELECT 1
      FROM monitoring_checks newer_check
      WHERE newer_check.target_key = old_check.target_key
        AND newer_check.source = old_check.source
        AND (newer_check.checked_at > old_check.checked_at
             OR (newer_check.checked_at = old_check.checked_at
                 AND newer_check.id > old_check.id))
  )`

func (s *Store) Prune(ctx context.Context, before time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, pruneChecksQuery, before); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM monitoring_alerts WHERE created_at < $1`, before); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM monitoring_cost_alerts WHERE created_at < $1`, before); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM monitoring_cost_alert_states WHERE updated_at < $1`, before); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) History(ctx context.Context, key string, limit int, start, end time.Time) (model.History, error) {
	limit = normalizeHistoryLimit(limit)
	result := model.History{Target: key, StartAt: start, EndAt: end}
	var items, accounts []byte
	if err := s.db.QueryRowContext(ctx, historyQuery, key, limit, start, end).Scan(&items, &accounts, &result.Requests); err != nil {
		return model.History{}, fmt.Errorf("load history: %w", err)
	}
	if err := json.Unmarshal(items, &result.Items); err != nil {
		return model.History{}, fmt.Errorf("decode history items: %w", err)
	}
	if err := json.Unmarshal(accounts, &result.Accounts); err != nil {
		return model.History{}, fmt.Errorf("decode history account usage: %w", err)
	}
	for index := range result.Items {
		result.Items[index].Message = sanitizeUpstreamMessage(result.Items[index].Message)
	}
	return result, nil
}

func normalizeHistoryLimit(limit int) int {
	if limit <= 0 || limit > 1000 {
		limit = 240
	}
	return limit
}
