package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

const qqConfigKey = "qq_notification_config"

type qqNotificationRepository struct{ db *sql.DB }

func NewQQNotificationRepository(db *sql.DB) service.QQNotificationRepository {
	return &qqNotificationRepository{db: db}
}

func qqConfig(ctx context.Context, q attributionQuery) (*service.QQNotificationConfig, error) {
	var raw []byte
	err := q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key=$1`, qqConfigKey).Scan(&raw)
	if err != nil {
		return nil, err
	}
	var c service.QQNotificationConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	if c.Endpoint == "" {
		c.Endpoint = service.QQNotificationDefaultEndpoint
	}
	if c.Routes == nil {
		c.Routes = []service.QQNotificationRoute{}
	}
	c.AccessTokenConfigured = c.AccessToken != ""
	return &c, nil
}

func (r *qqNotificationRepository) GetConfig(ctx context.Context) (*service.QQNotificationConfig, error) {
	return qqConfig(ctx, r.db)
}

func (r *qqNotificationRepository) SaveConfig(ctx context.Context, c service.QQNotificationConfig, version int64) (*service.QQNotificationConfig, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// Config and reconciliation use the same lock; account mutations never wait on it.
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(309,1)`); err != nil {
		return nil, err
	}
	previous, err := qqConfig(ctx, tx)
	if err != nil {
		return nil, err
	}
	if previous.Version != version {
		return nil, service.ErrQQNotificationConfigConflict
	}
	ids := qqMonitoredGroups(c)
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM groups WHERE id=ANY($1) AND deleted_at IS NULL`, pq.Array(ids)).Scan(&count); err != nil {
		return nil, err
	}
	if count != len(ids) {
		return nil, &service.QQNotificationValidationError{Message: "one or more monitored groups no longer exist"}
	}
	c.Version = version + 1
	c.AccessTokenConfigured = false
	b, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE settings SET value=$2,updated_at=NOW() WHERE key=$1`, qqConfigKey, string(b)); err != nil {
		return nil, err
	}
	if c.Enabled && len(ids) > 0 {
		// Newly monitored accounts may already be limited, without another transition.
		_, err = tx.ExecContext(ctx, `INSERT INTO qq_notification_events(dedup_key,kind,group_ids)
 SELECT 'availability-config:'||$2::text,'account_availability_changed',array_agg(DISTINCT ag.group_id ORDER BY ag.group_id)
 FROM account_groups ag JOIN accounts a ON a.id=ag.account_id AND a.type='oauth' AND a.deleted_at IS NULL
 LEFT JOIN accounts p ON p.id=a.parent_account_id
 JOIN groups g ON g.id=ag.group_id AND g.deleted_at IS NULL AND g.status='active'
 WHERE ag.group_id=ANY($1) AND GREATEST(a.rate_limit_reset_at,a.temp_unschedulable_until,a.overload_until,p.temp_unschedulable_until)>NOW()
 HAVING COUNT(*)>0 ON CONFLICT(dedup_key) DO NOTHING`, pq.Array(ids), c.Version)
		if err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	c.AccessTokenConfigured = c.AccessToken != ""
	return &c, nil
}

func qqMonitoredGroups(c service.QQNotificationConfig) []int64 {
	ids := make(map[int64]struct{})
	for _, route := range c.Routes {
		if !route.Enabled {
			continue
		}
		for _, id := range route.GroupIDs {
			ids[id] = struct{}{}
		}
	}
	out := make([]int64, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func qqEnqueueEvent(ctx context.Context, tx *sql.Tx, key string, event service.QQNotificationEvent) error {
	if len(event.GroupIDs) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT name FROM groups WHERE id=ANY($1) ORDER BY id`, pq.Array(event.GroupIDs))
	if err != nil {
		return err
	}
	event.GroupNames = []string{}
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		event.GroupNames = append(event.GroupNames, name)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	b, err := json.Marshal(event)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO qq_notification_events(dedup_key,kind,account_id,group_ids,payload,created_at) VALUES($1,$2,NULLIF($3,0),$4,$5,$6) ON CONFLICT(dedup_key) DO NOTHING`, key, event.Kind, event.AccountID, pq.Array(event.GroupIDs), b, event.OccurredAt)
	return err
}

func (r *qqNotificationRepository) Reconcile(ctx context.Context, now time.Time, limit int) ([]int64, error) {
	limit = qqBatchLimit(limit)
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var acquired bool
	if err = tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(309,1)`).Scan(&acquired); err != nil {
		return nil, err
	}
	if !acquired {
		return nil, nil
	}
	cfg, err := qqConfig(ctx, tx)
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return nil, nil
	}
	deleted, err := qqReconcileAccounts(ctx, tx, *cfg, now, limit)
	if err != nil {
		return nil, err
	}
	groups, err := qqFanoutEvents(ctx, tx, *cfg, now, limit)
	if err != nil {
		return nil, err
	}
	if err = qqReconcileHealth(ctx, tx, *cfg, now, groups); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM qq_notification_events WHERE id IN (
 SELECT e.id FROM qq_notification_events e WHERE e.processed_at IS NOT NULL AND e.created_at<$1
 AND NOT EXISTS(SELECT 1 FROM qq_notification_deliveries d WHERE d.event_id=e.id AND d.status IN ('pending','sending','failed'))
 ORDER BY e.created_at,e.id LIMIT $2)`, now.Add(-30*24*time.Hour), limit); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return deleted, nil
}

func qqBatchLimit(limit int) int {
	if limit < 1 || limit > 200 {
		return 200
	}
	return limit
}

func qqFanoutEvents(ctx context.Context, tx *sql.Tx, cfg service.QQNotificationConfig, now time.Time, limit int) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,kind,group_ids,COALESCE(payload->>'target_qq_group_id','') FROM qq_notification_events WHERE processed_at IS NULL ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
	if err != nil {
		return nil, err
	}
	type pending struct {
		id              int64
		kind            string
		groups          []int64
		targetQQGroupID string
	}
	events := []pending{}
	for rows.Next() {
		var e pending
		if err = rows.Scan(&e.id, &e.kind, pq.Array(&e.groups), &e.targetQQGroupID); err != nil {
			rows.Close()
			return nil, err
		}
		events = append(events, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	health := map[int64]struct{}{}
	for _, e := range events {
		if e.kind == "account_error" || e.kind == "attribution_mismatch" || e.kind == "account_deleted" || e.kind == "attribution_changed" || e.kind == "account_availability_changed" {
			for _, id := range e.groups {
				health[id] = struct{}{}
			}
		}
		targets := map[string][]string{}
		if e.kind != "attribution_mismatch" && e.kind != "account_availability_changed" {
			for _, route := range cfg.Routes {
				if !route.Enabled || (e.targetQQGroupID != "" && route.QQGroupID != e.targetQQGroupID) {
					continue
				}
				if qqGroupsOverlap(route.GroupIDs, e.groups) {
					targets[route.QQGroupID] = append(targets[route.QQGroupID], route.ID)
				}
			}
		}
		for target, routes := range targets {
			if _, err = tx.ExecContext(ctx, `INSERT INTO qq_notification_deliveries(event_id,qq_group_id,route_ids,next_attempt_at,created_at,updated_at) VALUES($1,$2,$3,$4,$4,$4) ON CONFLICT(event_id,qq_group_id) DO NOTHING`, e.id, target, pq.Array(routes), now); err != nil {
				return nil, err
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE qq_notification_events SET processed_at=$2 WHERE id=$1`, e.id, now); err != nil {
			return nil, err
		}
	}
	out := make([]int64, 0, len(health))
	for id := range health {
		out = append(out, id)
	}
	return out, nil
}

func qqGroupsOverlap(a, b []int64) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}
