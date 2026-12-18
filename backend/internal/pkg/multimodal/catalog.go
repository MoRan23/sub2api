// Package multimodal describes the catalog and immutable price snapshots shared
// by the text gateway, the media worker and the administration API.
package multimodal

import (
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

const (
	Text       = "text"
	Image      = "image"
	Video      = "video"
	Speech     = "audio_speech"
	Music      = "audio_music"
	Effects    = "audio_sound_effects"
	Audio      = "audio_generations"
	ThreeD     = "3d"
	World      = "world"
	Tokens     = "1m_tokens"
	PerImage   = "per_image"
	Second     = "per_second"
	Characters = "per_1000_characters"
	Minute     = "per_audio_minute"
	Credit     = "per_provider_credit"
	TaskUnit   = "per_task"
)

var (
	ErrPrice   = errors.New("no applicable price for this model or specification")
	ErrSpec    = errors.New("invalid or unsupported model parameters")
	ErrMeter   = errors.New("usage not yet available")
	ErrCatalog = errors.New("invalid model catalog")
)

// Only known operations are routable. Never use a path supplied by a remote catalog.
var operations = map[string]string{
	"images/generations": Image, "images/edits": Image, "videos/tasks": Video,
	"audio/speech": Speech, "audio/music": Music, "audio/sound-effects": Effects,
	"audio/generations": Audio, "3d/tasks": ThreeD, "worlds/tasks": World,
}

func Kind(operation string) string { return operations[operation] }

func TaskPath(kind string) string {
	switch kind {
	case Video:
		return "videos/tasks"
	case Image:
		return "images/tasks"
	case Speech, Music, Effects, Audio:
		return "audio/tasks"
	case ThreeD:
		return "3d/tasks"
	case World:
		return "worlds/tasks"
	}
	return ""
}

type Catalog struct {
	Version  string           `json:"version"`
	SyncedAt time.Time        `json:"synced_at"`
	Models   map[string]Model `json:"models"`
}

type Model struct {
	ID             string                     `json:"id"`
	Kind           string                     `json:"kind"`
	Protocols      []string                   `json:"protocols"`
	Unit           string                     `json:"unit"`
	Tiers          []Tier                     `json:"tiers"`
	Schemas        map[string]json.RawMessage `json:"schemas,omitempty"`
	ContextWindow  int64                      `json:"context_window,omitempty"`
	Modalities     []string                   `json:"input_modalities,omitempty"`
	LongContext    int64                      `json:"long_context,omitempty"`
	MinimumSeconds float64                    `json:"minimum_seconds,omitempty"`
	MaxFileBytes   int64                      `json:"max_file_bytes,omitempty"`
	MimeTypes      []string                   `json:"mime_types,omitempty"`
	UploadLimits   map[string]UploadLimit     `json:"upload_limits,omitempty"`
	Pending        bool                       `json:"pending,omitempty"`
}

type Tier struct {
	Key       string    `json:"key"`
	Price     *float64  `json:"price"`
	Stale     bool      `json:"stale,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

func ValidPrice(value float64) bool {
	return !math.IsNaN(value) && value >= 0 && value <= 1e9
}

var modelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_./:@+-]{0,190}$`)

func ValidID(id string) bool {
	return modelID.MatchString(id) && !strings.Contains(id, "..") && !strings.Contains(id, "://")
}

type UploadLimit struct {
	MaxBytes  int64    `json:"max_file_bytes"`
	MimeTypes []string `json:"allowed_mime_types"`
}

func (m Model) AllowsFile(mime string, bytes int64) bool {
	modality, _, ok := strings.Cut(mime, "/")
	if !ok || !slices.Contains([]string{"audio", "image", "video", "model"}, modality) {
		return false
	}
	limit, specific := m.UploadLimits[modality]
	if !specific {
		limit = UploadLimit{m.MaxFileBytes, m.MimeTypes}
	}
	return (limit.MaxBytes <= 0 || bytes <= limit.MaxBytes) && (len(limit.MimeTypes) == 0 || slices.Contains(limit.MimeTypes, mime))
}

type RemoteModel struct {
	ID        string          `json:"id"`
	Model     string          `json:"model"`
	Kind      string          `json:"kind"`
	Schema    json.RawMessage `json:"input_schema"`
	Endpoints []struct {
		Method string          `json:"method"`
		Path   string          `json:"path"`
		Schema json.RawMessage `json:"input_schema"`
	} `json:"endpoints"`
	Limits struct {
		MaxBytes   int64                  `json:"max_file_bytes"`
		MimeTypes  []string               `json:"allowed_mime_types"`
		ByModality map[string]UploadLimit `json:"by_modality"`
	} `json:"limits"`
	Pricing struct {
		Unit    string   `json:"unit"`
		Display string   `json:"display"`
		Rate    *float64 `json:"rate_usd"`
		Minimum float64  `json:"minimum_billable_seconds"`
		Tiers   []struct {
			Label string   `json:"label"`
			Rate  *float64 `json:"rate_usd"`
		} `json:"tiers"`
	} `json:"pricing"`
}

func (rm RemoteModel) identifier() string {
	if rm.Model != "" {
		return rm.Model
	}
	return rm.ID
}

// A flat price is documented as one exact USD amount and its unit in the
// structured catalog. A range, currency mismatch or other prose is not a rate.
func (rm RemoteModel) flatRate() *float64 {
	if rm.Pricing.Rate != nil {
		return rm.Pricing.Rate
	}
	suffix := map[string]string{TaskUnit: "task", Second: "second", Minute: "minute", Credit: "credit", Characters: "1K characters", PerImage: "image"}[rm.Pricing.Unit]
	raw, ok := strings.CutSuffix(rm.Pricing.Display, " / "+suffix)
	if !ok || suffix == "" || !strings.HasPrefix(raw, "$") {
		return nil
	}
	n, err := strconv.ParseFloat(raw[1:], 64)
	if err != nil || !ValidPrice(n) {
		return nil
	}
	return &n
}

func (m *Model) addTier(key string, rate *float64, old Model, now time.Time) {
	t := Tier{Key: key, UpdatedAt: now}
	if rate != nil && ValidPrice(*rate) {
		t.Price = rate
	}
	if t.Price == nil && m.Unit == old.Unit && m.Kind == old.Kind {
		for _, prev := range old.Tiers {
			if prev.Key == key && prev.Price != nil {
				t = prev
				t.Stale = true
				break
			}
		}
	}
	m.Tiers = append(m.Tiers, t)
}

func (rm RemoteModel) toModel(old Model, now time.Time) Model {
	m := Model{ID: rm.identifier(), Kind: rm.Kind, Unit: rm.Pricing.Unit, MinimumSeconds: rm.Pricing.Minimum,
		Schemas: make(map[string]json.RawMessage), MaxFileBytes: rm.Limits.MaxBytes, MimeTypes: rm.Limits.MimeTypes, UploadLimits: rm.Limits.ByModality}
	for _, ep := range rm.Endpoints {
		op, ok := strings.CutPrefix(ep.Path, "/api/v1/media/")
		if !ok || ep.Method != "POST" || operations[op] != m.Kind || m.Kind == "" {
			continue
		}
		schema := ep.Schema
		if len(schema) == 0 {
			schema = rm.Schema
		}
		if !gjson.GetBytes(schema, "properties").IsObject() {
			continue
		}
		m.Protocols = append(m.Protocols, op)
		m.Schemas[op] = schema
	}
	if m.MinimumSeconds == 0 && (strings.HasPrefix(m.ID, "happywan") || strings.HasPrefix(m.ID, "wan3.0-video")) {
		m.MinimumSeconds = 5
	}
	switch m.Kind {
	case Image:
		m.Pending = m.Unit != PerImage
	case Video:
		m.Pending = m.Unit != Second && m.Unit != Tokens
	case Audio, Music, Effects, Speech:
		m.Pending = m.Unit != Minute && m.Unit != Characters && m.Unit != Credit
	case World, ThreeD:
		m.Pending = m.Unit != TaskUnit
	default:
		m.Pending = true
	}
	m.Pending = m.Pending || len(m.Protocols) == 0
	for _, t := range rm.Pricing.Tiers {
		if t.Label == "" || len(t.Label) > 90 {
			m.Pending = true
			continue
		}
		m.addTier(t.Label, t.Rate, old, now)
	}
	if len(rm.Pricing.Tiers) > 0 {
		return m
	}
	if m.Kind == Image {
		for _, size := range gjson.GetBytes(m.Schemas["images/generations"], "properties.size.enum").Array() {
			m.addTier(size.String(), rm.flatRate(), old, now)
		}
	}
	if len(m.Tiers) == 0 {
		m.addTier("default", rm.flatRate(), old, now)
	}
	return m
}

func entries(body []byte) ([]gjson.Result, error) {
	if !gjson.ValidBytes(body) {
		return nil, ErrCatalog
	}
	top := gjson.ParseBytes(body)
	if top.IsArray() {
		return top.Array(), nil
	}
	for _, key := range []string{"models", "data.models", "data"} {
		if list := top.Get(key); list.IsArray() {
			return list.Array(), nil
		}
	}
	return nil, ErrCatalog
}

func RateCatalog(data []byte) (map[string]RemoteModel, error) {
	rows, err := entries(data)
	if err != nil || len(rows) == 0 {
		return nil, ErrCatalog
	}
	results := make(map[string]RemoteModel, len(rows))
	for _, row := range rows {
		var model RemoteModel
		if json.Unmarshal([]byte(row.Raw), &model) != nil || !ValidID(model.identifier()) {
			return nil, ErrCatalog
		}
		results[model.identifier()] = model
	}
	return results, nil
}

// A missing price service must not add or retain revoked model entitlements.
func MergeMedia(auth []byte, listed map[string]RemoteModel, previous Catalog, now time.Time) (map[string]Model, error) {
	rows, err := entries(auth)
	if err != nil {
		return nil, err
	}
	models := make(map[string]Model, len(rows))
	for _, row := range rows {
		if row.Get("enabled").Raw == "false" || row.Get("available").Raw == "false" || row.Get("entitled").Raw == "false" {
			continue
		}
		var m RemoteModel
		if row.Type == gjson.String {
			m.ID = row.String()
		}
		if row.IsObject() {
			m.ID = row.Get("id").String()
			m.Model = row.Get("model").String()
			m.Kind = row.Get("kind").String()
			if row.Get("endpoints.0").IsObject() || !row.Get("endpoints").Exists() {
				if json.Unmarshal([]byte(row.Raw), &m) != nil {
					return nil, ErrCatalog
				}
			}
		}
		id := m.identifier()
		if !ValidID(id) {
			return nil, ErrCatalog
		}
		old := previous.Models[id]
		if public, ok := listed[id]; ok {
			if m.Kind == "" {
				m.Kind = public.Kind
			}
			if m.Kind != public.Kind {
				return nil, ErrCatalog
			}
			if len(m.Endpoints) == 0 {
				m.Endpoints = public.Endpoints
			}
			for i, endpoint := range m.Endpoints {
				if len(endpoint.Schema) != 0 {
					continue
				}
				for _, listedEndpoint := range public.Endpoints {
					if endpoint.Method == listedEndpoint.Method && endpoint.Path == listedEndpoint.Path {
						m.Endpoints[i].Schema = listedEndpoint.Schema
						break
					}
				}
			}
			if len(m.Schema) == 0 {
				m.Schema = public.Schema
			}
			if m.Limits.MaxBytes == 0 {
				m.Limits = public.Limits
			}
			m.Pricing = public.Pricing
		}
		if m.Pricing.Unit == "" && old.Kind != "" && (old.Kind == m.Kind || m.Kind == "") {
			old.Tiers = slices.Clone(old.Tiers)
			for i := range old.Tiers {
				old.Tiers[i].Stale = true
			}
			models[id] = old
			continue
		}
		models[id] = m.toModel(old, now)
	}
	return models, nil
}

var TokenFields = []string{"input", "output", "cache_read", "cache_write"}

func textPrice(row gjson.Result, name, unit string) *float64 {
	for _, suffix := range []string{"_usd_per_million", "_price_per_million", "_per_million"} {
		if p := row.Get(name + suffix); p.Type == gjson.Number && ValidPrice(p.Float()) {
			return new(p.Float())
		}
	}
	if own := row.Get("unit").String(); own != "" {
		unit = own
	}
	switch unit {
	case Tokens, "per_million_tokens", "usd_per_million_tokens":
		if p := row.Get(name); p.Type == gjson.Number && ValidPrice(p.Float()) {
			return new(p.Float())
		}
	}
	return nil
}

func MergeText(body []byte, previous Catalog, now time.Time) (map[string]Model, error) {
	rows, err := entries(body)
	if err != nil {
		return nil, err
	}
	models := make(map[string]Model, len(rows))
	for _, row := range rows {
		id := row.Get("id").String()
		if id == "" {
			id = row.Get("model").String()
		}
		if !ValidID(id) || row.Get("available").Raw == "false" || row.Get("enabled").Raw == "false" || row.Get("entitled").Raw == "false" {
			continue
		}
		m := Model{ID: id, Kind: Text, Unit: Tokens, ContextWindow: row.Get("context_window").Int()}
		endpoints := row.Get("supported_endpoints")
		for _, e := range endpoints.Array() {
			var protocol string
			switch strings.TrimPrefix(e.String(), "/v1/") {
			case "responses", "/responses":
				protocol = "responses"
			case "chat/completions", "/chat/completions", "chat_completions":
				protocol = "chat_completions"
			case "messages", "/messages", "anthropic":
				protocol = "anthropic"
			default:
				continue
			}
			if !slices.Contains(m.Protocols, protocol) {
				m.Protocols = append(m.Protocols, protocol)
			}
		}
		if !endpoints.Exists() {
			switch {
			case strings.HasPrefix(id, "claude-"):
				m.Protocols = []string{"anthropic"}
			case strings.HasPrefix(id, "gpt-"), strings.HasPrefix(id, "deepseek-"):
				m.Protocols = []string{"responses", "chat_completions"}
			default:
				m.Protocols = []string{"chat_completions"}
			}
		}
		m.Pending = len(m.Protocols) == 0
		for _, field := range []string{"kind", "type", "mode"} {
			switch strings.ToLower(row.Get(field).String()) {
			case "embedding", "embeddings", "rerank", "moderation", "image", "video", "audio", "3d", "world":
				m.Pending = true
			}
		}
		for _, v := range row.Get("input_modalities").Array() {
			if slices.Contains([]string{"text", "image", "audio", "video"}, v.String()) {
				m.Modalities = append(m.Modalities, v.String())
			}
		}
		prices := row.Get("pricing")
		old := previous.Models[id]
		m.LongContext = prices.Get("long_context.threshold").Int()
		if m.LongContext == 0 {
			m.LongContext = old.LongContext
		}
		for _, prefix := range []string{"", "long_context.", "peak.", "off_peak.", "peak.long_context.", "off_peak.long_context."} {
			p := prices
			if prefix != "" {
				p = prices.Get(strings.TrimSuffix(prefix, "."))
			}
			for _, key := range TokenFields {
				rate := textPrice(p, key, prices.Get("unit").String())
				if prefix != "" && rate == nil && !old.hasTier(prefix+key) {
					continue
				}
				m.addTier(prefix+key, rate, old, now)
			}
		}
		models[id] = m
	}
	return models, nil
}
func (m Model) hasTier(key string) bool {
	return slices.ContainsFunc(m.Tiers, func(t Tier) bool { return t.Key == key })
}
