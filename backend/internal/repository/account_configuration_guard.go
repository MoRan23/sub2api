package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"strings"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

const installationOwnerSQL = "platform = 'openai' AND type IN ('oauth', 'setup-token') AND parent_account_id IS NULL"

func lockAccountConfiguration(ctx context.Context, client *dbent.Client, id int64) (*service.Account, error) {
	rows, err := client.QueryContext(ctx, `SELECT platform, type, parent_account_id, credentials, extra, schedulable, scheduling_revision, status
		FROM accounts WHERE id = $1 AND deleted_at IS NULL FOR NO KEY UPDATE`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, service.ErrAccountNotFound
	}
	current := &service.Account{ID: id}
	var parent sql.NullInt64
	var credentials, extra []byte
	if err := rows.Scan(&current.Platform, &current.Type, &parent, &credentials, &extra, &current.Schedulable, &current.SchedulingRevision, &current.Status); err != nil {
		return nil, err
	}
	if parent.Valid {
		current.ParentAccountID = &parent.Int64
	}
	if len(credentials) > 0 {
		if err := json.Unmarshal(credentials, &current.Credentials); err != nil {
			return nil, err
		}
	}
	if len(extra) > 0 {
		if err := json.Unmarshal(extra, &current.Extra); err != nil {
			return nil, err
		}
	}
	return current, rows.Err()
}

// Extra patches have no implicit ownership: background snapshots cannot write
// managed fields. Admin intent is separate from, and scoped more narrowly than,
// the map being saved. Every target must have the same explicit intent.
func accountConfigurationExtraPatch(ctx context.Context, ids []int64, updates map[string]any) map[string]any {
	filtered := service.StripRetiredCodexStateExtra(updates)
	// Capacity observations are owned exclusively by the conditional sync writer.
	delete(filtered, service.CodexEngineCapacitySyncExtraKey)
	delete(filtered, service.CodexEngineModelsSyncExtraKey)
	delete(filtered, codexEngineSourceRevisionKey)
	delete(filtered, "openai_pinned_installation_id")
	delete(filtered, "openai_installation_rotate_enabled")
	for _, key := range []string{"openai_installation_pin_enabled", "enable_tls_fingerprint", "tls_fingerprint_profile_id", "openai_passthrough_model_filter", service.OpenAIDaybreakBlueEnabledKey, service.OpenAIDaybreakRedEnabledKey, service.OpenAIAPIKeyAutoAttributionEnabledExtraKey, service.OpenAIAttributionReplaceWhitelistEnabledExtraKey, service.ForceOpenAIFastExtraKey, service.ForceOpenAIUltrafastExtraKey, service.FreeOpenAIFastExtraKey, service.FreeOpenAIUltrafastExtraKey, service.OpenAIShortTermEnabledExtraKey, service.OpenAIExpectedExpiresAtExtraKey} {
		delete(filtered, key)
		if len(ids) == 0 {
			continue
		}
		intent := service.AccountConfigurationIntentFromContext(ctx, ids[0])
		value, explicit := intent.Extra[key]
		for _, id := range ids[1:] {
			other, exists := service.AccountConfigurationIntentFromContext(ctx, id).Extra[key]
			explicit = explicit && exists && reflect.DeepEqual(value, other)
		}
		if explicit {
			if filtered == nil {
				filtered = make(map[string]any)
			}
			filtered[key] = value
		}
	}
	return filtered
}

func openAIOAuthCredentialOwnerExpression(credentialsExpression string) string {
	return "platform = 'openai' AND type = 'oauth' AND parent_account_id IS NULL AND LOWER(BTRIM(COALESCE((" + credentialsExpression + ") ->> 'auth_mode', ''))) NOT IN ('personalaccesstoken', 'personal_access_token', 'agentidentity') AND LOWER(BTRIM(COALESCE((" + credentialsExpression + ") ->> 'openai_auth_mode', ''))) NOT IN ('personalaccesstoken', 'personal_access_token', 'agentidentity')"
}

func afterAccountConfigurationCommit(ctx context.Context, notify func()) {
	if tx := dbent.TxFromContext(ctx); tx != nil {
		tx.OnCommit(func(next dbent.Committer) dbent.Committer {
			return dbent.CommitFunc(func(ctx context.Context, tx *dbent.Tx) error {
				if err := next.Commit(ctx, tx); err != nil {
					return err
				}
				notify()
				return nil
			})
		})
		return
	}
	notify()
}

func guardedAccountExtraExpression(expression string, credentialExpressions ...string) string {
	expression = "CASE WHEN platform = 'openai' AND type = 'oauth' AND parent_account_id IS NULL THEN (" + expression + ") ELSE (" + expression + ") - 'openai_short_term_enabled' - 'openai_expected_expires_at' END"
	expression = "CASE WHEN platform = 'openai' THEN (" + expression + ") ELSE (" + expression + ") - 'force_openai_fast' - 'force_openai_ultrafast' - 'free_openai_fast' - 'free_openai_ultrafast' - 'openai_passthrough_model_filter' END"
	expression = "CASE WHEN platform = 'openai' AND type IN ('oauth','apikey') THEN (" + expression + ") ELSE (" + expression + ") - 'openai_attribution_replace_whitelist_enabled' END"
	expression = "CASE WHEN platform = 'openai' AND type = 'apikey' THEN (" + expression + ") ELSE (" + expression + ") - 'openai_api_key_auto_attribution_enabled' END"
	credentials := "credentials"
	if len(credentialExpressions) > 0 {
		credentials = credentialExpressions[0]
	}
	daybreakEligible := "(" + strings.Replace(openAIOAuthCredentialOwnerExpression(credentials), " AND parent_account_id IS NULL", "", 1) +
		" OR (platform = 'openai' AND type = 'apikey' AND COALESCE((" + expression + ") ->> 'openai_api_key_mode', '') <> 'codex_engine'))"
	expression = "CASE WHEN " + daybreakEligible + " THEN (" + expression + ") ELSE (" + expression + ") - 'openai_daybreak_blue_enabled' - 'openai_daybreak_red_enabled' END"
	expression = "CASE WHEN " + installationOwnerSQL + " THEN (" + expression + ") - 'openai_installation_rotate_enabled'" +
		" ELSE (" + expression + ") - 'openai_installation_rotate_enabled' - 'openai_pinned_installation_id' - 'openai_installation_pin_enabled' END"
	proxy := "proxy_id"
	if len(credentialExpressions) > 1 {
		proxy = credentialExpressions[1]
	}
	expression = guardedCodexEngineSourceExpression(expression, credentials, proxy)
	expression = guardedCodexEngineCapacityExtraExpression(expression)
	return "CASE WHEN " + codexEngineModelOwnerSQL + " AND (" + expression + ") ->> 'openai_api_key_mode' = 'codex_engine' THEN (" + expression + ") ELSE (" + expression + ") - 'codex_engine_models_sync' END"
}

// SQL UPDATE evaluates these expressions against the locked, latest row, so an
// asynchronous token/credential snapshot cannot restore a stale environment UA.
func guardedAccountCredentialsExpression(expression string, allowModeChange ...bool) string {
	protectedKeys := service.OpenAIOAuthProviderCredentialKeys()
	quoted := make([]string, 0, len(protectedKeys))
	for _, key := range protectedKeys {
		quoted = append(quoted, "'"+key+"'")
	}
	keys := "ARRAY[" + strings.Join(quoted, ",") + "]::text[]"
	predicate := openAIOAuthCredentialOwnerExpression("credentials")
	if len(allowModeChange) > 0 && allowModeChange[0] {
		predicate += " AND " + openAIOAuthCredentialOwnerExpression(expression)
	}
	protected := "CASE WHEN " + predicate + " THEN ((" + expression + ") - " + keys + ") || (SELECT COALESCE(jsonb_object_agg(key,value),'{}'::jsonb) FROM jsonb_each(COALESCE(credentials,'{}'::jsonb)) WHERE key=ANY(" + keys + ")) ELSE (" + expression + ") END"
	return "CASE WHEN platform = 'openai' THEN ((" + protected + ") - 'user_agent') || " +
		"CASE WHEN parent_account_id IS NULL AND credentials ? 'user_agent' THEN jsonb_build_object('user_agent', credentials -> 'user_agent') ELSE '{}'::jsonb END" +
		" ELSE (" + expression + ") END"
}

// RegenerateOpenAIInstallationID rechecks eligibility and pin state under the
// same lock as its write; no stale admin read can bypass a concurrent disable.
func (r *accountRepository) RegenerateOpenAIInstallationID(ctx context.Context, id int64, generatedID string) (string, error) {
	baseCtx := ctx
	contextTx := dbent.TxFromContext(ctx)
	client := clientFromContext(ctx, r.client)
	var tx *dbent.Tx
	if contextTx == nil {
		var err error
		tx, err = r.client.Tx(ctx)
		if err != nil {
			return "", err
		}
		defer func() { _ = tx.Rollback() }()
		ctx = dbent.NewTxContext(ctx, tx)
		client = tx.Client()
	}
	current, err := lockAccountConfiguration(ctx, client, id)
	if err != nil {
		return "", err
	}
	if current.Platform != service.PlatformOpenAI || current.ParentAccountID != nil ||
		(current.Type != service.AccountTypeOAuth && current.Type != service.AccountTypeSetupToken) {
		return "", infraerrors.BadRequest("OPENAI_INSTALLATION_REGENERATE_UNSUPPORTED", "only non-shadow OpenAI Codex credential accounts support installation_id regeneration")
	}
	if !current.IsOpenAIInstallationPinEnabled() {
		return "", infraerrors.BadRequest("OPENAI_INSTALLATION_REGENERATE_PIN_DISABLED", "enable fixed installation_id and save the account before regenerating")
	}
	if service.IsOpenAIOAuthOSProfileOwner(current) {
		profiles, _, ensureErr := ensureOpenAIOAuthOSProfilesLocked(ctx, client, current)
		if ensureErr != nil {
			return "", ensureErr
		}
		previous := service.CloneOpenAIOAuthOSProfiles(profiles)
		profile := profiles.Profiles[profiles.DefaultOS]
		profile.InstallationID = generatedID
		profiles.Profiles[profiles.DefaultOS] = profile
		_, err = saveOpenAIOAuthOSProfilesLocked(ctx, client, current, previous, profiles)
	} else {
		_, err = client.ExecContext(ctx, `UPDATE accounts SET extra = jsonb_set(
			COALESCE(extra, '{}'::jsonb) - 'openai_installation_rotate_enabled',
			'{openai_pinned_installation_id}', to_jsonb($2::text), true), updated_at = NOW()
			WHERE id = $1 AND deleted_at IS NULL`, id, generatedID)
	}
	if err != nil {
		return "", err
	}
	if err := enqueueSchedulerOutbox(ctx, client, service.SchedulerOutboxEventAccountChanged, &id, nil, nil); err != nil {
		return "", err
	}
	if tx != nil {
		if err := tx.Commit(); err != nil {
			return "", err
		}
		r.syncSchedulerAccountSnapshot(baseCtx, id)
	}
	return generatedID, nil
}
