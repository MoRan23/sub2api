package service

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
)

type MediaPublicModel struct {
	ID             string                     `json:"id"`
	Object         string                     `json:"object"`
	OwnedBy        string                     `json:"owned_by"`
	Kind           string                     `json:"kind"`
	Endpoints      []string                   `json:"supported_endpoints"`
	ContextWindow  int64                      `json:"context_window,omitempty"`
	Modalities     []string                   `json:"input_modalities,omitempty"`
	Unit           string                     `json:"unit"`
	Prices         map[string]float64         `json:"prices"`
	MinimumSeconds float64                    `json:"minimum_seconds,omitempty"`
	LongContext    int64                      `json:"long_context,omitempty"`
	Parameters     map[string]json.RawMessage `json:"parameters,omitempty"`
	Limits         []mm.Entitlement           `json:"available_limits,omitempty"`
}

func (item *MediaPublicModel) addRates(offer mm.Offer, limit mm.Entitlement, first bool) {
	// Keep resolution and duration paired: 720p/45s plus 1080p/20s
	// cannot be combined into an offer of 1080p/45s.
	if limit == (mm.Entitlement{}) {
		item.Limits = nil
	}
	if limit != (mm.Entitlement{}) && (first || len(item.Limits) > 0) && !slices.Contains(item.Limits, limit) {
		item.Limits = append(item.Limits, limit)
	}
	for _, price := range offer.Prices {
		if price.Rate != nil && publicMediaValue(price.Key) && limit.AllowsTier(price.Key) {
			item.Prices[price.Key] = *price.Rate
		}
	}
}

func mediaEndpoint(op string) string {
	switch op {
	case APIProtocolChatCompletions:
		return "/v1/chat/completions"
	case APIProtocolAnthropic:
		return "/v1/messages"
	case "videos/tasks":
		return "/v1/videos"
	}
	return "/v1/" + op
}

// Publish constraints, never provider documentation, examples, external
// references, signed links, or account details.
func mediaSchema(src json.RawMessage) json.RawMessage {
	var schema map[string]json.RawMessage
	if json.Unmarshal(src, &schema) != nil {
		return nil
	}
	for key, v := range schema {
		switch key {
		case "properties":
			var properties map[string]json.RawMessage
			if json.Unmarshal(v, &properties) != nil {
				delete(schema, key)
				continue
			}
			delete(properties, "model")
			for name, attr := range properties {
				if !mm.ValidID(name) || !publicMediaValue(name) {
					delete(properties, name)
					continue
				}
				properties[name] = mediaSchema(attr)
			}
			schema[key], _ = json.Marshal(properties)
		case "allOf", "anyOf", "oneOf":
			var variants []json.RawMessage
			if json.Unmarshal(v, &variants) != nil {
				delete(schema, key)
				continue
			}
			for i, variant := range variants {
				variants[i] = mediaSchema(variant)
			}
			schema[key], _ = json.Marshal(variants)
		case "items", "not", "if", "then", "else":
			schema[key] = mediaSchema(v)
		case "additionalProperties":
			if string(v) != "true" && string(v) != "false" {
				schema[key] = mediaSchema(v)
			}
		case "minimum", "maximum", "type", "minLength", "maxLength", "minItems", "maxItems", "enum", "const", "default", "multipleOf", "required", "exclusiveMinimum", "exclusiveMaximum":
			if !publicMediaValue(string(v)) {
				delete(schema, key)
			}
		default:
			delete(schema, key)
		}
	}
	out, _ := json.Marshal(schema)
	return out
}

func publicMediaValue(s string) bool {
	lower := strings.ToLower(s)
	return !strings.Contains(lower, "open-design") && !strings.Contains(lower, "opendesign") && !strings.Contains(lower, "://")
}

func (s *MultimodalService) PublicModels(ctx context.Context, group *Group) ([]MediaPublicModel, error) {
	g, err := s.group(ctx, "group", group.ID, true)
	if err != nil {
		return nil, err
	}
	models := make(map[string]MediaPublicModel)
	restrictTarget := s.gateway.needsUpstreamChannelRestrictionCheck(ctx, &group.ID)
	now := time.Now()
	for _, c := range g.accounts {
		a := c.account
		names := make(map[string]struct{})
		for id := range c.catalog.Models {
			names[id] = struct{}{}
		}
		for k := range a.GetModelMapping() {
			if mm.ValidID(k) {
				names[k] = struct{}{}
			}
		}
		for name := range names {
			if !publicMediaValue(name) || !a.IsModelSupported(name) || group.ModelAllowlistEnabled() && !group.ModelAllowlist.Allows(name) {
				continue
			}
			if s.gateway.checkChannelPricingRestriction(ctx, &group.ID, name) {
				continue
			}
			mapped := name
			if s.gateway.channelService != nil {
				mapped = s.gateway.channelService.ResolveChannelMapping(ctx, group.ID, name).MappedModel
			}
			if !a.IsModelSupported(mapped) {
				continue
			}
			id := a.GetMappedModel(mapped)
			if restrictTarget && s.gateway.IsModelRestricted(ctx, group.ID, id) {
				continue
			}
			m, exists := c.catalog.Models[id]
			if !exists || m.Pending || !c.plan.Includes(id, now) && !c.plan.AllowPaid {
				continue
			}
			if m.Kind == mm.Text && !c.plan.AllowPaid && !c.plan.Covers(id, mm.Spec{}, now) {
				continue
			}
			offer := g.offer(g.saleModel(mapped))
			if offer.Status != "ready" || !g.enabled(id) || offer.Kind != m.Kind || offer.Unit != m.Unit {
				continue
			}
			var limit mm.Entitlement
			if !c.plan.AllowPaid {
				limit = c.plan.Models[id]
			}
			if item, ok := models[name]; ok {
				if item.Kind == m.Kind && item.Unit == offer.Unit {
					item.addRates(offer, limit, false)
					models[name] = item
				}
				continue
			}
			item := MediaPublicModel{ID: name, Object: "model", OwnedBy: PlatformMultimodal, Kind: m.Kind, Unit: offer.Unit, Prices: map[string]float64{}, ContextWindow: m.ContextWindow, MinimumSeconds: offer.MinimumSeconds, LongContext: offer.LongContext, Parameters: map[string]json.RawMessage{}}
			for _, mode := range m.Modalities {
				if publicMediaValue(mode) {
					item.Modalities = append(item.Modalities, mode)
				}
			}
			protocols := m.Protocols
			if m.Kind == mm.Text {
				protocols = []string{APIProtocolResponses, APIProtocolChatCompletions, APIProtocolAnthropic}
			}
			for _, op := range protocols {
				endpoint := mediaEndpoint(op)
				item.Endpoints = append(item.Endpoints, endpoint)
				if schema := m.Schemas[op]; len(schema) > 0 {
					item.Parameters[endpoint] = mediaSchema(schema)
				}
			}
			item.addRates(offer, limit, true)
			models[name] = item
		}
	}
	out := make([]MediaPublicModel, 0, len(models))
	for _, id := range slices.Sorted(maps.Keys(models)) {
		if len(models[id].Prices) > 0 {
			out = append(out, models[id])
		}
	}
	return out, nil
}
