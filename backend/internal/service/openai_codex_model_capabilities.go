package service

import (
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	codexModelCapabilityCacheMaxEntries = 512
	codexModelCapabilityCacheTTL        = 5 * time.Minute
)

// Model visibility belongs to an authorization, while conversation roots remain
// stable across reauthorization. Never use the root namespace as this cache key
// for an account that has selected an OS credential slot.
func openAICodexModelCapabilitiesNamespace(account *Account) string {
	if account == nil || account.OpenAIOAuthCredentialOS == "" {
		return openAIOutboundSessionIdentityNamespace(account)
	}
	base := "account:" + strconv.FormatInt(account.OpenAIOAuthCredentialOwnerID, 10)
	return codexModelAuthorizationNamespace(base, account.OpenAIOAuthCredentialOS, account.OpenAIOAuthAuthorizationGeneration)
}

func openAICodexModelCapabilitiesPlanNamespace(plan OpenAIOAuthIdentityPlan) string {
	if plan.CredentialOS == "" && plan.AuthorizationGeneration == "" {
		return plan.CredentialOwnerNamespace
	}
	base := "account:" + strconv.FormatInt(plan.OSOwnerID, 10)
	return codexModelAuthorizationNamespace(base, plan.CredentialOS, plan.AuthorizationGeneration)
}

func codexModelAuthorizationNamespace(base, os, generation string) string {
	if os == "" || generation == "" {
		return ""
	}
	return base + "/os/" + os + "/authorization/" + generation
}

// CodexModelCapabilities is the stable subset of the models manifest that
// changes Codex requests. Optional capability flags distinguish an omitted
// declaration from an explicit rejection, even on a known model.
type CodexModelCapabilities struct {
	UseResponsesLite                  bool
	SupportsReasoningEffortUpdates    *bool
	SupportsReasoningSummaryParameter *bool
	SupportsImageDetailOriginal       *bool
	NodeREPLAutoReviewRequired        bool
	NodeREPLDisabled                  bool
	Known                             bool
	AccessProgramsKnown               bool
	DaybreakBlue                      bool
	DaybreakRed                       bool
}

type codexModelCapabilityEntry struct {
	capabilities CodexModelCapabilities
	expiresAt    time.Time
	order        uint64
}

type codexModelCapabilityCache struct {
	mu        sync.Mutex
	entries   map[string]codexModelCapabilityEntry
	nextOrder uint64
	// Keep a bounded watermark even for empty manifests so an older cached
	// response cannot resurrect a removed model or grant.
	observations map[string]time.Time
}

func codexModelCapabilityKey(namespace, model string) string {
	return strings.TrimSpace(namespace) + "\x00" + strings.ToLower(strings.TrimSpace(model))
}

func (c *codexModelCapabilityCache) get(namespace, model string, now time.Time) CodexModelCapabilities {
	if c == nil || strings.TrimSpace(namespace) == "" || strings.TrimSpace(model) == "" {
		return CodexModelCapabilities{}
	}
	key := codexModelCapabilityKey(namespace, model)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return CodexModelCapabilities{}
	}
	if !now.Before(entry.expiresAt) {
		// Keep the last observed value dormant until the next manifest response.
		// A conditional models request can return 304 without a body; retaining the
		// entry lets that response refresh the observation without treating stale
		// capability data as authoritative in the meantime.
		return CodexModelCapabilities{}
	}
	return entry.capabilities
}

// refreshNamespace renews only capability values previously observed from a
// validated manifest. It deliberately cannot manufacture entries: a 304 has no
// response body from which to learn a model's capabilities.
func (c *codexModelCapabilityCache) refreshNamespace(namespace string, now time.Time) {
	if c == nil || strings.TrimSpace(namespace) == "" {
		return
	}
	prefix := strings.TrimSpace(namespace) + "\x00"
	c.mu.Lock()
	defer c.mu.Unlock()
	if observed, ok := c.observations[strings.TrimSpace(namespace)]; ok && !now.Before(observed) {
		c.observations[strings.TrimSpace(namespace)] = now
	}
	for key, entry := range c.entries {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		entry.expiresAt = now.Add(codexModelCapabilityCacheTTL)
		c.entries[key] = entry
	}
}

func effectiveCodexModelCapabilities(observed CodexModelCapabilities, explicitResponsesLite bool) CodexModelCapabilities {
	if observed.Known {
		return observed
	}
	observed.UseResponsesLite = explicitResponsesLite
	return observed
}

func (c *codexModelCapabilityCache) observeManifest(namespace string, body []byte, now time.Time) {
	if c == nil || strings.TrimSpace(namespace) == "" || len(body) == 0 {
		return
	}
	var envelope struct {
		Models []struct {
			Slug                              string          `json:"slug"`
			UseResponsesLite                  bool            `json:"use_responses_lite"`
			SupportsReasoningEffortUpdates    *bool           `json:"supports_reasoning_effort_updates"`
			SupportsReasoningSummaryParameter *bool           `json:"supports_reasoning_summary_parameter"`
			SupportsImageDetailOriginal       *bool           `json:"supports_image_detail_original"`
			NodeREPLAutoReviewRequired        bool            `json:"node_repl_auto_review_required"`
			NodeREPLDisabled                  bool            `json:"node_repl_disabled"`
			AvailableAccessPrograms           json.RawMessage `json:"available_access_programs"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Models == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]codexModelCapabilityEntry)
	}
	namespace = strings.TrimSpace(namespace)
	if c.observations == nil {
		c.observations = make(map[string]time.Time)
	}
	if observed, exists := c.observations[namespace]; exists && observed.After(now) {
		return
	}
	if _, exists := c.observations[namespace]; !exists && len(c.observations) >= codexModelCapabilityCacheMaxEntries {
		oldestNamespace := ""
		var oldest time.Time
		for candidate, observed := range c.observations {
			if oldestNamespace == "" || observed.Before(oldest) {
				oldestNamespace, oldest = candidate, observed
			}
		}
		delete(c.observations, oldestNamespace)
		for key := range c.entries {
			if strings.HasPrefix(key, oldestNamespace+"\x00") {
				delete(c.entries, key)
			}
		}
	}
	c.observations[namespace] = now
	// A successful manifest replaces this authorization's complete model set.
	// Models removed upstream must not retain access from an older observation.
	prefix := strings.TrimSpace(namespace) + "\x00"
	for key := range c.entries {
		if strings.HasPrefix(key, prefix) {
			delete(c.entries, key)
		}
	}
	for _, model := range envelope.Models {
		if strings.TrimSpace(model.Slug) == "" {
			continue
		}
		for len(c.entries) >= codexModelCapabilityCacheMaxEntries {
			oldestKey := ""
			var oldestOrder uint64
			for key, entry := range c.entries {
				if !now.Before(entry.expiresAt) {
					delete(c.entries, key)
					continue
				}
				if oldestKey == "" || entry.order < oldestOrder {
					oldestKey, oldestOrder = key, entry.order
				}
			}
			if len(c.entries) < codexModelCapabilityCacheMaxEntries || oldestKey == "" {
				break
			}
			delete(c.entries, oldestKey)
		}
		c.nextOrder++
		programsKnown, blue, red := parseOpenAIDaybreakAccessPrograms(model.AvailableAccessPrograms)
		c.entries[codexModelCapabilityKey(namespace, model.Slug)] = codexModelCapabilityEntry{
			capabilities: CodexModelCapabilities{
				UseResponsesLite:                  model.UseResponsesLite,
				SupportsReasoningEffortUpdates:    model.SupportsReasoningEffortUpdates,
				SupportsReasoningSummaryParameter: model.SupportsReasoningSummaryParameter,
				SupportsImageDetailOriginal:       model.SupportsImageDetailOriginal,
				NodeREPLAutoReviewRequired:        model.NodeREPLAutoReviewRequired,
				NodeREPLDisabled:                  model.NodeREPLDisabled,
				Known:                             true,
				AccessProgramsKnown:               programsKnown,
				DaybreakBlue:                      blue,
				DaybreakRed:                       red,
			},
			expiresAt: now.Add(codexModelCapabilityCacheTTL),
			order:     c.nextOrder,
		}
	}
}

func (s *OpenAIGatewayService) openAICodexModelCapabilities(namespace, model string) CodexModelCapabilities {
	if s == nil {
		return CodexModelCapabilities{}
	}
	return s.codexModelCapabilities.get(namespace, model, time.Now())
}
