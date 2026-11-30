package repository

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

type qqShortAccount struct {
	id                    int64
	name, status, expires string
	observedStatus        string
	groups                []int64
}

func qqReconcileAccounts(ctx context.Context, tx *sql.Tx, cfg service.QQNotificationConfig, now time.Time, limit int) ([]int64, error) {
	monitored := qqMonitoredGroups(cfg)
	if len(monitored) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT a.id,a.name,a.status,COALESCE(a.extra->>'openai_expected_expires_at',''),COALESCE(s.observed_status,''),
 ARRAY(SELECT ag.group_id FROM account_groups ag JOIN groups g ON g.id=ag.group_id AND g.deleted_at IS NULL WHERE ag.account_id=a.id AND ag.group_id=ANY($1) ORDER BY ag.group_id)
 FROM accounts a LEFT JOIN qq_notification_states s ON s.scope='account' AND s.subject_id=a.id
 WHERE a.platform='openai' AND a.type='oauth' AND a.parent_account_id IS NULL AND a.deleted_at IS NULL AND a.extra->'openai_short_term_enabled'='true'::jsonb
 AND EXISTS(SELECT 1 FROM account_groups ag JOIN groups g ON g.id=ag.group_id AND g.deleted_at IS NULL WHERE ag.account_id=a.id AND ag.group_id=ANY($1))
 AND (s.subject_id IS NULL OR s.cycle IS DISTINCT FROM COALESCE(a.extra->>'openai_expected_expires_at','') OR s.next_check_at<=$2
 OR (a.status='error' AND s.observed_status<>'error')
 OR ($3 AND a.status='error' AND a.extra->>'openai_expected_expires_at'<>'' AND a.extra->>'openai_expected_expires_at'<=$4))
 ORDER BY a.id LIMIT $5 FOR UPDATE OF a SKIP LOCKED`, pq.Array(monitored), now, cfg.AutoDelete, now.UTC().Format(time.RFC3339Nano), limit)
	if err != nil {
		return nil, err
	}
	candidates := []qqShortAccount{}
	for rows.Next() {
		var a qqShortAccount
		if err = rows.Scan(&a.id, &a.name, &a.status, &a.expires, &a.observedStatus, pq.Array(&a.groups)); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, a)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	deleted := []int64{}
	for _, a := range candidates {
		at, parseErr := time.Parse(time.RFC3339Nano, a.expires)
		if a.status == "error" && a.observedStatus != "error" {
			event := service.QQNotificationEvent{Kind: "account_error", AccountID: a.id, AccountName: a.name, GroupIDs: a.groups, OccurredAt: now}
			if parseErr == nil {
				event.ExpectedExpiresAt = &at
			}
			if err = qqEnqueueEvent(ctx, tx, fmt.Sprintf("observed-error:%d:%d", a.id, now.UnixNano()), event); err != nil {
				return nil, err
			}
		}
		if parseErr != nil {
			if err = qqSetAccountCheck(ctx, tx, a, "no_expiry", now.AddDate(1, 0, 0), now); err != nil {
				return nil, err
			}
			continue
		}
		if now.Before(at.Add(-5 * time.Minute)) {
			if err = qqSetAccountCheck(ctx, tx, a, "waiting", at.Add(-5*time.Minute), now); err != nil {
				return nil, err
			}
			continue
		}
		if !now.Before(at) && a.status == "error" && cfg.AutoDelete {
			ids, err := qqDeleteShortAccount(ctx, tx, a, at, now, monitored)
			if err != nil {
				return nil, err
			}
			deleted = append(deleted, ids...)
			continue
		}
		kind := "expiring"
		next := at
		if !now.Before(at) {
			kind = "expired_active"
			next = now.AddDate(1, 0, 0)
			if a.status == "error" {
				kind = "expired_error"
			}
		}
		event := service.QQNotificationEvent{Kind: kind, AccountID: a.id, AccountName: a.name, GroupIDs: a.groups, OccurredAt: now, ExpectedExpiresAt: &at}
		if err = qqEnqueueEvent(ctx, tx, fmt.Sprintf("%s:%d:%s", kind, a.id, a.expires), event); err != nil {
			return nil, err
		}
		if err = qqSetAccountCheck(ctx, tx, a, kind, next, now); err != nil {
			return nil, err
		}
	}
	return deleted, nil
}

func qqSetAccountCheck(ctx context.Context, tx *sql.Tx, a qqShortAccount, state string, next, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO qq_notification_states(scope,subject_id,cycle,state,next_check_at,updated_at,observed_status) VALUES('account',$1,$2,$3,$4,$5,$6)
 ON CONFLICT(scope,subject_id) DO UPDATE SET cycle=EXCLUDED.cycle,state=EXCLUDED.state,next_check_at=EXCLUDED.next_check_at,updated_at=EXCLUDED.updated_at,observed_status=EXCLUDED.observed_status,generation=qq_notification_states.generation+CASE WHEN qq_notification_states.cycle IS DISTINCT FROM EXCLUDED.cycle THEN 1 ELSE 0 END`, a.id, a.expires, state, next, now, a.status)
	return err
}

// The candidate account and configuration are held by this reconciliation
// transaction. Lock the children and group rows before changing associations.
func qqDeleteShortAccount(ctx context.Context, tx *sql.Tx, a qqShortAccount, expires, now time.Time, monitored []int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,name FROM accounts WHERE deleted_at IS NULL AND (id=$1 OR (parent_account_id=$1 AND platform='openai')) ORDER BY id FOR UPDATE`, a.id)
	if err != nil {
		return nil, err
	}
	accounts := []service.QQDeletedAccount{}
	ids := []int64{}
	for rows.Next() {
		var item service.QQDeletedAccount
		if err = rows.Scan(&item.ID, &item.Name); err != nil {
			rows.Close()
			return nil, err
		}
		item.Costs.Until = now
		accounts = append(accounts, item)
		ids = append(ids, item.ID)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	groupRows, err := tx.QueryContext(ctx, `SELECT id FROM groups WHERE id IN (SELECT group_id FROM account_groups WHERE account_id=ANY($1)) ORDER BY id FOR UPDATE`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	groups := []int64{}
	for groupRows.Next() {
		var id int64
		if err = groupRows.Scan(&id); err != nil {
			groupRows.Close()
			return nil, err
		}
		groups = append(groups, id)
	}
	err = groupRows.Err()
	groupRows.Close()
	if err != nil {
		return nil, err
	}
	costRows, err := tx.QueryContext(ctx, `SELECT account_id,COUNT(*),COALESCE(SUM(actual_cost),0),COALESCE(SUM(`+usageLogAccountCostSQL+`),0),MIN(created_at) FROM usage_logs WHERE account_id=ANY($1) AND created_at<=$2 GROUP BY account_id`, pq.Array(ids), now)
	if err != nil {
		return nil, err
	}
	costs := make(map[int64]service.QQNotificationCosts, len(ids))
	for costRows.Next() {
		var id int64
		c := service.QQNotificationCosts{Until: now}
		if err = costRows.Scan(&id, &c.Requests, &c.UserCost, &c.AccountCost, &c.From); err != nil {
			costRows.Close()
			return nil, err
		}
		costs[id] = c
	}
	err = costRows.Err()
	costRows.Close()
	if err != nil {
		return nil, err
	}
	total := service.QQNotificationCosts{Until: now}
	for i := range accounts {
		if c, ok := costs[accounts[i].ID]; ok {
			accounts[i].Costs = c
			total.UserCost += c.UserCost
			total.AccountCost += c.AccountCost
			total.Requests += c.Requests
			if c.From != nil && (total.From == nil || c.From.Before(*total.From)) {
				total.From = c.From
			}
		}
	}
	for _, query := range []string{`DELETE FROM account_groups WHERE account_id=ANY($1)`, `DELETE FROM scheduled_test_plans WHERE account_id=ANY($1)`} {
		if _, err = tx.ExecContext(ctx, query, pq.Array(ids)); err != nil {
			return nil, err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE accounts SET deleted_at=$2,schedulable=false,updated_at=$2 WHERE id=ANY($1)`, pq.Array(ids), now); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM codex_telemetry_pools WHERE owner_account_id=ANY($1)`, pq.Array(ids)); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if err = enqueueSchedulerOutbox(ctx, tx, service.SchedulerOutboxEventAccountChanged, &id, nil, buildSchedulerGroupPayload(groups)); err != nil {
			return nil, err
		}
	}
	targets := []int64{}
	for _, id := range groups {
		if qqGroupsOverlap([]int64{id}, monitored) {
			targets = append(targets, id)
		}
	}
	event := service.QQNotificationEvent{Kind: "account_deleted", AccountID: a.id, AccountName: a.name, GroupIDs: targets, OccurredAt: now, ExpectedExpiresAt: &expires, DeletedAccounts: accounts, Costs: &total}
	if err = qqEnqueueEvent(ctx, tx, fmt.Sprintf("deleted:%d", a.id), event); err != nil {
		return nil, err
	}
	return ids, nil
}
