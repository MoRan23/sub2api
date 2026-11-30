package service

import (
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const (
	OpenAIShortTermEnabledExtraKey  = "openai_short_term_enabled"
	OpenAIExpectedExpiresAtExtraKey = "openai_expected_expires_at"
)

func HasOpenAIShortTermSettings(extra map[string]any) bool {
	_, enabled := extra[OpenAIShortTermEnabledExtraKey]
	_, expiry := extra[OpenAIExpectedExpiresAtExtraKey]
	return enabled || expiry
}

func (a *Account) IsOpenAIShortTermEnabled() bool {
	return a != nil && a.Platform == PlatformOpenAI && a.Type == AccountTypeOAuth && !a.IsShadow() && a.getExtraBool(OpenAIShortTermEnabledExtraKey)
}

// ShortTermExpectedExpiry is an advisory lifecycle date, not a scheduling cutoff.
func (a *Account) ShortTermExpectedExpiry() *time.Time {
	if !a.IsOpenAIShortTermEnabled() {
		return nil
	}
	raw, _ := a.Extra[OpenAIExpectedExpiresAtExtraKey].(string)
	expiry, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil
	}
	return &expiry
}

func ValidateOpenAIShortTermSettings(account *Account, extra map[string]any) error {
	if !HasOpenAIShortTermSettings(extra) {
		return nil
	}
	if account == nil {
		return ErrAccountNotFound
	}
	if account.Platform != PlatformOpenAI || account.Type != AccountTypeOAuth || account.IsShadow() {
		return infraerrors.BadRequest("OPENAI_SHORT_TERM_UNSUPPORTED", "short-term settings require a non-shadow OpenAI OAuth account")
	}
	if value, exists := extra[OpenAIShortTermEnabledExtraKey]; exists {
		if _, ok := value.(bool); !ok {
			return infraerrors.BadRequest("OPENAI_SHORT_TERM_INVALID", "openai_short_term_enabled must be a boolean")
		}
	}
	value, exists := extra[OpenAIExpectedExpiresAtExtraKey]
	if !exists || value == nil {
		return nil
	}
	raw, ok := value.(string)
	if !ok {
		return infraerrors.BadRequest("OPENAI_SHORT_TERM_INVALID", "openai_expected_expires_at must be an RFC3339 timestamp or null")
	}
	expiry, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || expiry.Year() < 1 || expiry.Year() > 9999 {
		return infraerrors.BadRequest("OPENAI_SHORT_TERM_INVALID", "openai_expected_expires_at must be an RFC3339 timestamp or null")
	}
	extra[OpenAIExpectedExpiresAtExtraKey] = expiry.UTC().Format(time.RFC3339Nano)
	return nil
}

func preserveOpenAIShortTermSettings(current, target *Account, patch map[string]any) error {
	if err := ValidateOpenAIShortTermSettings(target, patch); err != nil {
		return err
	}
	for _, key := range []string{OpenAIShortTermEnabledExtraKey, OpenAIExpectedExpiresAtExtraKey} {
		delete(target.Extra, key)
		if target.Platform != PlatformOpenAI || target.Type != AccountTypeOAuth || target.IsShadow() {
			continue
		}
		if value, explicit := patch[key]; explicit {
			target.Extra[key] = value
			continue
		}
		if value, exists := current.Extra[key]; exists {
			target.Extra[key] = value
		}
	}
	return nil
}
