package service

import (
	"context"
	"maps"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/google/uuid"
)

// AccountConfigurationIntent is an immutable, request-local write intent. Only
// typed admin entrypoints create it; a credentials/extra snapshot is not intent.
type AccountConfigurationIntent struct {
	Extra        map[string]any
	Environment  *string
	ModelMapping bool
}

type accountConfigurationIntentKey struct{}
type accountConfigurationIntentScope struct {
	ids    map[int64]struct{}
	intent AccountConfigurationIntent
}

func withAccountConfigurationIntent(ctx context.Context, ids []int64, extra map[string]any, environment *string, credentials ...map[string]any) context.Context {
	intent := AccountConfigurationIntent{Extra: make(map[string]any)}
	if len(credentials) > 0 {
		_, intent.ModelMapping = credentials[0]["model_mapping"]
	}
	for _, key := range []string{openAIInstallationPinEnabledKey, "enable_tls_fingerprint", "tls_fingerprint_profile_id", "openai_passthrough_model_filter", OpenAIDaybreakBlueEnabledKey, OpenAIDaybreakRedEnabledKey, OpenAIAPIKeyAutoAttributionEnabledExtraKey, OpenAIAttributionReplaceWhitelistEnabledExtraKey, ForceOpenAIFastExtraKey, ForceOpenAIUltrafastExtraKey, FreeOpenAIFastExtraKey, FreeOpenAIUltrafastExtraKey, OpenAIShortTermEnabledExtraKey, OpenAIExpectedExpiresAtExtraKey} {
		if value, exists := extra[key]; exists {
			intent.Extra[key] = value
		}
	}
	if environment != nil {
		value := *environment
		intent.Environment = &value
	}
	scope := accountConfigurationIntentScope{ids: make(map[int64]struct{}, len(ids)), intent: intent}
	for _, id := range ids {
		scope.ids[id] = struct{}{}
	}
	return context.WithValue(ctx, accountConfigurationIntentKey{}, scope)
}

// AccountConfigurationIntentFromContext returns a copy scoped to this account.
func AccountConfigurationIntentFromContext(ctx context.Context, id int64) AccountConfigurationIntent {
	scope, _ := ctx.Value(accountConfigurationIntentKey{}).(accountConfigurationIntentScope)
	if _, allowed := scope.ids[id]; !allowed {
		return AccountConfigurationIntent{}
	}
	intent := scope.intent
	intent.Extra = maps.Clone(intent.Extra)
	if intent.Environment != nil {
		value := *intent.Environment
		intent.Environment = &value
	}
	return intent
}

// PreserveAccountConfiguration must run with current loaded under the account
// row lock. It preserves managed administrator, identity and transport settings,
// not arbitrary extra fields.
func PreserveAccountConfiguration(current, target *Account, intent AccountConfigurationIntent) error {
	if err := preserveOpenAIAccountFastSettings(current, target, intent.Extra); err != nil {
		return err
	}
	if err := preserveOpenAIShortTermSettings(current, target, intent.Extra); err != nil {
		return err
	}
	target.OpenAIOAuthOSProfiles = CloneOpenAIOAuthOSProfiles(current.OpenAIOAuthOSProfiles)
	if !IsOpenAIOAuthOSProfileOwner(target) {
		target.OpenAIOAuthOSProfiles = nil
	}
	copyCurrent := func(key string) {
		delete(target.Extra, key)
		if value, exists := current.Extra[key]; exists {
			target.Extra[key] = value
		}
	}
	copyCurrent(OpenAIAPIKeyAutoAttributionEnabledExtraKey)
	copyCurrent("openai_passthrough_model_filter")
	if target.Platform != PlatformOpenAI {
		delete(target.Extra, "openai_passthrough_model_filter")
	} else if value, explicit := intent.Extra["openai_passthrough_model_filter"]; explicit {
		target.Extra["openai_passthrough_model_filter"] = value
	}
	copyCurrent(OpenAIAttributionReplaceWhitelistEnabledExtraKey)
	if target.Platform != PlatformOpenAI || (target.Type != AccountTypeOAuth && target.Type != AccountTypeAPIKey) {
		delete(target.Extra, OpenAIAttributionReplaceWhitelistEnabledExtraKey)
	}
	if err := ValidateOpenAIAttributionResultMode(target.Platform, target.Type, intent.Extra); err != nil {
		return err
	}
	if value, explicit := intent.Extra[OpenAIAttributionReplaceWhitelistEnabledExtraKey]; explicit {
		target.Extra[OpenAIAttributionReplaceWhitelistEnabledExtraKey] = value
	}
	if !target.IsOpenAIApiKey() {
		delete(target.Extra, OpenAIAPIKeyAutoAttributionEnabledExtraKey)
	}
	if err := ValidateOpenAIAPIKeyAutoAttribution(target.Platform, target.Type, intent.Extra); err != nil {
		return err
	}
	if value, explicit := intent.Extra[OpenAIAPIKeyAutoAttributionEnabledExtraKey]; explicit {
		target.Extra[OpenAIAPIKeyAutoAttributionEnabledExtraKey] = value
	}
	for _, key := range []string{OpenAIDaybreakBlueEnabledKey, OpenAIDaybreakRedEnabledKey} {
		copyCurrent(key)
	}
	if !IsOpenAIDaybreakAccount(target) {
		delete(target.Extra, OpenAIDaybreakBlueEnabledKey)
		delete(target.Extra, OpenAIDaybreakRedEnabledKey)
	}
	daybreakPatch, err := NormalizeOpenAIDaybreakSettings(target, intent.Extra)
	if err != nil {
		return err
	}
	for _, key := range []string{OpenAIDaybreakBlueEnabledKey, OpenAIDaybreakRedEnabledKey} {
		if value, explicit := daybreakPatch[key]; explicit {
			target.Extra[key] = value
		}
	}
	for _, key := range []string{"enable_tls_fingerprint", "tls_fingerprint_profile_id"} {
		if value, explicit := intent.Extra[key]; explicit {
			target.Extra[key] = value
		} else {
			copyCurrent(key)
		}
	}
	delete(target.Extra, openAIInstallationRotateEnabledKey)
	delete(target.Extra, openAIPinnedInstallationIDKey)
	delete(target.Extra, openAIInstallationPinEnabledKey)
	if isOpenAICodexInstallationOwner(target) {
		if isOpenAICodexInstallationOwner(current) {
			copyCurrent(openAIPinnedInstallationIDKey)
			copyCurrent(openAIInstallationPinEnabledKey)
		} else {
			// Conversion creates a new server-owned identity inside the row lock.
			target.Extra[openAIPinnedInstallationIDKey] = uuid.NewString()
		}
		if value, explicit := intent.Extra[openAIInstallationPinEnabledKey]; explicit {
			target.Extra[openAIInstallationPinEnabledKey] = value
		}
	}
	if target.Platform == PlatformOpenAI {
		target.Credentials = maps.Clone(target.Credentials)
		if target.Credentials == nil {
			target.Credentials = make(map[string]any)
		}
		delete(target.Credentials, "user_agent")
		if !target.IsShadow() && current.Platform == PlatformOpenAI && !current.IsShadow() {
			if value, exists := current.Credentials["user_agent"]; exists {
				target.Credentials["user_agent"] = value
			}
		}
		if intent.Environment != nil && !IsOpenAIOAuthOSProfileOwner(target) {
			if !isOpenAIEnvironmentFingerprintAccount(target) {
				return infraerrors.BadRequest("OPENAI_ENVIRONMENT_FINGERPRINT_UNSUPPORTED", "environment fingerprints are supported only by non-shadow OpenAI OAuth/API-key accounts")
			}
			ua, err := BuildOpenAIUserAgentWithEnvironment(target.GetOpenAIUserAgent(), *intent.Environment)
			if err != nil {
				return infraerrors.BadRequest("OPENAI_ENVIRONMENT_FINGERPRINT_INVALID", err.Error())
			}
			target.Credentials["user_agent"] = ua
		}
		if current.Platform != target.Platform || current.Type != target.Type {
			EnsureOpenAIAccountUserAgent(target)
		}
	}
	if IsOpenAIOAuthOSProfileOwner(target) && target.OpenAIOAuthOSProfiles != nil {
		ApplyOpenAIOAuthOSProfiles(target, target.OpenAIOAuthOSProfiles)
	}
	target.Extra = StripRetiredCodexStateExtra(target.Extra)
	return nil
}

// AccountInstallationRegenerator is deliberately separate from AccountRepository
// so read-only gateway repositories need not implement admin writes.
type AccountInstallationRegenerator interface {
	RegenerateOpenAIInstallationID(context.Context, int64, string) (string, error)
}

// WithAccountModelMappingWriteIntent marks explicit administrator model writes.
// Background credential refreshes must not use this request-scoped capability.
func WithAccountModelMappingWriteIntent(ctx context.Context, ids []int64) context.Context {
	scope, _ := ctx.Value(accountConfigurationIntentKey{}).(accountConfigurationIntentScope)
	scope.ids = maps.Clone(scope.ids)
	if scope.ids == nil {
		scope.ids = make(map[int64]struct{}, len(ids))
	}
	scope.intent.ModelMapping = true
	for _, id := range ids {
		scope.ids[id] = struct{}{}
	}
	return context.WithValue(ctx, accountConfigurationIntentKey{}, scope)
}
