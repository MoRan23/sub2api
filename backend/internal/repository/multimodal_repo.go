package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

type multimodalRepo struct{ usageBillingRepository }

func NewMultimodalRepository(db *sql.DB) service.MultimodalRepository {
	return &multimodalRepo{usageBillingRepository{db: db}}
}

func (r *multimodalRepo) Catalogs(ctx context.Context, ids []int64) (map[int64]service.MediaCatalogState, error) {
	states := make(map[int64]service.MediaCatalogState, len(ids))
	if len(ids) == 0 {
		return states, nil
	}
	rows, err := r.db.QueryContext(ctx, `SELECT account_id,revision,catalog,last_error,next_sync_at FROM multimodal_catalogs WHERE account_id=ANY($1)`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var state service.MediaCatalogState
		var body []byte
		if err = rows.Scan(&id, &state.Revision, &body, &state.LastError, &state.NextSync); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(body, &state.Catalog); err != nil {
			return nil, err
		}
		states[id] = state
	}
	return states, rows.Err()
}

func (r *multimodalRepo) SaveCatalog(ctx context.Context, id int64, state service.MediaCatalogState) error {
	raw, err := json.Marshal(state.Catalog)
	if err != nil {
		return err
	}
	_, err = r.db.ExecContext(ctx, `INSERT INTO multimodal_catalogs(account_id,revision,catalog,synced_at,last_error,next_sync_at)
 VALUES ($1,$2,$3,$4,$5,$6)
 ON CONFLICT (account_id) DO UPDATE SET revision=excluded.revision,catalog=excluded.catalog,
 synced_at=excluded.synced_at,last_error=excluded.last_error,next_sync_at=excluded.next_sync_at
 WHERE multimodal_catalogs.synced_at<=excluded.synced_at OR multimodal_catalogs.revision<>excluded.revision`,
		id, state.Revision, raw, state.Catalog.SyncedAt, state.LastError, state.NextSync)
	return err
}

func (r *multimodalRepo) Prices(ctx context.Context, scope string, id int64) (mm.PriceBook, error) {
	var book mm.PriceBook
	var raw []byte
	err := r.db.QueryRowContext(ctx, `SELECT version,updated_at,rules FROM multimodal_prices WHERE scope=$1 AND owner_id=$2`, scope, id).Scan(&book.Version, &book.UpdatedAt, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		book.Rules = map[string]mm.Rule{}
		return book, nil
	}
	if err != nil {
		return book, err
	}
	err = json.Unmarshal(raw, &book.Rules)
	return book, err
}

func (r *multimodalRepo) SavePrices(ctx context.Context, scope string, id int64, book mm.PriceBook) (mm.PriceBook, error) {
	if book.Version < 0 {
		return book, mm.ErrSpec
	}
	if err := book.Validate(); err != nil {
		return book, err
	}
	raw, err := json.Marshal(book.Rules)
	if err != nil {
		return book, err
	}
	original := book.Version
	if original == 0 {
		err = r.db.QueryRowContext(ctx, `INSERT INTO multimodal_prices(scope,owner_id,rules) VALUES ($1,$2,$3)
  ON CONFLICT DO NOTHING RETURNING version,updated_at`, scope, id, raw).Scan(&book.Version, &book.UpdatedAt)
	}
	if original > 0 {
		err = r.db.QueryRowContext(ctx, `UPDATE multimodal_prices SET version=version+1,updated_at=NOW(),rules=$3
  WHERE scope=$1 AND owner_id=$2 AND version=$4 RETURNING version,updated_at`, scope, id, raw, book.Version).Scan(&book.Version, &book.UpdatedAt)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return book, service.ErrMediaConflict
	}
	return book, err
}

func (r *multimodalRepo) AccountIDs(ctx context.Context, scope string, id int64) ([]int64, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT DISTINCT a.id FROM accounts a JOIN account_groups ag ON ag.account_id=a.id
 JOIN groups g ON g.id=ag.group_id AND g.deleted_at IS NULL
 LEFT JOIN channel_groups cg ON cg.group_id=ag.group_id
 WHERE a.platform='multimodal' AND a.deleted_at IS NULL AND
 (($1='group' AND ag.group_id=$2) OR ($1='channel' AND cg.channel_id=$2)) ORDER BY a.id`, scope, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var accountID int64
		if err = rows.Scan(&accountID); err != nil {
			return nil, err
		}
		ids = append(ids, accountID)
	}
	return ids, rows.Err()
}

func (r *multimodalRepo) PutAsset(ctx context.Context, a service.MediaAsset) error {
	_, err := r.db.ExecContext(ctx, `INSERT INTO multimodal_assets(id,user_id,api_key_id,group_id,account_id,upstream_id,mime_type,size_bytes,revision)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, a.ID, a.UserID, a.APIKeyID, a.GroupID, a.AccountID, a.UpstreamID, a.MimeType, a.SizeBytes, a.Revision)
	return err
}

func (r *multimodalRepo) Asset(ctx context.Context, owner service.MediaOwner, id string) (service.MediaAsset, error) {
	a := service.MediaAsset{MediaOwner: owner, ID: id}
	err := r.db.QueryRowContext(ctx, `SELECT account_id,upstream_id,mime_type,size_bytes,revision FROM multimodal_assets
 WHERE id=$1 AND user_id=$2 AND api_key_id=$3 AND group_id=$4`, id, owner.UserID, owner.APIKeyID, owner.GroupID).Scan(&a.AccountID, &a.UpstreamID, &a.MimeType, &a.SizeBytes, &a.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return a, service.ErrMediaNotFound
	}
	return a, err
}

const mmTaskColumns = `j.id,j.user_id,j.api_key_id,j.group_id,j.account_id,j.subscription_id,j.client_key,j.fingerprint,
 j.status,j.upstream_id,j.payload,j.snapshot,j.reserved,j.result,j.settled_amount,j.created_at,j.attempts,j.lease`

func scanMediaTask(row interface{ Scan(...interface{}) error }) (*service.MediaTask, error) {
	var j service.MediaTask
	var snapshot, result []byte
	err := row.Scan(&j.ID, &j.UserID, &j.APIKeyID, &j.GroupID, &j.AccountID, &j.SubscriptionID, &j.ClientKey, &j.Fingerprint,
		&j.Status, &j.UpstreamID, &j.Payload, &snapshot, &j.Reserved, &result, &j.SettledAmount, &j.CreatedAt, &j.Attempts, &j.Lease)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrMediaNotFound
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(snapshot, &j.Snapshot); err != nil {
		return nil, err
	}
	if err = json.Unmarshal(result, &j.Result); err != nil {
		return nil, err
	}
	return &j, nil
}

func (r *multimodalRepo) FindTask(ctx context.Context, owner service.MediaOwner, key string, byClientKey bool) (*service.MediaTask, error) {
	col := "id"
	if byClientKey {
		col = "client_key"
	}
	return scanMediaTask(r.db.QueryRowContext(ctx, `SELECT `+mmTaskColumns+` FROM multimodal_tasks j
 WHERE j.user_id=$1 AND j.api_key_id=$2 AND j.group_id=$3 AND j.`+col+`=$4`, owner.UserID, owner.APIKeyID, owner.GroupID, key))
}

// Completed work awaiting metering or settlement no longer occupies a slot.
const activeMediaTask = `settled_at IS NULL AND NOT (result @> '{"completed":true}'::jsonb)`
const mediaKindSQL = `snapshot->'Offer'->>'kind'`

func (r *multimodalRepo) ActiveGenerations(ctx context.Context, ids []int64) (map[int64]service.MediaConcurrency, error) {
	counts := make(map[int64]service.MediaConcurrency, len(ids))
	if len(ids) == 0 {
		return counts, nil
	}
	rows, err := r.db.QueryContext(ctx, `SELECT account_id,
		count(*) FILTER (WHERE `+mediaKindSQL+`='image'),
		count(*) FILTER (WHERE `+mediaKindSQL+`='video')
		FROM multimodal_tasks WHERE account_id=ANY($1) AND `+activeMediaTask+` GROUP BY account_id`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var c service.MediaConcurrency
		if err := rows.Scan(&id, &c.Image, &c.Video); err != nil {
			return nil, err
		}
		counts[id] = c
	}
	return counts, rows.Err()
}

func (r *multimodalRepo) ClaimTasks(ctx context.Context, limit int) ([]*service.MediaTask, error) {
	rows, err := r.db.QueryContext(ctx, `WITH due AS (
 SELECT id FROM multimodal_tasks WHERE settled_at IS NULL AND next_poll_at<=now()
 ORDER BY next_poll_at,id LIMIT $1 FOR UPDATE SKIP LOCKED)
 UPDATE multimodal_tasks j SET next_poll_at=now()+interval '2 minutes',lease=lease+1,attempts=attempts+1
 FROM due WHERE j.id=due.id RETURNING `+mmTaskColumns, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []*service.MediaTask
	for rows.Next() {
		job, e := scanMediaTask(rows)
		if e != nil {
			return nil, e
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func (r *multimodalRepo) UpdateTask(ctx context.Context, j *service.MediaTask, delay time.Duration) error {
	raw, err := json.Marshal(j.Result)
	if err != nil {
		return err
	}
	res, err := r.db.ExecContext(ctx, `UPDATE multimodal_tasks SET status=$2,upstream_id=$3,
 payload=CASE WHEN $3='' THEN payload ELSE NULL END,result=$4,next_poll_at=now()+$5*interval '1 second'
 WHERE id=$1 AND lease=$6 AND settled_at IS NULL`, j.ID, j.Status, j.UpstreamID, raw, delay.Seconds(), j.Lease)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil || n != 1 {
		return service.ErrMediaConflict
	}
	return nil
}
