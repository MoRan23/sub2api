package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

// Reproduce attributionAccountAuthorization using only its identity fields.
// Rotating tokens are excluded for managed OAuth; legacy authorization scalars
// are read transiently for the digest and never enter notification payloads.
func qqAuthorizationIdentitySQL(account, credential string) string {
	return `jsonb_build_object('generation',COALESCE(` + credential + `.authorization_generation::text,''),
	 'status',COALESCE(` + credential + `.status,''),'id',` + account + `.id,'platform',` + account + `.platform,'type',` + account + `.type,
	 'chatgpt_account_id',` + account + `.credentials->'chatgpt_account_id','chatgpt_user_id',` + account + `.credentials->'chatgpt_user_id',
	 'organization_id',` + account + `.credentials->'organization_id','auth_mode',` + account + `.credentials->'auth_mode',
	 'openai_auth_mode',` + account + `.credentials->'openai_auth_mode') || CASE WHEN ` + credential + `.authorization_generation IS NULL
	 OR (` + account + `.platform='openai' AND ` + account + `.type='oauth' AND (
	 LOWER(BTRIM(COALESCE(` + account + `.credentials->>'auth_mode',''))) IN ('personalaccesstoken','personal_access_token','agentidentity')
	 OR LOWER(BTRIM(COALESCE(` + account + `.credentials->>'openai_auth_mode',''))) IN ('personalaccesstoken','personal_access_token')))
	 THEN jsonb_build_object('access_token',` + account + `.credentials->'access_token','agent_private_key',` + account + `.credentials->'agent_private_key',
	 'agent_runtime_id',` + account + `.credentials->'agent_runtime_id') ELSE '{}'::jsonb END`
}

// Read completed and pending jobs in one live snapshot. Only passed/mismatch
// establish a verdict; incomplete, failed or abnormal probes do not replace it.
// A test may finish after the worker's timestamp while it waits for the lock.
var qqOAuthHealthSQL = `
WITH members AS MATERIALIZED (
 SELECT ag.group_id,ag.account_id FROM account_groups ag
 JOIN groups g ON g.id=ag.group_id AND g.deleted_at IS NULL AND g.status='active'
 JOIN accounts a ON a.id=ag.account_id AND a.deleted_at IS NULL AND a.type='oauth'
 WHERE ag.group_id=ANY($1)
), account_members AS MATERIALIZED (
 SELECT account_id,array_agg(group_id ORDER BY group_id) AS group_ids FROM members GROUP BY account_id
), candidates AS MATERIALIZED (
 SELECT a.id,a.parent_account_id,j.status,j.authorization_digest,j.version,
 (` + qqAuthorizationIdentitySQL("a", "c") + `) AS identity,
 CASE WHEN p.id IS NOT NULL THEN (` + qqAuthorizationIdentitySQL("p", "pc") + `) END AS parent_identity,m.group_ids
 FROM account_members m JOIN accounts a ON a.id=m.account_id
 LEFT JOIN accounts p ON p.id=a.parent_account_id
 LEFT JOIN account_openai_oauth_credentials c ON c.account_id=a.id
 LEFT JOIN account_openai_oauth_credentials pc ON pc.account_id=p.id
 CROSS JOIN LATERAL (
  (SELECT j.status,j.authorization_digest,COALESCE((j.snapshot->>'version')::integer,0) AS version
   FROM model_attribution_jobs j WHERE j.account_id=a.id AND j.finished_at IS NOT NULL
    AND j.status IN ('passed','mismatch')
    AND COALESCE(j.result->>'action','') NOT LIKE 'stale%'
   ORDER BY j.finished_at DESC,j.id DESC LIMIT 1)
  UNION ALL
  SELECT j.status,j.authorization_digest,COALESCE((j.snapshot->>'version')::integer,0) AS version
  FROM model_attribution_jobs j WHERE j.account_id=a.id AND j.finished_at IS NULL
   AND j.status IN ('queued','running','retry_wait')
   AND (j.status<>'running' OR j.lease_until>$2)
 ) j
 WHERE j.status IN ('passed','queued','running','retry_wait')
 AND a.status='active' AND a.schedulable
 AND (NOT a.auto_pause_on_expired OR a.expires_at IS NULL OR a.expires_at>$2)
 AND (a.rate_limit_reset_at IS NULL OR a.rate_limit_reset_at<=$2)
 AND (a.overload_until IS NULL OR a.overload_until<=$2)
 AND (a.temp_unschedulable_until IS NULL OR a.temp_unschedulable_until<=$2)
 AND (c.account_id IS NULL OR c.status='authorized')
 AND (c.refresh_retry_after IS NULL OR c.refresh_retry_after<=$2)
 AND (a.parent_account_id IS NULL OR (p.deleted_at IS NULL AND p.status='active' AND p.platform='openai' AND p.type='oauth' AND p.parent_account_id IS NULL
  AND (NOT p.auto_pause_on_expired OR p.expires_at IS NULL OR p.expires_at>$2)
  AND (p.temp_unschedulable_until IS NULL OR p.temp_unschedulable_until<=$2)
  AND (pc.account_id IS NULL OR pc.status='authorized')
  AND (pc.refresh_retry_after IS NULL OR pc.refresh_retry_after<=$2)))
)
SELECT c.id,c.parent_account_id,c.status,c.authorization_digest,c.version,c.identity,c.parent_identity,c.group_ids
FROM candidates c`

func qqAuthorizationMatches(identityJSON, parentJSON []byte, parentID *int64, version int, expected string) (bool, error) {
	var identity map[string]json.RawMessage
	if err := json.Unmarshal(identityJSON, &identity); err != nil {
		return false, err
	}
	if parentID != nil {
		var parent map[string]json.RawMessage
		if err := json.Unmarshal(parentJSON, &parent); err != nil {
			return false, err
		}
		owner, err := json.Marshal(service.AttributionDigest(parent))
		if err != nil {
			return false, err
		}
		identity["credential_owner"] = owner
	}
	digest := service.AttributionDigest(identity)
	if version < 2 {
		return expected == digest, nil
	}
	authorization, err := json.Marshal(digest)
	if err != nil {
		return false, err
	}
	parent, err := json.Marshal(parentID)
	if err != nil {
		return false, err
	}
	return expected == service.AttributionDigest([]json.RawMessage{authorization, parent}), nil
}

func qqReconcileHealth(ctx context.Context, tx *sql.Tx, cfg service.QQNotificationConfig, now time.Time, groupIDs []int64) error {
	monitored := qqMonitoredGroups(cfg)
	requested := make(map[int64]bool, len(groupIDs))
	for _, id := range groupIDs {
		requested[id] = true
	}
	// Keep deferred checks alive even when a finished test changes no settings.
	rows, err := tx.QueryContext(ctx, `SELECT subject_id FROM qq_notification_states WHERE scope='group' AND state IN ('shortage','checking') AND subject_id=ANY($1)`, pq.Array(monitored))
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		requested[id] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	ids := make([]int64, 0, len(requested))
	for _, id := range monitored {
		if requested[id] {
			ids = append(ids, id)
		}
	}
	return qqUpdateGroupHealth(ctx, tx, cfg, now, ids)
}

// Used by reconciliation and the final delivery check under the QQ worker lock.
func qqUpdateGroupHealth(ctx context.Context, tx *sql.Tx, cfg service.QQNotificationConfig, now time.Time, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, qqOAuthHealthSQL, pq.Array(ids), now)
	if err != nil {
		return err
	}
	groupStates := make(map[int64]string, len(ids))
	for rows.Next() {
		var id int64
		var parentID *int64
		var status, digest string
		var version int
		var identity, parent []byte
		var groups []int64
		if err = rows.Scan(&id, &parentID, &status, &digest, &version, &identity, &parent, pq.Array(&groups)); err != nil {
			rows.Close()
			return err
		}
		matches, matchErr := qqAuthorizationMatches(identity, parent, parentID, version, digest)
		if matchErr != nil {
			rows.Close()
			return matchErr
		}
		if !matches {
			continue
		}
		for _, group := range groups {
			if status == "passed" {
				groupStates[group] = "healthy"
				continue
			}
			if groupStates[group] != "healthy" {
				groupStates[group] = "checking"
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	states := make([]string, len(ids))
	for i, groupID := range ids {
		states[i] = "shortage"
		if state := groupStates[groupID]; state != "" {
			states[i] = state
		}
	}
	rows, err = tx.QueryContext(ctx, `WITH changed AS (
	 INSERT INTO qq_notification_states(scope,subject_id,state,generation,updated_at)
	 SELECT 'group',input.id,input.state,1,$3 FROM unnest($1::bigint[],$2::text[]) input(id,state)
	 JOIN groups g ON g.id=input.id AND g.deleted_at IS NULL AND g.status='active'
	 ON CONFLICT(scope,subject_id) DO UPDATE
	 SET state=EXCLUDED.state,generation=qq_notification_states.generation+
	 CASE WHEN qq_notification_states.state='healthy' OR EXCLUDED.state='healthy' THEN 1 ELSE 0 END,
	 updated_at=EXCLUDED.updated_at
	 WHERE qq_notification_states.state IS DISTINCT FROM EXCLUDED.state
	 RETURNING subject_id,state,generation
	) SELECT subject_id,generation FROM changed WHERE state='shortage' ORDER BY subject_id`, pq.Array(ids), pq.Array(states), now)
	if err != nil {
		return err
	}
	type shortage struct {
		groupID    int64
		generation int64
	}
	shortages := []shortage{}
	for rows.Next() {
		var item shortage
		if err = rows.Scan(&item.groupID, &item.generation); err != nil {
			rows.Close()
			return err
		}
		shortages = append(shortages, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	type recipient struct {
		groups map[int64]int64
	}
	shortageGenerations := make(map[int64]int64, len(shortages))
	for _, item := range shortages {
		shortageGenerations[item.groupID] = item.generation
	}
	recipients := map[string]*recipient{}
	for _, route := range cfg.Routes {
		if !route.Enabled {
			continue
		}
		for _, groupID := range route.GroupIDs {
			generation, ok := shortageGenerations[groupID]
			if !ok {
				continue
			}
			destination := recipients[route.QQGroupID]
			if destination == nil {
				destination = &recipient{groups: map[int64]int64{}}
				recipients[route.QQGroupID] = destination
			}
			destination.groups[groupID] = generation
		}
	}
	targets := make([]string, 0, len(recipients))
	for target := range recipients {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	for _, target := range targets {
		groupGenerations := recipients[target].groups
		groupIDs := make([]int64, 0, len(groupGenerations))
		for id := range groupGenerations {
			groupIDs = append(groupIDs, id)
		}
		sort.Slice(groupIDs, func(i, j int) bool { return groupIDs[i] < groupIDs[j] })
		generations := make([]int64, 0, len(groupIDs))
		dedupGroups := make([]string, 0, len(groupIDs))
		for _, id := range groupIDs {
			generation := groupGenerations[id]
			generations = append(generations, generation)
			dedupGroups = append(dedupGroups, fmt.Sprintf("%d:%d", id, generation))
		}
		event := service.QQNotificationEvent{Kind: "group_unavailable", GroupIDs: groupIDs, GroupGenerations: generations, TargetQQGroupID: target, OccurredAt: now}
		if err = qqEnqueueEvent(ctx, tx, "shortage-batch:"+target+":"+strings.Join(dedupGroups, ","), event); err != nil {
			return err
		}
	}
	return nil
}

func qqAttributionChanges(j *service.AttributionJob) []string {
	changes := make([]string, 0, 4)
	if !reflect.DeepEqual(j.Result.Before, j.Result.After) {
		changes = append(changes, "已调整模型规则")
	}
	if j.Result.GroupsBefore != nil && j.Result.GroupsAfter != nil && !sameAttributionGroupIDs(*j.Result.GroupsBefore, *j.Result.GroupsAfter) {
		changes = append(changes, "已调整所属分组")
	}
	if j.Result.SchedulingBefore != nil && j.Result.SchedulingAfter != nil && *j.Result.SchedulingBefore != *j.Result.SchedulingAfter {
		if *j.Result.SchedulingAfter {
			changes = append(changes, "已恢复调度")
		}
		if !*j.Result.SchedulingAfter {
			changes = append(changes, "已暂停调度")
		}
	}
	return changes
}

func qqRecordAttribution(ctx context.Context, tx *sql.Tx, account *service.Account, j *service.AttributionJob, changed bool) error {
	if account == nil || account.Type != service.AccountTypeOAuth || (!changed && j.Status != "mismatch") || strings.HasPrefix(j.Result.Action, "stale") {
		return nil
	}
	cfg, err := qqConfig(ctx, tx)
	if err != nil {
		return err
	}
	if !cfg.Enabled {
		return nil
	}
	groups := mergeGroupIDs(nil, account.GroupIDs)
	if j.Result.GroupsAfter != nil {
		groups = mergeGroupIDs(groups, *j.Result.GroupsAfter)
	}
	sort.Slice(groups, func(i, k int) bool { return groups[i] < groups[k] })
	monitored := qqMonitoredGroups(*cfg)
	filtered := make([]int64, 0, len(groups))
	for _, group := range groups {
		if qqGroupsOverlap([]int64{group}, monitored) {
			filtered = append(filtered, group)
		}
	}
	kind := "attribution_mismatch"
	if changed {
		kind = "attribution_changed"
	}
	event := service.QQNotificationEvent{Kind: kind, AccountID: account.ID, AccountName: account.Name, GroupIDs: filtered, OccurredAt: time.Now().UTC(), Changes: qqAttributionChanges(j)}
	if changed {
		verdict := "检测通过"
		if j.Status == "mismatch" {
			verdict = "检测不通过"
		}
		event.Changes = append([]string{verdict}, event.Changes...)
	}
	return qqEnqueueEvent(ctx, tx, fmt.Sprintf("attribution:%d:%s", j.ID, kind), event)
}
