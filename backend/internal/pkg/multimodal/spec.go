package multimodal

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func resolutionRank(label string) float64 {
	v := strings.ToLower(label)
	if strings.HasSuffix(v, "k") {
		n, _ := strconv.ParseFloat(strings.TrimSuffix(v, "k"), 64)
		if n > 0 && n <= 128 {
			return n * 1024
		}
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSuffix(v, "p"))
	if n < 1 || n > 131072 {
		return 0
	}
	return float64(n)
}

func first(r gjson.Result, keys ...string) gjson.Result {
	for _, k := range keys {
		v := r.Get(k)
		if v.Exists() && v.Type != gjson.Null {
			return v
		}
	}
	return gjson.Result{}
}

func sizePixels(value string) (int64, string) {
	left, right, ok := strings.Cut(strings.ToLower(value), "x")
	if ok {
		w, _ := strconv.ParseInt(left, 10, 32)
		h, _ := strconv.ParseInt(right, 10, 32)
		if w > 0 && h > 0 {
			return w * h, strconv.FormatInt(max(w, h), 10) + "p"
		}
		return 0, ""
	}
	return 0, value
}

func defaultValue(schema []byte, prop string) string {
	attr := gjson.GetBytes(schema, "properties."+prop)
	if def := attr.Get("default"); def.Exists() {
		return def.String()
	}
	if values := attr.Get("enum").Array(); len(values) > 0 {
		return values[0].String()
	}
	return ""
}

// Prepare translates the public aliases once and pins every default that
// affects the selected tariff. Provider defaults can change after a refresh.
func (m Model) Prepare(op string, raw []byte) ([]byte, Spec, error) {
	schema, ok := m.Schemas[op]
	if !ok || m.Kind != operations[op] || !gjson.ValidBytes(raw) || !gjson.ParseBytes(raw).IsObject() {
		return nil, Spec{}, ErrSpec
	}
	body, err := sjson.SetBytes(raw, "model", m.ID)
	if err != nil {
		return nil, Spec{}, ErrSpec
	}
	switch m.Kind {
	case Video:
		if s := gjson.GetBytes(body, "seconds"); s.Exists() {
			if gjson.GetBytes(body, "duration").Exists() {
				return nil, Spec{}, ErrSpec
			}
			n, e := strconv.ParseInt(s.String(), 10, 32)
			if e != nil {
				return nil, Spec{}, ErrSpec
			}
			body, _ = sjson.DeleteBytes(body, "seconds")
			body, _ = sjson.SetBytes(body, "duration", n)
		}
		if !gjson.GetBytes(body, "resolution").Exists() {
			if v := defaultValue(schema, "resolution"); v != "" {
				body, _ = sjson.SetBytes(body, "resolution", v)
			}
		}
		if !gjson.GetBytes(body, "duration").Exists() {
			if v := defaultValue(schema, "duration"); v != "" {
				body, _ = sjson.SetRawBytes(body, "duration", []byte(v))
			}
		}
	case Image:
		body, _ = sjson.DeleteBytes(body, "response_format")
		if !first(gjson.ParseBytes(body), "size", "output.resolution").Exists() {
			if v := defaultValue(schema, "size"); v != "" {
				body, _ = sjson.SetBytes(body, "size", v)
			}
		}
		if !gjson.GetBytes(body, "quality").Exists() {
			if v := defaultValue(schema, "quality"); v != "" {
				body, _ = sjson.SetBytes(body, "quality", v)
			}
		}
	case Speech:
		if input := gjson.GetBytes(body, "input"); input.Type == gjson.String {
			if gjson.GetBytes(body, "parameters.text").Exists() {
				return nil, Spec{}, ErrSpec
			}
			body, _ = sjson.DeleteBytes(body, "input")
			body, _ = sjson.SetBytes(body, "parameters.text", input.String())
		}
	}
	var validator jsonschema.Schema
	if json.Unmarshal(schema, &validator) != nil {
		return nil, Spec{}, ErrSpec
	}
	resolved, err := validator.Resolve(nil)
	if err != nil {
		return nil, Spec{}, ErrSpec
	}

	if err = resolved.Validate(gjson.ParseBytes(body).Value()); err != nil {
		return nil, Spec{}, ErrSpec
	}
	spec := specification(gjson.ParseBytes(body))
	if spec.Count <= 0 || spec.Count > 1000 || spec.Seconds < -1 || spec.Seconds > 86400 {
		return nil, Spec{}, ErrSpec
	}
	if m.Kind == Image && gjson.GetBytes(body, "size").Exists() && gjson.GetBytes(body, "output.resolution").Exists() {
		return nil, Spec{}, ErrSpec
	}
	return body, spec, nil
}

func specification(root gjson.Result) Spec {
	s := Spec{Count: 1, Mode: "default", Quality: root.Get("quality").String(), Seconds: first(root, "duration", "parameters.duration_seconds", "duration_seconds").Float(),
		Reference:  len(root.Get("videos").Array()) > 0 || root.Get("reference_video_asset_id").String() != "",
		Characters: int64(utf8.RuneCountInString(root.Get("parameters.text").String()))}
	if n := root.Get("n"); n.Exists() {
		s.Count = n.Int()
	}
	if ms := root.Get("parameters.music_length_ms"); ms.Exists() {
		s.Seconds = ms.Float() / 1000
	}
	for _, mode := range []string{"reference_video", "dubbing_video", "separate_audio"} {
		if root.Get(mode+"_asset_id").String() != "" {
			s.Mode = mode
		}
	}
	s.Pixels, s.Resolution = sizePixels(first(root, "output.resolution", "resolution", "size").String())
	return s
}

// ReserveQuote uses a declared upper bound for automatic lengths and variable
// image dimensions. Never copy this bound back into the settlement spec.
func (o Offer) ReserveQuote(s Spec, schema json.RawMessage) (Quote, error) {
	if (o.Unit == Second || o.Unit == Minute) && s.Seconds <= 0 {
		attr := gjson.GetBytes(schema, "properties.duration")
		s.Seconds = attr.Get("maximum").Float()
		for _, v := range attr.Get("enum").Array() {
			s.Seconds = max(s.Seconds, v.Float())
		}
		if s.Seconds <= 0 {
			s.Seconds = gjson.GetBytes(schema, "properties.parameters.properties.music_length_ms.maximum").Float() / 1000
		}
	}
	if o.pixelPrices() && s.Pixels == 0 {
		var highest Quote
		for _, p := range o.Prices {
			if p.Rate == nil || o.Status != "ready" {
				return Quote{}, ErrPrice
			}
			if highest.Rate == nil || *p.Rate > *highest.Rate {
				qty := float64(s.Count)
				highest = Quote{Price: p, Unit: o.Unit, Version: o.Version, Quantity: qty, Amount: *p.Rate * qty}
			}
		}
		return highest, nil
	}
	q, err := o.Quote(Meter{Spec: s})
	if err != ErrMeter || o.ReserveUnits <= 0 {
		return q, err
	}
	p := o.rateFor(s)
	if p.Rate == nil || !ValidPrice(*p.Rate*o.ReserveUnits) {
		return Quote{}, ErrPrice
	}
	return Quote{Price: p, Version: o.Version, Unit: o.Unit, Quantity: o.ReserveUnits, Amount: *p.Rate * o.ReserveUnits}, nil
}

func TaskEnvelope(body []byte) gjson.Result {
	root := gjson.ParseBytes(body)
	if data := root.Get("data"); data.IsObject() {
		root = data
	}
	if task := root.Get("task"); task.IsObject() && task.Get("status").Exists() {
		return task
	}
	return root
}

// Metered never treats an estimate as observed usage. Fixed units can use
// submitted values. Variable-duration and token/credit jobs require a receipt.
func Metered(unit string, s Spec, body []byte, estimate bool) Meter {
	root := TaskEnvelope(body)
	result := root.Get("result")
	if !result.IsObject() {
		result = root
	}
	usage := first(root, "usage", "result.usage", "billing.usage", "metering", "billing")
	cost := first(root, "cost_usd", "billing.cost_usd", "usage.cost_usd", "result.cost_usd")
	if estimate {
		usage = first(root, "estimate.usage", "estimate", "usage", "result.usage", "billing.usage", "metering", "billing")
		if !usage.Exists() {
			usage = root
		}
		if !cost.Exists() {
			cost = first(root, "estimated_cost_usd", "estimate.cost_usd")
		}
	}
	m := Meter{Spec: s}
	if cost.Type == gjson.Number && ValidPrice(cost.Float()) {
		m.Cost = new(cost.Float())
	}
	m.Tokens = first(usage, "video_tokens", "completion_tokens", "total_tokens", "output_tokens", "tokens").Int()
	if estimate && m.Tokens == 0 {
		m.Tokens = usage.Get("estimated_tokens").Int()
	}
	m.Credits = first(usage, "provider_credits", "credits", "credit_count").Float()
	var billed float64
	if !estimate && root.Get("billed_unit").String() == unit {
		quantity := root.Get("billed_quantity")
		if quantity.Type == gjson.Number && ValidPrice(quantity.Float()) {
			billed = quantity.Float()
		}
	}
	if unit == Credit && m.Credits <= 0 {
		m.Credits = billed
	}
	if unit == Tokens && m.Tokens <= 0 {
		m.Tokens = int64(math.Round(billed * 1e6))
	}
	if unit == Characters && billed > 0 {
		m.Characters = int64(math.Round(billed * 1000))
	}
	if n := first(usage, "characters", "character_count").Int(); n > 0 {
		m.Characters = n
	}
	if unit == PerImage {
		count := first(usage, "image_count", "images", "count").Int()
		if count <= 0 && billed == math.Trunc(billed) {
			count = int64(billed)
		}
		results := first(result, "images", "data", "assets", "asset_ids", "outputs", "files")
		if !results.IsArray() {
			results = root.Get("assets")
		}
		if count <= 0 && results.IsArray() {
			count = int64(len(results.Array()))
		}
		if count <= 0 && first(result, "image_asset_id", "output_asset_id", "asset_id", "image.asset_id").String() != "" {
			count = 1
		}
		if count > 0 || !estimate {
			m.Count = count
		}
	}
	// A rendered WxH is a pixel measurement, not a named tariff: a
	// 1920x1080 video is still 1080p and a landscape 2K image is still 2K.
	if resolution := first(result, "resolution", "size", "images.0.size").String(); resolution != "" {
		switch {
		case strings.Contains(strings.ToLower(resolution), "x"):
			if pixels, _ := sizePixels(resolution); pixels > 0 {
				m.Pixels = pixels
			}
		case resolutionRank(resolution) > 0:
			m.Resolution = resolution
		}
	}
	w := first(result, "width", "images.0.width", "assets.0.width").Int()
	h := first(result, "height", "images.0.height", "assets.0.height").Int()
	if w <= 0 || h <= 0 {
		w, h = root.Get("assets.0.width").Int(), root.Get("assets.0.height").Int()
	}
	if w > 0 && h > 0 && w <= 131072 && h <= 131072 {
		m.Pixels = w * h
	}
	if v := first(usage, "pixels", "pixel_count").Int(); v > 0 {
		m.Pixels = v
	}
	if v := result.Get("quality").String(); v != "" {
		m.Quality = v
	}
	seconds := first(usage, "duration_seconds", "seconds", "duration", "audio_seconds", "billable_seconds").Float()
	if seconds <= 0 {
		seconds = first(result, "duration_seconds", "duration", "seconds", "assets.0.duration_seconds").Float()
	}
	if seconds <= 0 {
		seconds = first(root, "duration_seconds", "duration", "seconds", "assets.0.duration_seconds").Float()
	}
	if seconds <= 0 {
		seconds = math.Max(result.Get("duration_ms").Float(), usage.Get("duration_ms").Float()) / 1000
	}
	if seconds <= 0 {
		seconds = usage.Get("audio_minutes").Float() * 60
	}
	if seconds <= 0 && unit == Minute {
		seconds = billed * 60
	}
	if seconds <= 0 && unit == Second {
		seconds = billed
	}
	if seconds > 0 {
		m.Seconds = seconds
	}
	if !estimate && seconds <= 0 && (unit == Minute || unit == Second) {
		m.Seconds = 0
	}
	return m
}
