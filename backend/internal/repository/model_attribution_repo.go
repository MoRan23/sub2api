package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

type attributionRepository struct {
	db               *sql.DB
	cfg              *config.Config
	onAccountChanged func(context.Context, int64)
}

func NewAttributionRepository(db *sql.DB, cfg *config.Config) service.AttributionRepository {
	return &attributionRepository{db: db, cfg: cfg}
}

// SetAccountChangedCallback installs the runtime cache refresh hook. Durable
// outbox publication remains transactional; the hook runs only after commit.
func (r *attributionRepository) SetAccountChangedCallback(callback func(context.Context, int64)) {
	r.onAccountChanged = callback
}

func (r *attributionRepository) transaction(ctx context.Context) (*sql.Tx, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	// Serializes capacity allocation, config changes and result application across
	// replicas. No upstream or detector calls occur inside this transaction.
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(263,1)`); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

type attributionQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func attributionConfig(ctx context.Context, q attributionQuery) (service.AttributionConfig, error) {
	c := service.DefaultAttributionConfig()
	var b []byte
	var version int64
	if err := q.QueryRowContext(ctx, `SELECT version,config FROM model_attribution_config WHERE id=1`).Scan(&version, &b); err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	c.Version = version
	return c, nil
}
func (r *attributionRepository) Config(ctx context.Context) (service.AttributionConfig, error) {
	return attributionConfig(ctx, r.db)
}
func (r *attributionRepository) SaveConfig(ctx context.Context, c service.AttributionConfig) (service.AttributionConfig, error) {
	var err error
	c, err = service.NormalizeAttributionConfig(c)
	if err != nil {
		return c, err
	}
	tx, err := r.transaction(ctx)
	if err != nil {
		return c, err
	}
	defer func() { _ = tx.Rollback() }()
	previous, err := attributionConfig(ctx, tx)
	if err != nil {
		return c, err
	}
	for _, g := range c.Groups {
		var exists bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM groups WHERE id=$1 AND deleted_at IS NULL)`, g.GroupID).Scan(&exists); err != nil {
			return c, err
		}
		if !exists {
			return c, service.ErrAttributionInvalid
		}
	}
	if err = r.validateAttributionConfigGroups(ctx, tx, c); err != nil {
		return c, err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return c, err
	}
	err = tx.QueryRowContext(ctx, `UPDATE model_attribution_config SET version=version+1,config=$1,updated_at=NOW() WHERE id=1 AND version=$2 RETURNING version`, b, c.Version).Scan(&c.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return c, service.ErrAttributionConflict
	}
	if err != nil {
		return c, err
	}
	if c.Enabled && !previous.Enabled {
		if _, err = tx.ExecContext(ctx, `UPDATE model_attribution_state SET next_due_at=NOW()`); err != nil {
			return c, err
		}
	}
	return c, tx.Commit()
}

// Load and lock the authoritative routing row and authorization metadata. The
// digest excludes rotating OAuth tokens and includes explicit authorization generation.
func attributionSnapshot(ctx context.Context, tx *sql.Tx, id int64, c service.AttributionConfig, manual bool, targetGroupIDs ...int64) (*service.Account, service.AttributionSnapshot, string, error) {
	parentID, err := lockAttributionSnapshotAccounts(ctx, tx, id, manual)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.AttributionSnapshot{}, "account_missing", nil
	}
	if err != nil {
		return nil, service.AttributionSnapshot{}, "", err
	}
	a := &service.Account{}
	var credentials, extra []byte
	var deleted *time.Time
	err = tx.QueryRowContext(ctx, `SELECT id,name,platform,type,status,schedulable,scheduling_revision,expires_at,parent_account_id,proxy_id,credentials,extra,deleted_at,rate_limit_reset_at FROM accounts WHERE id=$1 FOR UPDATE`, id).Scan(&a.ID, &a.Name, &a.Platform, &a.Type, &a.Status, &a.Schedulable, &a.SchedulingRevision, &a.ExpiresAt, &a.ParentAccountID, &a.ProxyID, &credentials, &extra, &deleted, &a.RateLimitResetAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.AttributionSnapshot{}, "account_missing", nil
	}
	if err != nil {
		return nil, service.AttributionSnapshot{}, "", err
	}
	if manual && !reflect.DeepEqual(parentID, a.ParentAccountID) {
		return nil, service.AttributionSnapshot{}, "", &pq.Error{Code: "40001", Message: "attribution credential owner changed while locking accounts"}
	}
	if err = json.Unmarshal(credentials, &a.Credentials); err != nil {
		return nil, service.AttributionSnapshot{}, "", err
	}
	if len(extra) > 0 {
		if err = json.Unmarshal(extra, &a.Extra); err != nil {
			return nil, service.AttributionSnapshot{}, "", err
		}
	}
	identity, err := attributionAccountAuthorization(ctx, tx, a)
	if err != nil {
		return nil, service.AttributionSnapshot{}, "", err
	}
	if manual && a.IsShadow() {
		owner, skip, err := attributionShadowOwnerAuthorization(ctx, tx, *a.ParentAccountID)
		if err != nil || skip != "" {
			return a, service.AttributionSnapshot{}, skip, err
		}
		identity["credential_owner"] = owner
	}
	groupIDs, err := loadAccountGroupIDsLocked(ctx, tx, id)
	if err != nil {
		return nil, service.AttributionSnapshot{}, "", err
	}
	if err = lockAccountGroupRows(ctx, tx, append(groupIDs, targetGroupIDs...)); err != nil {
		return nil, service.AttributionSnapshot{}, "", err
	}
	rows, err := tx.QueryContext(ctx, `SELECT ag.group_id,ag.priority,g.updated_at FROM account_groups ag JOIN groups g ON g.id=ag.group_id WHERE ag.account_id=$1 AND g.deleted_at IS NULL ORDER BY ag.priority,ag.group_id FOR SHARE OF ag`, id)
	if err != nil {
		return nil, service.AttributionSnapshot{}, "", err
	}
	var groupVersions []time.Time
	for rows.Next() {
		var g service.AccountGroup
		var updated time.Time
		if err = rows.Scan(&g.GroupID, &g.Priority, &updated); err != nil {
			_ = rows.Close()
			return nil, service.AttributionSnapshot{}, "", err
		}
		a.AccountGroups = append(a.AccountGroups, g)
		a.GroupIDs = append(a.GroupIDs, g.GroupID)
		groupVersions = append(groupVersions, updated)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, service.AttributionSnapshot{}, "", err
	}
	s := service.AttributionSnapshot{ConfigVersion: c.Version, Detector: c.Detector, SchedulingRevision: a.SchedulingRevision, ResultMode: service.AttributionResultModeReplace, AutomaticChangesExcluded: c.ExcludesAutomaticChanges(a.AccountGroups)}
	if !a.OpenAIAttributionReplacesWhitelist() {
		s.ResultMode = service.AttributionResultModeSchedule
	}
	s.Policy, s.GroupID = service.ResolveAttributionPolicy(c, a.AccountGroups)
	if s.ResultMode == service.AttributionResultModeReplace && s.Policy.ChangesGroups() {
		groups := service.AttributionAccountGroups(a.AccountGroups)
		s.AccountGroups = &groups
	}
	s.Authorization = service.AttributionDigest(identity)
	fence := []any{s.Authorization, a.Credentials["model_mapping"], a.ProxyID, a.AccountGroups, groupVersions, a.Status, a.Schedulable, a.ExpiresAt, a.ParentAccountID, a.IsOpenAIPassthroughEnabled()}
	if manual {
		fence = []any{s.Authorization, a.Credentials["model_mapping"], a.ProxyID, a.AccountGroups, groupVersions, a.ParentAccountID, a.IsOpenAIPassthroughEnabled()}
	}
	s.Fence = service.AttributionDigest(fence)
	s.MappingDigest = service.AttributionDigest(a.Credentials["model_mapping"])
	reason := service.AttributionSkipReason(a, time.Now(), manual)
	if deleted != nil {
		reason = "account_missing"
	}
	if !c.Enabled && !manual {
		reason = "disabled"
	}
	return a, s, reason, nil
}

const attributionBaseColumns = `id,account_id,account_name,source,status,reason,snapshot,authorization_digest,fence_digest,result,COALESCE(claim_id::text,''),created_at,started_at,finished_at`
const attributionColumns = attributionBaseColumns + `,checkpoint,next_attempt_at`
const attributionPublicColumns = attributionBaseColumns + `,NULL::jsonb AS checkpoint,next_attempt_at`

func scanAttribution(row scannable) (*service.AttributionJob, error) {
	j := &service.AttributionJob{}
	var snap, result, checkpoint []byte
	var auth, fence string
	if err := row.Scan(&j.ID, &j.AccountID, &j.AccountName, &j.Source, &j.Status, &j.Reason, &snap, &auth, &fence, &result, &j.Claim, &j.CreatedAt, &j.StartedAt, &j.FinishedAt, &checkpoint, &j.NextAttemptAt); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(snap, &j.Snapshot); err != nil {
		return nil, err
	}
	j.Snapshot.Authorization = auth
	j.Snapshot.Fence = fence
	if err := json.Unmarshal(result, &j.Result); err != nil {
		return nil, err
	}
	if len(checkpoint) > 0 {
		if err := json.Unmarshal(checkpoint, &j.Checkpoint); err != nil {
			return nil, err
		}
	}
	return j, nil
}
func attributionRows(rows *sql.Rows) ([]*service.AttributionJob, error) {
	out := []*service.AttributionJob{}
	for rows.Next() {
		j, err := scanAttribution(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func pruneAttribution(ctx context.Context, tx *sql.Tx, accountIDs ...int64) error {
	// Keep the latest 100 jobs and the overview's 200-minute timeline plus its
	// 15-minute lookback. Preserve one older effective result for API-key
	// overviews and OAuth QQ health, even after many jobs without a verdict.
	// OAuth health retains passed/mismatch only; API-key overview selection is unchanged.
	_, err := tx.ExecContext(ctx, `WITH history AS (
		SELECT id, account_id, finished_at, status,
		       ROW_NUMBER() OVER (PARTITION BY account_id ORDER BY id DESC) AS rn
		FROM model_attribution_jobs WHERE finished_at IS NOT NULL
		  AND (COALESCE(cardinality($1::bigint[]),0) = 0 OR account_id = ANY($1::bigint[]))
	), candidates AS MATERIALIZED (
		SELECT id, account_id FROM history
		WHERE rn > 100 AND NOT (
			finished_at >= NOW() - INTERVAL '215 minutes'
			AND status IN ('passed', 'mismatch', 'failed', 'abnormal')
		)
	), effective_anchors AS MATERIALIZED (
		SELECT anchor.id
		FROM (SELECT DISTINCT account_id FROM candidates) c
		JOIN accounts a ON a.id = c.account_id AND a.type IN ('apikey', 'oauth')
		CROSS JOIN LATERAL (
			SELECT j.id FROM model_attribution_jobs j
			WHERE j.account_id = a.id
			  AND j.finished_at < NOW() - INTERVAL '215 minutes'
			  AND (a.type = 'apikey' OR COALESCE(j.result->>'action','') NOT LIKE 'stale%')
			  AND (j.status IN ('passed', 'mismatch') OR (a.type = 'apikey' AND j.status IN ('failed', 'abnormal')))
			ORDER BY j.finished_at DESC, j.id DESC LIMIT 1
		) anchor
	)
	DELETE FROM model_attribution_jobs j USING candidates c
		WHERE j.id = c.id AND (j.claim_id IS NULL OR j.lease_until <= NOW()) AND NOT EXISTS (
		SELECT 1 FROM effective_anchors anchor WHERE anchor.id = j.id
		) AND j.id IN (SELECT id FROM candidates ORDER BY id LIMIT 1000)`, pq.Array(accountIDs))
	return err
}

func (r *attributionRepository) Enqueue(ctx context.Context, ids []int64, manual bool, overrides ...service.AttributionProbeOptions) ([]*service.AttributionJob, error) {
	options := service.AttributionProbeOptions{}
	if len(overrides) > 1 || len(overrides) > 0 && !manual {
		return nil, service.ErrAttributionInvalid
	}
	if len(overrides) == 1 {
		var err error
		options, err = service.NormalizeAttributionProbeOptions(overrides[0])
		if err != nil {
			return nil, err
		}
	}
	tx, err := r.transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	c, err := attributionConfig(ctx, tx)
	if err != nil {
		return nil, err
	}
	if !c.Enabled && !manual {
		return nil, service.ErrAttributionDisabled
	}
	if _, err := service.AttributionBaseURL(c.BaseURL); err != nil {
		return nil, err
	}
	if !manual {
		rows, e := tx.QueryContext(ctx, `SELECT a.id FROM accounts a LEFT JOIN model_attribution_state s ON s.account_id=a.id
			WHERE a.deleted_at IS NULL AND a.platform='openai'
			AND ((a.type='oauth' AND COALESCE(a.extra->'openai_passthrough',a.extra->'openai_oauth_passthrough','false'::jsonb) <> 'true'::jsonb)
				OR (a.type='apikey' AND (NOT (a.extra ? 'openai_api_key_mode') OR a.extra->'openai_api_key_mode' IN ('"generic"'::jsonb,'"codex_engine"'::jsonb))
					AND a.extra->'openai_api_key_auto_attribution_enabled'='true'::jsonb))
			AND a.parent_account_id IS NULL AND a.status='active'
			AND (a.schedulable OR a.extra->'openai_attribution_replace_whitelist_enabled'='false'::jsonb)
			AND (a.expires_at IS NULL OR a.expires_at>NOW())
			AND (a.rate_limit_reset_at IS NULL OR a.rate_limit_reset_at<=NOW())
			AND (s.next_due_at IS NULL OR s.next_due_at<=NOW())
			AND NOT EXISTS(SELECT 1 FROM account_initial_tests initial WHERE initial.account_id=a.id AND initial.processed_at IS NULL)
			AND NOT EXISTS(SELECT 1 FROM model_attribution_jobs j WHERE j.account_id=a.id AND j.status IN ('queued','running','retry_wait'))
			ORDER BY s.next_due_at NULLS FIRST,a.id LIMIT 500`)
		if e != nil {
			return nil, e
		}
		ids = nil
		for rows.Next() {
			var id int64
			if e = rows.Scan(&id); e != nil {
				_ = rows.Close()
				return nil, e
			}
			ids = append(ids, id)
		}
		e = rows.Err()
		_ = rows.Close()
		if e != nil {
			return nil, e
		}
	}
	ids = uniquePositiveInt64s(ids)
	if err = lockAttributionBatchAccounts(ctx, tx, ids, manual); err != nil {
		return nil, err
	}
	out := []*service.AttributionJob{}
	for _, id := range ids {
		source := "scheduled"
		if manual {
			source = "manual"
		}
		j, e := enqueueAttribution(ctx, tx, id, c, source, options.Model, options.ExpectedModels)
		if e != nil {
			return nil, e
		}
		if j != nil {
			out = append(out, j)
		}
	}
	if len(out) > 0 {
		pruneIDs := make([]int64, 0, len(out))
		for _, job := range out {
			pruneIDs = append(pruneIDs, job.AccountID)
		}
		if err = pruneAttribution(ctx, tx, pruneIDs...); err != nil {
			return nil, err
		}
	}
	return out, tx.Commit()
}

func enqueueAttribution(ctx context.Context, tx *sql.Tx, id int64, c service.AttributionConfig, source, model string, expectedModels ...*[]string) (*service.AttributionJob, error) {
	existing, err := scanAttribution(tx.QueryRowContext(ctx, `SELECT `+attributionColumns+` FROM model_attribution_jobs WHERE account_id=$1 AND status IN ('queued','running','retry_wait')`, id))
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	a, s, skip, err := attributionSnapshot(ctx, tx, id, c, source == "manual")
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, service.ErrAttributionNotFound
	}
	s.Version = 6
	if source == "manual" && a.IsOpenAIApiKey() {
		allowed := a.IsOpenAIAPIKeyAutoAttributionEnabled()
		s.ManualResultUpdatesAllowed = &allowed
	}
	s.Overrides.Model = model
	if len(expectedModels) > 0 && expectedModels[0] != nil {
		models := append([]string{}, (*expectedModels[0])...)
		s.Overrides.ExpectedModels = &models
	}
	// The execution identity includes the credential source, independently of
	// mutable routing metadata. Legacy snapshots retain their original digest.
	s.Authorization = service.AttributionDigest([]any{s.Authorization, a.ParentAccountID})
	if model != "" {
		s.Policy.Model = model
	}
	if len(expectedModels) > 0 && expectedModels[0] != nil {
		s.Policy.ExpectedModels = *expectedModels[0]
	}
	// Resolve after all overrides so an empty list follows this round's probe.
	s.Policy.ExpectedModels = service.ExpectedAttributionModels(s.Policy)
	if source != "manual" && skip == "" && service.AccountDiagnosticRateLimited(a, s.Policy.Model, time.Now()) {
		skip = service.ErrDiagnosticRateLimited.Error()
	}
	if source == "scheduled" && skip == service.ErrDiagnosticRateLimited.Error() {
		// Do not create repeated history entries while this model is cooling down.
		_, err = tx.ExecContext(ctx, `INSERT INTO model_attribution_state(account_id,next_due_at) VALUES($1,NOW()+interval '30 seconds') ON CONFLICT(account_id) DO UPDATE SET next_due_at=EXCLUDED.next_due_at`, id)
		return nil, err
	}
	state := "queued"
	if skip != "" {
		state = "skipped"
	}
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	j, err := scanAttribution(tx.QueryRowContext(ctx, `INSERT INTO model_attribution_jobs(account_id,account_name,source,status,reason,snapshot,authorization_digest,fence_digest,finished_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,CASE WHEN $4::text='skipped' THEN NOW() ELSE NULL END) RETURNING `+attributionColumns, id, a.Name, source, state, skip, b, s.Authorization, s.Fence))
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO model_attribution_state(account_id,next_due_at) VALUES($1,NOW()+interval '10 minutes') ON CONFLICT(account_id) DO UPDATE SET next_due_at=EXCLUDED.next_due_at,pass_streak=CASE WHEN $2 THEN 0 ELSE model_attribution_state.pass_streak END`, id, state == "skipped")
	return j, err
}

func (r *attributionRepository) Claim(ctx context.Context) (*service.AttributionJob, error) {
	// Lease recovery is a terminal execution failure too. Use the same fenced
	// writeback as workers so the third interrupted round can apply a mismatch.
	rows, err := r.db.QueryContext(ctx, `SELECT `+attributionColumns+` FROM model_attribution_jobs WHERE status='running' AND (lease_until IS NULL OR lease_until<NOW()) ORDER BY id`)
	if err != nil {
		return nil, err
	}
	expired, err := attributionRows(rows)
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	for _, j := range expired {
		j.Status, j.Reason = "failed", "interrupted"
		if err = r.finish(ctx, j, true); err != nil {
			return nil, err
		}
	}
	tx, err := r.transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	c, err := attributionConfig(ctx, tx)
	if err != nil {
		return nil, err
	}
	var disabledCount int64
	if !c.Enabled {
		disabled, e := tx.ExecContext(ctx, `WITH ended AS (UPDATE model_attribution_jobs SET status='skipped',reason='disabled',finished_at=NOW() WHERE status='queued' AND source<>'manual' RETURNING account_id) UPDATE model_attribution_state SET pass_streak=0 WHERE account_id IN (SELECT account_id FROM ended)`)
		if e != nil {
			return nil, e
		}
		if disabledCount, err = disabled.RowsAffected(); err != nil {
			return nil, err
		}
	}
	_ = disabledCount // History is pruned by account, outside the claim critical section.
	limit := c.MaxConcurrentJobs
	if limit == 0 {
		limit = 8
	}
	var executing int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM model_attribution_jobs WHERE claim_id IS NOT NULL AND lease_until > NOW()`).Scan(&executing); err != nil {
		return nil, err
	}
	if executing >= limit {
		return nil, tx.Commit()
	}
	var jobID int64
	var firstStart bool
	err = tx.QueryRowContext(ctx, `SELECT j.id,j.status='queued' AND j.started_at IS NULL FROM model_attribution_jobs j
WHERE (j.status='queued' OR (j.status='retry_wait' AND j.next_attempt_at<=NOW()))
AND NOT EXISTS (SELECT 1 FROM model_attribution_jobs active WHERE active.account_id=j.account_id AND active.id<>j.id AND active.claim_id IS NOT NULL AND active.lease_until>NOW())
ORDER BY COALESCE(j.next_attempt_at,j.created_at),j.id LIMIT 1 FOR UPDATE OF j SKIP LOCKED`).Scan(&jobID, &firstStart)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	j, err := scanAttribution(tx.QueryRowContext(ctx, `UPDATE model_attribution_jobs SET status='running',reason='',started_at=COALESCE(started_at,NOW()),claim_id=$1,lease_until=NOW()+interval '45 seconds',next_attempt_at=NULL WHERE id=$2 RETURNING `+attributionColumns, uuid.NewString(), jobID))
	if err != nil {
		return nil, err
	}
	if firstStart && j.Snapshot.Version >= 3 && j.Snapshot.Daybreak == nil {
		// Freeze business-account preferences only when execution first starts.
		// Resumed 503 waits retain this snapshot, even if account settings changed.
		preferences, err := attributionDaybreakPreferences(ctx, tx, j.AccountID)
		if err != nil {
			return nil, err
		}
		j.Snapshot.Daybreak = &preferences
		snapshot, err := json.Marshal(j.Snapshot)
		if err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE model_attribution_jobs SET snapshot=$3 WHERE id=$1 AND claim_id=$2 AND status='running'`, j.ID, j.Claim, snapshot); err != nil {
			return nil, err
		}
	}
	return j, tx.Commit()
}

func attributionDaybreakPreferences(ctx context.Context, tx *sql.Tx, accountID int64) (service.DiagnosticDaybreakPreferences, error) {
	a := &service.Account{ID: accountID}
	var credentials, extra []byte
	err := tx.QueryRowContext(ctx, `SELECT platform,type,credentials,extra FROM accounts WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, accountID).Scan(&a.Platform, &a.Type, &credentials, &extra)
	if errors.Is(err, sql.ErrNoRows) {
		// Execution validation retains the existing account-missing outcome.
		return service.DiagnosticDaybreakPreferences{}, nil
	}
	if err != nil {
		return service.DiagnosticDaybreakPreferences{}, err
	}
	if err = json.Unmarshal(credentials, &a.Credentials); err != nil {
		return service.DiagnosticDaybreakPreferences{}, err
	}
	if len(extra) != 0 {
		if err = json.Unmarshal(extra, &a.Extra); err != nil {
			return service.DiagnosticDaybreakPreferences{}, err
		}
	}
	return service.ReadDiagnosticDaybreakPreferences(a), nil
}

func (r *attributionRepository) Heartbeat(ctx context.Context, j *service.AttributionJob) (bool, error) {
	var running bool
	err := r.db.QueryRowContext(ctx, `UPDATE model_attribution_jobs SET lease_until=NOW()+interval '45 seconds'
WHERE id=$1 AND claim_id=$2 AND status IN ('running','cancelled') AND lease_until>NOW() RETURNING status='running'`, j.ID, j.Claim).Scan(&running)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return running, err
}
func validAttributionSnapshot(old, current service.AttributionSnapshot, skip string) bool {
	return skip == "" && old.ConfigVersion == current.ConfigVersion && old.Fence == current.Fence && service.SameAttributionDetector(old.Detector, current.Detector)
}
func (r *attributionRepository) Validate(ctx context.Context, j *service.AttributionJob) (bool, error) {
	tx, err := r.transaction(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	owned, err := ownsAttributionClaim(ctx, tx, j)
	if err != nil || !owned {
		return false, err
	}
	c, err := attributionConfig(ctx, tx)
	if err != nil {
		return false, err
	}
	a, s, skip, err := attributionSnapshot(ctx, tx, j.AccountID, c, j.Source == "manual")
	if err != nil {
		return false, err
	}
	if j.Snapshot.Version >= 2 {
		return validAttributionAuthorization(j.Snapshot, a, s, skip), nil
	}
	if j.Source != "manual" && service.AccountDiagnosticRateLimited(a, j.Snapshot.Policy.Model, time.Now()) {
		return false, service.ErrDiagnosticRateLimited
	}
	return validAttributionSnapshot(j.Snapshot, s, skip), nil
}

func ownsAttributionClaim(ctx context.Context, tx *sql.Tx, j *service.AttributionJob) (bool, error) {
	if j == nil || j.Claim == "" {
		return false, nil
	}
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM model_attribution_jobs WHERE id=$1 AND claim_id=$2 AND status='running' AND lease_until>NOW() FOR UPDATE`, j.ID, j.Claim).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func validAttributionAuthorization(old service.AttributionSnapshot, a *service.Account, current service.AttributionSnapshot, skip string) bool {
	if a == nil || skip == "account_missing" || skip == "authorization_changed" {
		return false
	}
	return old.Authorization == service.AttributionDigest([]any{current.Authorization, a.ParentAccountID})
}

func attributionExecutionFailureBaseline(snapshot service.AttributionSnapshot) string {
	// Automatic model/group/scheduling changes must not reset execution failures.
	return service.AttributionDigest([]any{snapshot.ConfigVersion, snapshot.Authorization, snapshot.Daybreak, service.AttributionPolicyDigest(snapshot)})
}

func previousAttributionExecutionFailureStreak(ctx context.Context, tx *sql.Tx, j *service.AttributionJob) (int, error) {
	var status, authorization string
	var snapshotJSON, resultJSON []byte
	err := tx.QueryRowContext(ctx, `SELECT status,snapshot,authorization_digest,result
		FROM model_attribution_jobs WHERE account_id=$1 AND id<$2 AND finished_at IS NOT NULL ORDER BY id DESC LIMIT 1`, j.AccountID, j.ID).
		Scan(&status, &snapshotJSON, &authorization, &resultJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return 1, nil
	}
	if err != nil {
		return 0, err
	}
	if status != "failed" && status != "mismatch" {
		return 1, nil
	}
	var previous service.AttributionResult
	if err = json.Unmarshal(resultJSON, &previous); err != nil {
		return 0, err
	}
	if status == "mismatch" && !previous.ExecutionFailureAsMismatch {
		return 1, nil
	}
	var previousSnapshot service.AttributionSnapshot
	if err = json.Unmarshal(snapshotJSON, &previousSnapshot); err != nil {
		return 0, err
	}
	previousSnapshot.Authorization = authorization
	if attributionExecutionFailureBaseline(previousSnapshot) != attributionExecutionFailureBaseline(j.Snapshot) {
		return 1, nil
	}
	return previous.ExecutionFailureStreak + 1, nil
}

func applyAttributionOverrides(s *service.AttributionSnapshot, options service.AttributionProbeOptions) {
	if options.Model != "" {
		s.Policy.Model = options.Model
	}
	if options.ExpectedModels != nil {
		s.Policy.ExpectedModels = *options.ExpectedModels
	}
	s.Policy.ExpectedModels = service.ExpectedAttributionModels(s.Policy)
}

// Checkpoints and their public counters commit together, and only the live
// worker may publish them. Raw answers never enter result or snapshot JSON.
func (r *attributionRepository) SaveCheckpoint(ctx context.Context, j *service.AttributionJob) (bool, error) {
	return r.saveCheckpoint(ctx, j, nil)
}

func (r *attributionRepository) DeferRetry(ctx context.Context, j *service.AttributionJob, next time.Time) (bool, error) {
	return r.saveCheckpoint(ctx, j, &next)
}

func (r *attributionRepository) saveCheckpoint(ctx context.Context, j *service.AttributionJob, next *time.Time) (bool, error) {
	if j == nil || !service.ValidAttributionCheckpoint(j.Checkpoint) {
		return false, service.ErrAttributionInvalid
	}
	checkpoint, err := json.Marshal(j.Checkpoint)
	if err != nil {
		return false, err
	}
	result, err := json.Marshal(j.Result)
	if err != nil {
		return false, err
	}
	tx, err := r.transaction(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	owned, err := ownsAttributionClaim(ctx, tx, j)
	if err != nil || !owned {
		return false, err
	}
	if j.Snapshot.Version >= 6 {
		if !j.Snapshot.Detector.Valid() {
			return false, service.ErrAttributionInvalid
		}
		var firstCheckpoint bool
		var storedDetectorJSON []byte
		if err = tx.QueryRowContext(ctx, `SELECT checkpoint IS NULL,snapshot->'detector' FROM model_attribution_jobs WHERE id=$1`, j.ID).Scan(&firstCheckpoint, &storedDetectorJSON); err != nil {
			return false, err
		}
		var storedDetector *service.AttributionDetector
		if len(storedDetectorJSON) != 0 {
			if err = json.Unmarshal(storedDetectorJSON, &storedDetector); err != nil {
				return false, err
			}
		}
		if !service.SameAttributionDetector(j.Snapshot.Detector, storedDetector) && (!firstCheckpoint || j.Checkpoint.CompletedCount() != 0 || j.Result.CompletedProbes != 0 || j.Result.Retries != 0) {
			return false, service.ErrAttributionInvalid
		}
		detectorJSON, err := json.Marshal(j.Snapshot.Detector)
		if err != nil {
			return false, err
		}
		// Bind the live identity with the first challenge checkpoint under the
		// same claim/transaction. Never replace the other frozen policy fields.
		if _, err = tx.ExecContext(ctx, `UPDATE model_attribution_jobs SET snapshot=jsonb_set(snapshot,'{detector}',$2::jsonb) WHERE id=$1`, j.ID, detectorJSON); err != nil {
			return false, err
		}
	}
	if next == nil {
		_, err = tx.ExecContext(ctx, `UPDATE model_attribution_jobs SET checkpoint=$3,result=$4 WHERE id=$1 AND claim_id=$2`, j.ID, j.Claim, checkpoint, result)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE model_attribution_jobs SET checkpoint=$3,result=$4,status='retry_wait',reason='upstream_http_503',next_attempt_at=$5,lease_until=NULL,claim_id=NULL WHERE id=$1 AND claim_id=$2`, j.ID, j.Claim, checkpoint, result, next)
	}
	if err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	if next != nil {
		j.Status, j.Reason, j.NextAttemptAt = "retry_wait", "upstream_http_503", next
	}
	return true, nil
}

func (r *attributionRepository) Cancel(ctx context.Context, id int64) (*service.AttributionJob, error) {
	tx, err := r.transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	j, err := scanAttribution(tx.QueryRowContext(ctx, `SELECT `+attributionColumns+` FROM model_attribution_jobs WHERE id=$1 FOR UPDATE`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrAttributionNotFound
	}
	if err != nil {
		return nil, err
	}
	if j.Status != "queued" && j.Status != "running" && j.Status != "retry_wait" {
		return j, tx.Commit()
	}
	j.Result.Action, j.Result.PassStreak = "none", 0
	result, err := json.Marshal(j.Result)
	if err != nil {
		return nil, err
	}
	j, err = scanAttribution(tx.QueryRowContext(ctx, `UPDATE model_attribution_jobs SET status='cancelled',reason='cancelled',result=$2,finished_at=NOW(),checkpoint=NULL,next_attempt_at=NULL WHERE id=$1 RETURNING `+attributionColumns, id, result))
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE model_attribution_state SET pass_streak=0 WHERE account_id=$1`, j.AccountID); err != nil {
		return nil, err
	}
	if err = pruneAttribution(ctx, tx, j.AccountID); err != nil {
		return nil, err
	}
	return j, tx.Commit()
}

func (r *attributionRepository) finishAttempt(ctx context.Context, j *service.AttributionJob, expired bool) error {
	tx, err := r.transaction(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	owned := false
	if !expired {
		owned, err = ownsAttributionClaim(ctx, tx, j)
	}
	if expired {
		current, readErr := scanAttribution(tx.QueryRowContext(ctx, `SELECT `+attributionColumns+` FROM model_attribution_jobs WHERE id=$1 AND COALESCE(claim_id::text,'')=$2 AND status='running' AND (lease_until IS NULL OR lease_until<NOW()) FOR UPDATE`, j.ID, j.Claim))
		if errors.Is(readErr, sql.ErrNoRows) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		*j = *current
		j.Status, j.Reason = "failed", "interrupted"
		owned = true
	}
	if err != nil {
		return err
	}
	if !owned {
		return nil
	}
	passStreak := 0
	accountChanged := false
	var qqAccount *service.Account
	j.Result.PassStreak = 0
	j.Result.ExecutionFailureStreak = 0
	j.Result.ExecutionFailureAsMismatch = false
	if j.Status == "passed" || j.Status == "mismatch" || j.Status == "failed" {
		c, e := attributionConfig(ctx, tx)
		if e != nil {
			return e
		}
		a, s, skip, e := attributionSnapshot(ctx, tx, j.AccountID, c, j.Source == "manual", j.Snapshot.Policy.ActionGroups()...)
		if e != nil {
			return e
		}
		if j.Snapshot.Version < 2 && j.Source != "manual" && skip == "" && service.AccountDiagnosticRateLimited(a, j.Snapshot.Policy.Model, time.Now()) {
			skip = service.ErrDiagnosticRateLimited.Error()
		}
		valid := validAttributionSnapshot(j.Snapshot, s, skip)
		authorizationValid := valid
		modeChanged := j.Snapshot.EffectiveResultMode() != s.ResultMode
		schedulingChanged := j.Snapshot.Version >= 4 && j.Snapshot.SchedulingRevision != s.SchedulingRevision
		groupsChanged := j.Snapshot.Version >= 5 && j.Snapshot.EffectiveResultMode() == service.AttributionResultModeReplace && j.Snapshot.Policy.ChangesGroups() &&
			(j.Snapshot.AccountGroups == nil || a == nil || !reflect.DeepEqual(*j.Snapshot.AccountGroups, service.AttributionAccountGroups(a.AccountGroups)))
		if j.Snapshot.Version >= 2 {
			authorizationValid = validAttributionAuthorization(j.Snapshot, a, s, skip)
			s.Version = j.Snapshot.Version
			if j.Snapshot.Version >= 6 {
				// Configuration retains the last connection metadata for display;
				// the running round owns its detector identity. It still participates
				// in the consecutive-pass digest below, independently of settings.
				s.Detector = j.Snapshot.Detector
			}
			applyAttributionOverrides(&s, j.Snapshot.Overrides)
			// Engine catalogs are independently synchronized and probes bypass mappings.
			// Catalog changes cannot invalidate scheduling recovery; all identity,
			// policy and administrator scheduling fences still apply.
			valid = authorizationValid && !modeChanged && !schedulingChanged && s.ConfigVersion == j.Snapshot.ConfigVersion &&
				service.SameAttributionDetector(j.Snapshot.Detector, s.Detector) &&
				service.AttributionPolicyDigest(j.Snapshot) == service.AttributionPolicyDigest(s) &&
				(a.IsCodexEngine() || j.Snapshot.MappingDigest == s.MappingDigest)
			// All accepted runs use the same identity representation for the
			// consecutive-pass baseline, regardless of current group membership.
			s.Authorization = j.Snapshot.Authorization
		}
		valid = valid && !modeChanged && !schedulingChanged && !groupsChanged
		executionFailureThresholdReached := false
		if j.Status == "failed" && a != nil && a.IsOpenAIOAuth() && valid {
			j.Result.ExecutionFailureStreak, e = previousAttributionExecutionFailureStreak(ctx, tx, j)
			if e != nil {
				return e
			}
			if j.Result.ExecutionFailureStreak >= 3 {
				j.Status = "mismatch"
				executionFailureThresholdReached = true
				j.Result.ExecutionFailureAsMismatch = true
			}
		}
		if valid && j.Status != "failed" {
			qqAccount = a
		}
		// Exclusions restrict writeback only: a running diagnostic retains its
		// verdict even when protection was added after it started.
		if j.Status == "failed" {
			j.Result.Action = "none"
		} else if authorizationValid && (j.Snapshot.AutomaticChangesExcluded || s.AutomaticChangesExcluded) {
			qqAccount = a
			j.Result.Action, j.Reason = "record_only", "automatic_changes_excluded"
		} else if !valid {
			j.Result.Action = "stale"
			j.Reason = "configuration_or_authorization_changed"
			if j.Snapshot.Version >= 2 && authorizationValid {
				j.Result.Action, j.Reason = "stale_policy", "policy_changed"
				if modeChanged {
					j.Reason = "result_mode_changed"
				} else if schedulingChanged {
					j.Reason = "scheduling_changed"
				} else if groupsChanged {
					j.Reason = "account_groups_changed"
				}
			} else if j.Snapshot.Version >= 2 {
				j.Status, j.Reason = "failed", "authorization_changed"
			} else if j.Snapshot.Version < 2 && skip == service.ErrDiagnosticRateLimited.Error() {
				j.Status, j.Reason = "skipped", skip
			}
		} else if reason := j.ManualResultWritebackReason(a); reason != "" {
			// A manual diagnostic may finish and retain its real verdict, but it
			// cannot consume the first applicable result or gain a pass streak.
			j.Result.Action, j.Reason = "record_only", reason
		} else if a.IsCodexEngine() && j.Snapshot.EffectiveResultMode() == service.AttributionResultModeReplace {
			// Engine owns its advertised models. Diagnostics retain the verdict but
			// never consume first-application eligibility or change mappings/groups.
			j.Result.Action, j.Reason = "record_only", "engine_models_managed_by_upstream"
		} else if j.Snapshot.Version >= 3 && j.Snapshot.Daybreak != nil && *j.Snapshot.Daybreak != service.ReadDiagnosticDaybreakPreferences(a) {
			j.Result.Action, j.Reason = "stale_policy", "daybreak_preferences_changed"
		} else if issue := service.AttributionDaybreakIssue(j.Snapshot, j.Result); issue != "" && !executionFailureThresholdReached {
			j.Result.Action, j.Reason = "stale_policy", issue
		} else if j.Snapshot.EffectiveResultMode() == service.AttributionResultModeReplace && (len(s.Policy.HighModels) == 0 || len(s.Policy.LowModels) == 0) {
			// Manual diagnostics work before automatic allowlist management is set up.
			// Never clear an account's mappings or mark an unapplied policy as synced.
			j.Result.Action = "unconfigured"
		} else if reason, err := r.attributionTargetGroupIssue(ctx, tx, a, j); err != nil {
			return err
		} else if reason != "" {
			j.Result.Action, j.Reason = "actions_blocked", reason
		} else {
			var version int64
			var auth, policy, previousVerdict string
			var previousPassStreak int
			var pauseRevision sql.NullInt64
			e = tx.QueryRowContext(ctx, `SELECT config_version,authorization_digest,policy_digest,pass_streak,pause_revision,verdict FROM model_attribution_state WHERE account_id=$1 FOR UPDATE`, j.AccountID).Scan(&version, &auth, &policy, &previousPassStreak, &pauseRevision, &previousVerdict)
			if e != nil {
				return e
			}
			j.Result.Action = "unchanged"
			// The first applicable verdict initializes the allowlist immediately.
			// Keep this independent of the streak baseline: policy changes, failed
			// tests and history pruning must not grant another first-result bypass.
			firstWhitelistResult := j.Snapshot.EffectiveResultMode() == service.AttributionResultModeReplace && previousVerdict == ""
			// Manual and initial tests may use a different probe from the periodic policy.
			// Keep that baseline distinct so the next periodic result synchronizes it.
			currentPolicy := service.AttributionResultPolicyDigest(j.Snapshot, j.Result)
			if version != s.ConfigVersion || auth != s.Authorization || policy != currentPolicy {
				previousPassStreak = 0
			}
			if j.Status == "passed" {
				passStreak = min(previousPassStreak+1, 2)
				j.Result.PassStreak = passStreak
				if passStreak < 2 && !firstWhitelistResult {
					j.Result.Action = "awaiting_confirmation"
				}
			}
			if j.Snapshot.EffectiveResultMode() == service.AttributionResultModeSchedule {
				accountChanged, e = applyAttributionScheduling(ctx, tx, a, j, passStreak, pauseRevision)
				if e != nil {
					return e
				}
			} else if firstWhitelistResult || j.Status == "mismatch" || passStreak == 2 && previousPassStreak < 2 {
				policy := j.Snapshot.Policy
				if j.Snapshot.Version < 5 {
					policy = policy.WithoutActions()
				}
				models, mapping, groups := policy.HighModels, policy.HighModelMapping, policy.HighGroupIDs
				action := "high"
				if j.Status == "mismatch" {
					models, mapping, groups = policy.LowModels, policy.LowModelMapping, policy.LowGroupIDs
					action = "low"
				}
				current, _ := a.Credentials["model_mapping"].(map[string]any)
				next := service.AttributionActionModelMapping(current, models, mapping)
				j.Result.AppliedTier = action
				if j.Snapshot.Version >= 5 {
					j.Result.Before = current
					if current == nil {
						j.Result.Before = map[string]any{}
					}
					j.Result.After = next
				}
				if !reflect.DeepEqual(current, next) {
					b, e := json.Marshal(next)
					if e != nil {
						return e
					}
					if _, e = tx.ExecContext(ctx, `UPDATE accounts SET credentials=jsonb_set(COALESCE(credentials,'{}'::jsonb),'{model_mapping}',$2::jsonb),updated_at=NOW() WHERE id=$1`, a.ID, b); e != nil {
						return e
					}
					accountChanged = true
					j.Result.Action = action
					if j.Snapshot.Version < 5 {
						j.Result.Before = current
						j.Result.After = next
					}
				}
				if groups != nil {
					before := append([]int64{}, a.GroupIDs...)
					j.Result.GroupsBefore, j.Result.GroupsAfter = &before, &before
					if !sameAttributionGroupIDs(before, *groups) {
						after := append([]int64{}, (*groups)...)
						if e = replaceAttributionGroups(ctx, tx, a.ID, after); e != nil {
							return e
						}
						j.Result.GroupsAfter = &after
						accountChanged = true
						j.Result.Action = action
					}
				}
			}
			if accountChanged {
				affectedGroups := a.GroupIDs
				if j.Result.GroupsAfter != nil {
					affectedGroups = mergeGroupIDs(affectedGroups, *j.Result.GroupsAfter)
				}
				if e = enqueueSchedulerOutbox(ctx, tx, service.SchedulerOutboxEventAccountChanged, &a.ID, nil, buildSchedulerGroupPayload(affectedGroups)); e != nil {
					return e
				}
			}
			if _, e = tx.ExecContext(ctx, `UPDATE model_attribution_state SET config_version=$2,authorization_digest=$3,verdict=$4,policy_digest=$5 WHERE account_id=$1`, j.AccountID, s.ConfigVersion, s.Authorization, j.Status, currentPolicy); e != nil {
				return e
			}
		}
	}
	// Non-passing results break the pass streak. Failed results below the OAuth
	// threshold, abnormal, skipped, stale and unconfigured results keep the last verdict.
	// This is committed with the job, account change and outbox, including on recovery.
	if _, err = tx.ExecContext(ctx, `UPDATE model_attribution_state SET pass_streak=$2 WHERE account_id=$1`, j.AccountID, passStreak); err != nil {
		return err
	}
	if j.Result.Action == "" {
		j.Result.Action = "none"
	}
	b, err := json.Marshal(j.Result)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE model_attribution_jobs SET status=$3,reason=$4,result=$5,finished_at=NOW(),lease_until=NULL,claim_id=NULL,checkpoint=NULL,next_attempt_at=NULL WHERE id=$1 AND COALESCE(claim_id::text,'')=$2 AND status='running'`, j.ID, j.Claim, j.Status, j.Reason, b); err != nil {
		return err
	}
	if err = qqRecordAttribution(ctx, tx, qqAccount, j, accountChanged); err != nil {
		return err
	}
	if err = pruneAttribution(ctx, tx, j.AccountID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if accountChanged && r.onAccountChanged != nil {
		r.onAccountChanged(ctx, j.AccountID)
	}
	return nil
}

// The account row and attribution state are already locked. A pause is owned
// only while its revision still matches; even an explicit false-to-false admin
// update revokes ownership through the account scheduling-revision trigger.
func applyAttributionScheduling(ctx context.Context, tx *sql.Tx, a *service.Account, j *service.AttributionJob, passStreak int, pauseRevision sql.NullInt64) (bool, error) {
	before, after := a.Schedulable, a.Schedulable
	j.Result.SchedulingBefore, j.Result.SchedulingAfter = &before, &after
	owned := !a.Schedulable && pauseRevision.Valid && pauseRevision.Int64 == a.SchedulingRevision
	if !owned {
		pauseRevision = sql.NullInt64{}
	}
	changed := false
	if j.Status == "mismatch" {
		j.Result.Action = "schedule_already_paused"
		if a.Schedulable {
			var revision int64
			if err := tx.QueryRowContext(ctx, `UPDATE accounts SET schedulable=false,updated_at=NOW() WHERE id=$1 RETURNING scheduling_revision`, a.ID).Scan(&revision); err != nil {
				return false, err
			}
			pauseRevision = sql.NullInt64{Int64: revision, Valid: true}
			after, changed = false, true
			j.Result.Action = "schedule_paused"
		}
	} else if passStreak >= 2 && !a.Schedulable {
		j.Result.Action = "schedule_manual_pause"
		if owned {
			j.Result.Action = "schedule_ineligible"
			now := time.Now()
			eligible := a.Status == service.StatusActive && (a.ExpiresAt == nil || now.Before(*a.ExpiresAt)) && !service.AccountDiagnosticRateLimited(a, j.Snapshot.Policy.Model, now)
			if eligible && a.IsOpenAIOAuth() {
				// Keep authorization pauses authoritative even if an older account row
				// still says active. Legacy OAuth accounts without a managed grant keep
				// their existing execution-time credential validation.
				var grantActive bool
				err := tx.QueryRowContext(ctx, `SELECT status=$2 AND NOT auth_pause_owned FROM account_openai_oauth_credentials WHERE account_id=$1`, a.ID, service.OpenAIOAuthAuthorizationAuthorized).Scan(&grantActive)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return false, err
				}
				eligible = errors.Is(err, sql.ErrNoRows) || grantActive
			}
			if eligible {
				if _, err := tx.ExecContext(ctx, `UPDATE accounts SET schedulable=true,updated_at=NOW() WHERE id=$1`, a.ID); err != nil {
					return false, err
				}
				pauseRevision = sql.NullInt64{}
				after, changed = true, true
				j.Result.Action = "schedule_resumed"
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE model_attribution_state SET pause_revision=$2 WHERE account_id=$1`, a.ID, pauseRevision); err != nil {
		return false, err
	}
	return changed, nil
}
func (r *attributionRepository) Get(ctx context.Context, id int64) (*service.AttributionJob, error) {
	j, err := scanAttribution(r.db.QueryRowContext(ctx, `SELECT `+attributionPublicColumns+` FROM model_attribution_jobs WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrAttributionNotFound
	}
	return j, err
}
func (r *attributionRepository) List(ctx context.Context, accountID int64, page, size int) (*service.AttributionPage, error) {
	p := &service.AttributionPage{Page: page, PageSize: size}
	if err := r.db.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER(WHERE status='queued'),count(*) FILTER(WHERE status='running'),count(*) FILTER(WHERE status='retry_wait') FROM model_attribution_jobs WHERE ($1::bigint=0 OR account_id=$1)`, accountID).Scan(&p.Total, &p.Queued, &p.Running, &p.RetryWait); err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, `SELECT `+attributionPublicColumns+` FROM model_attribution_jobs WHERE ($1::bigint=0 OR account_id=$1) ORDER BY id DESC LIMIT $2 OFFSET $3`, accountID, size, (page-1)*size)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	p.Items, err = attributionRows(rows)
	return p, err
}
func (r *attributionRepository) Summaries(ctx context.Context, ids []int64) (map[int64]*service.AttributionSummary, error) {
	out := map[int64]*service.AttributionSummary{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := r.db.QueryContext(ctx, `SELECT `+attributionPublicColumns+` FROM (SELECT DISTINCT ON(account_id,(finished_at IS NULL)) * FROM model_attribution_jobs WHERE account_id=ANY($1) ORDER BY account_id,(finished_at IS NULL),id DESC) latest`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items, err := attributionRows(rows)
	if err != nil {
		return nil, err
	}
	for _, j := range items {
		j.Checkpoint = nil
		if out[j.AccountID] == nil {
			out[j.AccountID] = &service.AttributionSummary{}
		}
		j.Result.Before = nil
		j.Result.After = nil
		if j.Result.Analysis != nil {
			j.Result.Analysis.Results = nil
			j.Result.Analysis.Diagnostics = nil
		}
		j.Result.Usage = nil
		j.Result.ActualModels = nil
		j.Result.UpstreamModels = nil
		j.Snapshot.Policy.HighModels = nil
		j.Snapshot.Policy.LowModels = nil
		if j.FinishedAt == nil {
			out[j.AccountID].Active = j
		} else {
			out[j.AccountID].Latest = j
		}
	}
	// Ownership is live account state, not an inference from the latest historical
	// result. A manual scheduling write or mode change invalidates it immediately.
	pauses, err := r.db.QueryContext(ctx, `SELECT a.id,COALESCE(NOT a.schedulable AND a.extra->'openai_attribution_replace_whitelist_enabled'='false'::jsonb AND s.pause_revision=a.scheduling_revision,false) FROM accounts a LEFT JOIN model_attribution_state s ON s.account_id=a.id WHERE a.id=ANY($1) AND a.deleted_at IS NULL`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer func() { _ = pauses.Close() }()
	for pauses.Next() {
		var id int64
		var paused bool
		if err = pauses.Scan(&id, &paused); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = &service.AttributionSummary{}
		}
		out[id].SchedulingPausedByAttribution = paused
	}
	if err = pauses.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
