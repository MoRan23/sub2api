package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

const qqDeliveryColumns = `d.id,d.qq_group_id,d.route_ids,d.status,d.attempts,d.claim_version,d.next_attempt_at,d.created_at,d.sent_at,d.message_id,d.last_error,e.id,e.kind,COALESCE(e.account_id,0),e.group_ids,e.payload,e.created_at`

func scanQQDelivery(row sqlScanner) (*service.QQNotificationDelivery, error) {
	d := new(service.QQNotificationDelivery)
	var payload []byte
	var eventID, accountID int64
	var kind string
	var groups []int64
	var occurred time.Time
	if err := row.Scan(&d.ID, &d.QQGroupID, pq.Array(&d.RouteIDs), &d.Status, &d.Attempts, &d.ClaimVersion, &d.NextAttemptAt, &d.CreatedAt, &d.SentAt, &d.MessageID, &d.LastError, &eventID, &kind, &accountID, pq.Array(&groups), &payload, &occurred); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(payload, &d.Event); err != nil {
		return nil, err
	}
	d.Event.ID = eventID
	d.Event.Kind = kind
	d.Event.AccountID = accountID
	d.Event.GroupIDs = groups
	d.Event.OccurredAt = occurred
	return d, nil
}

func (r *qqNotificationRepository) Claim(ctx context.Context, now time.Time, lease time.Duration) (*service.QQNotificationDelivery, error) {
	d, err := scanQQDelivery(r.db.QueryRowContext(ctx, `WITH candidate AS (
 SELECT id FROM qq_notification_deliveries WHERE status IN ('pending','sending') AND next_attempt_at<=$1 AND (lease_until IS NULL OR lease_until<=$1)
 ORDER BY next_attempt_at,id FOR UPDATE SKIP LOCKED LIMIT 1
 ), claimed AS (UPDATE qq_notification_deliveries d SET status='sending',attempts=attempts+1,claim_version=claim_version+1,lease_until=$2,updated_at=$1 FROM candidate c WHERE d.id=c.id RETURNING d.*)
 SELECT `+qqDeliveryColumns+` FROM claimed d JOIN qq_notification_events e ON e.id=d.event_id`, now, now.Add(lease)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

func (r *qqNotificationRepository) IsCurrent(ctx context.Context, d *service.QQNotificationDelivery, now time.Time) (*service.QQNotificationConfig, error) {
	cfg, err := r.GetConfig(ctx)
	if err != nil {
		return nil, err
	}
	current := qqDeliveryRouteEnabled(cfg, d)
	if current && (d.Event.Kind == "expiring" || d.Event.Kind == "expired_active" || d.Event.Kind == "expired_error") {
		var enabled bool
		var expires, status string
		err = r.db.QueryRowContext(ctx, `SELECT COALESCE(extra->'openai_short_term_enabled'='true'::jsonb,false),COALESCE(extra->>'openai_expected_expires_at',''),status FROM accounts WHERE id=$1 AND deleted_at IS NULL`, d.Event.AccountID).Scan(&enabled, &expires, &status)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		at, parseErr := time.Parse(time.RFC3339Nano, expires)
		current = err == nil && enabled && parseErr == nil && d.Event.ExpectedExpiresAt != nil && at.Equal(*d.Event.ExpectedExpiresAt)
		if current && d.Event.Kind == "expiring" {
			current = now.Before(at)
		}
		if current && d.Event.Kind == "expired_active" {
			current = status != "error"
		}
		if current && d.Event.Kind == "expired_error" {
			current = status == "error"
		}
	}
	if current && d.Event.Kind == "group_unavailable" {
		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(309,1)`); err != nil {
			return nil, err
		}
		cfg, err = qqConfig(ctx, tx)
		if err != nil {
			return nil, err
		}
		if !qqDeliveryRouteEnabled(cfg, d) {
			_, err = tx.ExecContext(ctx, `UPDATE qq_notification_deliveries SET status='cancelled',lease_until=NULL,updated_at=$3 WHERE id=$1 AND claim_version=$2 AND status='sending'`, d.ID, d.ClaimVersion, now)
			if err != nil {
				return nil, err
			}
			return nil, tx.Commit()
		}
		if err = qqUpdateGroupHealth(ctx, tx, *cfg, now, d.Event.GroupIDs); err != nil {
			return nil, err
		}
		var state string
		err = tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT s.state FROM qq_notification_events e
 JOIN qq_notification_states s ON s.scope='group' AND e.group_ids @> ARRAY[s.subject_id]
 JOIN groups g ON g.id=s.subject_id AND g.deleted_at IS NULL AND g.status='active'
 WHERE e.id=$1 AND s.state IN ('checking','shortage')
	 AND ((COALESCE(cardinality($3::bigint[]),0)=0 AND e.dedup_key='shortage:'||s.subject_id||':'||s.generation)
 OR EXISTS(SELECT 1 FROM unnest($2::bigint[],$3::bigint[]) expected(group_id,generation) WHERE expected.group_id=s.subject_id AND expected.generation=s.generation))
 ORDER BY CASE WHEN s.state='checking' THEN 0 ELSE 1 END LIMIT 1),'')`, d.Event.ID, pq.Array(d.Event.GroupIDs), pq.Array(d.Event.GroupGenerations)).Scan(&state)
		if err != nil {
			return nil, err
		}
		// A pending test delays the same outage; it is not recovery or a send failure.
		if state == "checking" {
			_, err = tx.ExecContext(ctx, `UPDATE qq_notification_deliveries SET status='pending',lease_until=NULL,
 attempts=attempts-1,next_attempt_at=$3::timestamptz+INTERVAL '30 seconds',updated_at=$3
 WHERE id=$1 AND claim_version=$2 AND status='sending' AND lease_until>$3`, d.ID, d.ClaimVersion, now)
			if err != nil {
				return nil, err
			}
			return nil, tx.Commit()
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		current = state == "shortage"
	}
	if !current {
		_, err = r.db.ExecContext(ctx, `UPDATE qq_notification_deliveries SET status='cancelled',lease_until=NULL,updated_at=$3 WHERE id=$1 AND claim_version=$2 AND status='sending'`, d.ID, d.ClaimVersion, now)
		return nil, err
	}
	err = r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM qq_notification_deliveries WHERE id=$1 AND claim_version=$2 AND status='sending' AND lease_until>$3)`, d.ID, d.ClaimVersion, now).Scan(&current)
	if err != nil || !current {
		return nil, err
	}
	return cfg, nil
}

func qqDeliveryRouteEnabled(cfg *service.QQNotificationConfig, d *service.QQNotificationDelivery) bool {
	if !cfg.Enabled {
		return false
	}
	for _, route := range cfg.Routes {
		if !route.Enabled || route.QQGroupID != d.QQGroupID || !qqGroupsOverlap(route.GroupIDs, d.Event.GroupIDs) {
			continue
		}
		for _, id := range d.RouteIDs {
			if route.ID == id {
				return true
			}
		}
	}
	return false
}

func (r *qqNotificationRepository) Complete(ctx context.Context, id, version int64, message string, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE qq_notification_deliveries SET status='sent',message_id=$3,sent_at=$4,lease_until=NULL,last_error='',updated_at=$4 WHERE id=$1 AND claim_version=$2 AND status='sending' AND lease_until>$4`, id, version, message, now)
	return qqRequireClaim(result, err)
}

func (r *qqNotificationRepository) Fail(ctx context.Context, id, version int64, reason string, now time.Time) error {
	// Transport details may include an endpoint token; store only a stable category.
	_ = reason
	result, err := r.db.ExecContext(ctx, `UPDATE qq_notification_deliveries SET status='pending',lease_until=NULL,last_error='delivery_retry',next_attempt_at=$3::timestamptz+make_interval(secs=>LEAST(900,30*power(2,LEAST(attempts,6)-1)::int)),updated_at=$3 WHERE id=$1 AND claim_version=$2 AND status='sending'`, id, version, now)
	return qqRequireClaim(result, err)
}

func qqRequireClaim(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return service.ErrQQNotificationClaimLost
	}
	return nil
}

func (r *qqNotificationRepository) ListDeliveries(ctx context.Context, before int64, limit int) (*service.QQNotificationDeliveryPage, error) {
	limit = qqBatchLimit(limit)
	rows, err := r.db.QueryContext(ctx, `SELECT `+qqDeliveryColumns+` FROM qq_notification_deliveries d JOIN qq_notification_events e ON e.id=d.event_id WHERE ($1::bigint=0 OR d.id<$1) ORDER BY d.id DESC LIMIT $2`, before, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &service.QQNotificationDeliveryPage{Items: []service.QQNotificationDelivery{}}
	for rows.Next() {
		d, err := scanQQDelivery(rows)
		if err != nil {
			return nil, err
		}
		if len(out.Items) == limit {
			out.NextCursor = out.Items[len(out.Items)-1].ID
			break
		}
		out.Items = append(out.Items, *d)
	}
	return out, rows.Err()
}

func (r *qqNotificationRepository) Retry(ctx context.Context, id int64, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE qq_notification_deliveries SET status='pending',next_attempt_at=$2,last_error='',updated_at=$2 WHERE id=$1 AND status IN ('pending','failed') AND (lease_until IS NULL OR lease_until<=$2)`, id, now)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return service.ErrQQNotificationNotFound
	}
	return nil
}
