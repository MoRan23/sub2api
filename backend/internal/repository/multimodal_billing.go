package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type mediaReceipt struct {
	Day, Week, Month *time.Time
	Events           map[int64]string
	Snapshot         *service.TotalQuotaSpendSnapshot
}

func (r *multimodalRepo) CreateTask(ctx context.Context, j *service.MediaTask) (*service.MediaTask, error) {
	snapshot, err := json.Marshal(j.Snapshot)
	if err != nil {
		return nil, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	j.Reserved = 0
	err = tx.QueryRowContext(ctx, `INSERT INTO multimodal_tasks(id,user_id,api_key_id,group_id,account_id,subscription_id,client_key,
 fingerprint,status,payload,snapshot,reserved,next_poll_at,lease)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,'submitting',$9,$10,0,now()+interval '2 minutes',1)
 ON CONFLICT(user_id,api_key_id,group_id,client_key) DO NOTHING RETURNING created_at,lease,status`,
		j.ID, j.UserID, j.APIKeyID, j.GroupID, j.AccountID, j.SubscriptionID, j.ClientKey, j.Fingerprint, j.Payload, snapshot).Scan(&j.CreatedAt, &j.Lease, &j.Status)
	if errors.Is(err, sql.ErrNoRows) {
		current, e := scanMediaTask(tx.QueryRowContext(ctx, `SELECT `+mmTaskColumns+` FROM multimodal_tasks j
  WHERE user_id=$1 AND api_key_id=$2 AND group_id=$3 AND client_key=$4`, j.UserID, j.APIKeyID, j.GroupID, j.ClientKey))
		if e != nil {
			return nil, e
		}
		if current.Fingerprint != j.Fingerprint {
			return nil, service.ErrMediaConflict
		}
		return current, nil
	}
	if err != nil {
		return nil, err
	}
	if j.Snapshot.Concurrency > 0 {
		// Serialize admission across nodes without locking an account during generation.
		if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('media:'||$1::bigint::text||':'||$2,0))`, j.AccountID, j.Snapshot.Offer.Kind); err != nil {
			return nil, err
		}
		var count int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM multimodal_tasks WHERE account_id=$1 AND `+mediaKindSQL+`=$2 AND `+activeMediaTask, j.AccountID, j.Snapshot.Offer.Kind).Scan(&count); err != nil {
			return nil, err
		}
		if count > j.Snapshot.Concurrency {
			return nil, service.ErrMediaBusy
		}
	}
	var available, funded bool
	err = tx.QueryRowContext(ctx, `SELECT k.quota<=0 OR k.quota_used<k.quota, u.balance+u.gift_balance>0
 FROM api_keys k JOIN users u ON u.id=k.user_id
 WHERE k.id=$1 AND k.user_id=$2 AND k.group_id=$3 AND k.deleted_at IS NULL AND k.status='active'
 AND u.deleted_at IS NULL AND u.status='active' AND (k.expires_at IS NULL OR k.expires_at>now())`,
		j.APIKeyID, j.UserID, j.GroupID).Scan(&available, &funded)
	if err != nil {
		return nil, err
	}
	if !available || (j.SubscriptionID == nil && !funded) {
		return nil, service.ErrBatchImageInsufficientBalance
	}
	if j.SubscriptionID != nil {
		receipt, e := checkMediaSubscription(ctx, tx, j)
		if e != nil {
			return nil, e
		}
		if receipt.Snapshot == nil {
			return j, tx.Commit()
		}
		data, e := json.Marshal(receipt)
		if e != nil {
			return nil, e
		}
		if _, e = tx.ExecContext(ctx, `UPDATE multimodal_tasks SET receipt=$1 WHERE id=$2`, data, j.ID); e != nil {
			return nil, e
		}
	}
	return j, tx.Commit()
}

func mediaHold(j *service.MediaTask) *service.BatchImageBalanceHoldCommand {
	return &service.BatchImageBalanceHoldCommand{RequestID: service.BatchImageHoldRequestID(j.ID), BatchID: j.ID, UserID: j.UserID,
		APIKeyID: j.APIKeyID, RequestFingerprint: j.Fingerprint, HoldAmount: j.Reserved}
}

func checkMediaSubscription(ctx context.Context, tx *sql.Tx, j *service.MediaTask) (mediaReceipt, error) {
	var receipt mediaReceipt
	var kind string
	var allowed bool
	err := tx.QueryRowContext(ctx, `SELECT g.subscription_type,
 (COALESCE(g.daily_limit_usd,0)<=0 OR s.daily_usage_usd<g.daily_limit_usd) AND
 (COALESCE(g.weekly_limit_usd,0)<=0 OR s.weekly_usage_usd<g.weekly_limit_usd) AND
 (COALESCE(g.monthly_limit_usd,0)<=0 OR s.monthly_usage_usd<g.monthly_limit_usd)
 FROM user_subscriptions s JOIN groups g ON g.id=s.group_id
 WHERE s.id=$1 AND s.user_id=$2 AND s.group_id=$3 AND s.status='active' AND s.deleted_at IS NULL AND g.deleted_at IS NULL
 AND (s.expires_at IS NULL OR s.expires_at>now() OR g.subscription_type=$4)`,
		*j.SubscriptionID, j.UserID, j.GroupID, service.SubscriptionTypeTotalQuota).Scan(&kind, &allowed)
	if err != nil {
		return receipt, err
	}
	if kind != service.SubscriptionTypeTotalQuota {
		if !allowed {
			return receipt, service.ErrTotalLimitExceeded
		}
		return receipt, nil
	}
	events, overflow, err := loadTotalQuotaSpendRows(ctx, tx, *j.SubscriptionID)
	if err != nil {
		return receipt, err
	}
	receipt.Snapshot = &service.TotalQuotaSpendSnapshot{SubscriptionID: *j.SubscriptionID, OverflowEventID: overflow, TakenAt: j.CreatedAt}
	hasQuota := false
	for _, event := range events {
		hasQuota = hasQuota || event.totalUSD.GreaterThan(event.usedUSD)
		receipt.Snapshot.EventIDs = append(receipt.Snapshot.EventIDs, event.id)
	}
	if !hasQuota {
		return receipt, service.ErrTotalLimitExceeded
	}
	return receipt, nil
}

func reverseSubscriptionHold(ctx context.Context, tx *sql.Tx, j *service.MediaTask, receipt mediaReceipt) error {
	if receipt.Snapshot == nil {
		_, err := tx.ExecContext(ctx, `UPDATE user_subscriptions SET
  daily_usage_usd=CASE WHEN daily_window_start IS NOT DISTINCT FROM $3 THEN greatest(0,daily_usage_usd-$2) ELSE daily_usage_usd END,
  weekly_usage_usd=CASE WHEN weekly_window_start IS NOT DISTINCT FROM $4 THEN greatest(0,weekly_usage_usd-$2) ELSE weekly_usage_usd END,
  monthly_usage_usd=CASE WHEN monthly_window_start IS NOT DISTINCT FROM $5 THEN greatest(0,monthly_usage_usd-$2) ELSE monthly_usage_usd END,
  updated_at=now() WHERE id=$1`, *j.SubscriptionID, j.Reserved, receipt.Day, receipt.Week, receipt.Month)
		return err
	}

	if _, _, err := loadTotalQuotaSpendRows(service.WithTotalQuotaSpendSnapshot(ctx, receipt.Snapshot), tx, *j.SubscriptionID); err != nil {
		return err
	}
	for id, amount := range receipt.Events {
		res, err := tx.ExecContext(ctx, `UPDATE user_subscription_quota_events SET quota_used_usd=quota_used_usd-$1,updated_at=now()
   WHERE id=$2 AND user_subscription_id=$3 AND quota_used_usd>=$1`, amount, id, *j.SubscriptionID)
		if err != nil {
			return err
		}
		if n, e := res.RowsAffected(); e != nil || n != 1 {
			return service.ErrMediaConflict
		}
	}
	return nil
}

func (r *multimodalRepo) Settle(ctx context.Context, j *service.MediaTask) (bool, error) {
	if j.Status != "failed" && j.Status != "cancelled" && j.Status != "succeeded" {
		return false, service.ErrMediaConflict
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var receipt mediaReceipt
	var raw []byte
	var settled bool
	var lease int64
	err = tx.QueryRowContext(ctx, `SELECT receipt,settled_at IS NOT NULL,lease,reserved,subscription_id FROM multimodal_tasks
 WHERE id=$1 AND user_id=$2 AND api_key_id=$3 AND group_id=$4 AND account_id=$5 FOR UPDATE`,
		j.ID, j.UserID, j.APIKeyID, j.GroupID, j.AccountID).Scan(&raw, &settled, &lease, &j.Reserved, &j.SubscriptionID)
	if err != nil || settled {
		return false, err
	}
	if lease != j.Lease {
		return false, service.ErrMediaConflict
	}
	if err = json.Unmarshal(raw, &receipt); err != nil {
		return false, err
	}
	if j.Reserved > 0 && j.SubscriptionID != nil {
		if err = reverseSubscriptionHold(ctx, tx, j, receipt); err != nil {
			return false, err
		}
	}
	if j.Reserved > 0 && j.SubscriptionID == nil {
		released, e := releaseUsageBillingBatchImageBalance(ctx, tx, mediaHold(j))
		if e != nil {
			return false, e
		}
		if released.NewBalance == nil {
			return false, service.ErrMediaConflict
		}
	}

	amount := 0.0
	if j.Status == "succeeded" {
		cmd, log, detail, e := j.BillingEvidence()
		if e != nil {
			return false, e
		}
		cmd.TotalQuotaSpendSnapshot = receipt.Snapshot
		claimed, e := r.claimUsageBillingRequest(ctx, tx, j.ID, j.APIKeyID, cmd.RequestFingerprint)
		if e != nil {
			return false, e
		}
		if !claimed {
			return false, service.ErrMediaConflict
		}
		if e = r.applyUsageBillingEffects(ctx, tx, cmd, &service.UsageBillingApplyResult{}); e != nil {
			return false, e
		}
		amount = log.ActualCost
		if amount > 0 && j.SubscriptionID == nil {
			if e = incrementPlatformQuotaTx(ctx, tx, j.UserID, service.PlatformMultimodal, amount, 0, log.CreatedAt); e != nil {
				return false, e
			}
		}
		inserted, e := (&usageLogRepository{}).createSingle(ctx, tx, log)
		if e != nil {
			return false, e
		}
		if !inserted {
			return false, service.ErrMediaConflict
		}
		if _, e = tx.ExecContext(ctx, `UPDATE usage_logs SET media_detail=$1 WHERE request_id=$2 AND api_key_id=$3`, []byte(detail), j.ID, j.APIKeyID); e != nil {
			return false, e
		}
	}
	result, err := json.Marshal(j.Result)
	if err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE multimodal_tasks SET status=$2,upstream_id=$3,result=$4,settled_amount=$5,settled_at=now(),payload=NULL
 WHERE id=$1`, j.ID, j.Status, j.UpstreamID, result, amount)
	if err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	j.SettledAmount = &amount
	return true, nil
}
