//go:build unit

package multimodal

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func fixtures(t *testing.T) map[string]Model {
	t.Helper()
	catalog, err := os.ReadFile("testdata/media_catalog.json")
	require.NoError(t, err)
	prices, err := RateCatalog(catalog)
	require.NoError(t, err)
	models, err := MergeMedia(catalog, prices, Catalog{}, time.Unix(100, 0))
	require.NoError(t, err)
	return models
}

func TestCatalogMediaAliasesAndConflicts(t *testing.T) {
	raw, err := os.ReadFile("testdata/media_catalog.json")
	require.NoError(t, err)
	listed, err := RateCatalog(raw)
	require.NoError(t, err)
	auth := []map[string]string{{"id": "happywan", "kind": "image"}}
	for id, row := range listed {
		if row.Kind == "world" || row.Kind == "3d" {
			auth = append(auth, map[string]string{"model": id, "kind": row.Kind + "_generations"})
		}
	}
	require.GreaterOrEqual(t, len(auth), 3)
	body, err := json.Marshal(map[string][]map[string]string{"data": auth})
	require.NoError(t, err)
	models, err := MergeMedia(body, listed, Catalog{}, time.Now())
	require.NoError(t, err)
	require.Len(t, models, len(auth))
	require.True(t, models["happywan"].Pending)
	for _, row := range auth[1:] {
		m := models[row["model"]]
		require.Equal(t, "ready", m.Offer(PriceBook{}, PriceBook{}, "").Status)
	}
}

func TestTextRateCatalogJoinsOnlyAuthorizedModels(t *testing.T) {
	rates, err := TextRateCatalog([]byte(`{"data":[
		{"model":"alpha","apiWalletRate":{"multiplier":"0.95"},"pricing":{"currency":"USD","unit":"1m_tokens","input":2,"output":10,"cacheRead":0.2,"cacheWrite":3,
		 "longContext":{"inputTokensAbove":100000,"input":4,"cacheRead":0,"output":20}}},
		{"model":"private","pricing":{"currency":"USD","unit":"1m_tokens","input":0,"output":0}},
		{"model":"bad","pricing":{"currency":"EUR","unit":"1m_tokens","input":1,"output":1}}
	]}`))
	require.NoError(t, err)
	require.Len(t, rates, 2)
	auth := []byte(`{"data":[{"id":"alpha","metadata":{"cost":"high"},"context_length":1048000,
		"architecture":{"input_modalities":["text","image","video"],"output_modalities":["text"]}},
		{"id":"bad"},{"id":"movie","architecture":{"output_modalities":["video"]}}]}`)
	models, err := MergeText(auth, rates, Catalog{}, time.Now())
	require.NoError(t, err)
	require.Len(t, models, 2)
	require.Equal(t, int64(1048000), models["alpha"].ContextWindow)
	require.Equal(t, []string{"text", "image", "video"}, models["alpha"].Modalities)
	require.Equal(t, "unpriced", models["bad"].Offer(PriceBook{}, PriceBook{}, "").Status)
	offer := models["alpha"].Offer(PriceBook{}, PriceBook{}, "")
	normal := offer.TextRatesForContext(100000, false)
	long := offer.TextRatesForContext(100001, false)
	for i, value := range []float64{2, 10, .2, 3} {
		require.Equal(t, value, *normal[i].Rate)
		require.Equal(t, []float64{4, 20, 0, 3}[i], *long[i].Rate)
	}
	stale, err := MergeText(auth, nil, Catalog{Models: models}, time.Now())
	require.NoError(t, err)
	require.Equal(t, "stale", stale["alpha"].Offer(PriceBook{}, PriceBook{}, "").Price("long_context.output").Source)
}

func TestCatalogTariffs(t *testing.T) {
	models := fixtures(t)
	require.Len(t, models, 30)
	kinds := map[string]bool{}
	for _, m := range models {
		kinds[m.Kind] = true
		require.False(t, m.Pending, m.ID)
		offer := m.Offer(PriceBook{}, PriceBook{}, "v1")
		require.Equal(t, "ready", offer.Status, m.ID)
		for _, tier := range offer.Prices {
			require.NotNil(t, tier.Rate, m.ID)
		}
	}
	require.Len(t, kinds, 8)
	for _, tc := range []struct {
		model  string
		meter  Meter
		amount float64
	}{
		{"nano-banana-3", Meter{Spec: Spec{Resolution: "8K", Count: 2}}, .6804},
		{"seedream-5.5", Meter{Spec: Spec{Pixels: 2610000, Count: 1}}, .02},
		{"seedream-5.5", Meter{Spec: Spec{Pixels: 2610001, Count: 1}}, .035},
		{"seedream-5.5", Meter{Spec: Spec{Pixels: 4624221, Count: 1}}, .079},
		{"happywan", Meter{Spec: Spec{Seconds: 2, Resolution: "720p"}}, .082513 * 5},
		{"magi-2", Meter{Spec: Spec{Seconds: 12, Resolution: "1080p"}}, .08 * 12},
		{"doubao-seedance-2-5-260628", Meter{Spec: Spec{Resolution: "1080p", Reference: true}, Tokens: 500000}, 3.5},
		{"doubao-seedance-2-6-261215", Meter{Spec: Spec{Resolution: "4K"}, Tokens: 100000}, .52},
		{"gpt-image-2", Meter{Spec: Spec{Quality: "high", Count: 3}}, .633},
		{"elevenlabs-v3", Meter{Spec: Spec{Characters: 500}}, .04},
		{"elevenlabs-music-v2", Meter{Spec: Spec{Seconds: 30}}, .075},
		{"elevenlabs-sound-v3", Meter{Credits: 100}, .0165},
		{"seed-audio-1.5", Meter{Spec: Spec{Mode: "dubbing_video", Seconds: 120}}, 1.2},
		{"hy-3d-3.6", Meter{}, .8}, {"worldlabs-atlas", Meter{}, 1},
	} {
		q, err := models[tc.model].Offer(PriceBook{}, PriceBook{}, "v1").Quote(tc.meter)
		require.NoError(t, err, tc.model)
		require.InDelta(t, tc.amount, q.Amount, 1e-10, tc.model)
	}
}

func TestCatalogSubmissionMatrix(t *testing.T) {
	for _, model := range fixtures(t) {
		for op, schema := range model.Schemas {
			t.Run(model.ID+"/"+op, func(t *testing.T) {
				request := `{"prompt":"sample"}`
				switch op {
				case "images/edits":
					request = `{"prompt":"edit","images":["asset_123"]}`
				case "audio/speech":
					voice := defaultValue(schema, "voice")
					request = `{"input":"文字","voice":"` + voice + `"}`
				case "audio/music":
					request = `{"parameters":{"prompt":"jazz","music_length_ms":30000}}`
				case "audio/sound-effects":
					request = `{"parameters":{"text":"thunder"}}`
				case "3d/tasks":
					request = `{"operation":"text_to_model","prompt":"teapot"}`
				case "worlds/tasks":
					request = `{"operation":"atlasGenerate","prompt":"forest"}`
				}
				out, spec, err := model.Prepare(op, []byte(request))
				require.NoError(t, err)
				require.Equal(t, model.ID, gjson.GetBytes(out, "model").String())
				receipt := []byte(`{"usage":{"image_count":1,"duration_seconds":12,"provider_credits":100,"video_tokens":8000,"pixels":2097152}}`)
				quote, err := model.Offer(PriceBook{}, PriceBook{}, "v1").Quote(Metered(model.Unit, spec, receipt))
				require.NoError(t, err)
				require.Positive(t, quote.Amount)
			})
		}
	}
}

func TestMediaReceiptsAndUploadLimits(t *testing.T) {
	m := Model{MaxFileBytes: 10, MimeTypes: []string{"image/png"}, UploadLimits: map[string]UploadLimit{
		"video": {MaxBytes: 100, MimeTypes: []string{"video/mp4"}},
	}}
	require.True(t, m.AllowsFile("video/mp4", 100))
	require.False(t, m.AllowsFile("video/mp4", 101))
	require.False(t, m.AllowsFile("video/webm", 1))
	require.True(t, m.AllowsFile("image/png", 10))
	require.False(t, m.AllowsFile("image/png", 11))
	require.False(t, m.AllowsFile("text/html", 1))
	r := []byte(`{"data":{"task":{"status":"succeeded","billed_unit":"per_provider_credit","billed_quantity":18,"audio_asset_id":"a1"}}}`)
	require.Equal(t, 18.0, Metered(Credit, Spec{}, r).Credits)
	require.Equal(t, 0.0, Metered(Minute, Spec{}, r).Seconds)
	r = []byte(`{"billed_unit":"per_audio_minute","billed_quantity":1.5}`)
	require.Equal(t, 90.0, Metered(Minute, Spec{}, r).Seconds)
	require.Zero(t, Metered(Second, Spec{Seconds: 45}, r).Seconds)
	r = []byte(`{"billed_unit":"1m_tokens","billed_quantity":0.030004}`)
	require.EqualValues(t, 30004, Metered(Tokens, Spec{}, r).Tokens)
	r = []byte(`{"assets":[{"duration_seconds":9.5}],"result":{"format":"mp3"}}`)
	require.Equal(t, 9.5, Metered(Minute, Spec{}, r).Seconds)
	r = []byte(`{"status":"succeeded","asset_ids":["a","b"],"width":1200,"height":1500}`)
	measured := Metered(PerImage, Spec{Count: 3}, r)
	require.EqualValues(t, 2, measured.Count)
	require.EqualValues(t, 1800000, measured.Pixels)
}

func TestPriceAdmissionDoesNotEstimateUsage(t *testing.T) {
	m := Model{ID: "video-token", Kind: Video, Unit: Tokens, Tiers: []Tier{{Key: "720p / false", Price: new(8.0)}}}
	offer := m.Offer(PriceBook{}, PriceBook{}, "v")
	require.NoError(t, offer.CheckPrice(Spec{Resolution: "720p"}))
	require.ErrorIs(t, offer.CheckPrice(Spec{Resolution: "1080p"}), ErrPrice)
	_, err := offer.Quote(Meter{Spec: Spec{Resolution: "720p"}})
	require.ErrorIs(t, err, ErrMeter)
	models := fixtures(t)
	wan := models["happywan"].Offer(PriceBook{}, PriceBook{}, "v")
	s := Spec{Seconds: -1, Resolution: "1080p"}
	require.NoError(t, wan.CheckPrice(s))
	measured := Metered(Second, s, []byte(`{"result":{"size":"1920x1080","duration":7}}`))
	q, err := wan.Quote(measured)
	require.NoError(t, err)
	require.Equal(t, 7.0, q.Quantity)
	require.Equal(t, "1080p", q.Key)
	estimated := []byte(`{"estimate":{"duration":45,"estimated_tokens":12000,"cost_usd":0.08,"credits":19}}`)
	require.Equal(t, Meter{Spec: Spec{Resolution: "1080p"}}, Metered(Tokens, s, estimated))
	_, err = wan.Quote(Metered(Second, s, estimated))
	require.ErrorIs(t, err, ErrMeter)

	seed := models["seedream-5.5"].Offer(PriceBook{}, PriceBook{}, "v")
	img := specification(gjson.Parse(`{"size":"2K","n":2}`))
	require.NoError(t, seed.CheckPrice(img))
	_, err = seed.Quote(Metered(PerImage, img, nil))
	require.ErrorIs(t, err, ErrMeter)
	q, err = seed.Quote(Metered(PerImage, img, []byte(`{"result":{"images":[{"width":1280,"height":2048}]}}`)))
	require.NoError(t, err)
	require.Equal(t, .035, q.Amount)
	require.EqualValues(t, 1, Metered(PerImage, img, []byte(`{"result":{"asset_id":"only-one"}}`)).Count)
	require.EqualValues(t, 0, Metered(PerImage, img, []byte(`{"status":"succeeded"}`)).Count)
	require.EqualValues(t, 2, Metered(PerImage, img, []byte(`{"usage":{"image_count":2},"result":{"images":[{}, {}, {}]}}`)).Count)
}

func TestAuthorizationAndPrices(t *testing.T) {
	old := Catalog{Models: fixtures(t)}
	models, err := MergeMedia([]byte(`{"data":[{"id":"nano-banana-3"},{"id":"happywan","available":false}]}`), nil, old, time.Now())
	require.NoError(t, err)
	require.Len(t, models, 1)
	m := models["nano-banana-3"]
	require.True(t, m.Tiers[0].Stale)
	require.False(t, old.Models[m.ID].Tiers[0].Stale)
	group := PriceBook{Rules: map[string]Rule{m.ID: {Prices: map[string]float64{"1K": 0}}}}
	channel := PriceBook{Rules: map[string]Rule{m.ID: {Prices: map[string]float64{"1K": .35, "2K": .60}}}}
	o := m.Offer(group, channel, "v1")
	require.Zero(t, *o.Price("1K").Rate)
	require.Equal(t, "channel", o.Price("2K").Source)
	require.Equal(t, "stale", o.Price("4K").Source)
	delete(group.Rules, m.ID)
	require.Equal(t, .35, *m.Offer(group, channel, "v2").Price("1K").Rate)
	require.Zero(t, *o.Price("1K").Rate)
	_, err = o.Quote(Meter{Spec: Spec{Resolution: "16K", Count: 1}})
	require.ErrorIs(t, err, ErrPrice)
	next, err := MergeMedia([]byte(`[{"model":"next","kind":"unrecognized"}]`), nil, Catalog{}, time.Now())
	require.NoError(t, err)
	require.True(t, next["next"].Pending)
}

func TestCatalogEndpointFallback(t *testing.T) {
	public, err := RateCatalog([]byte(`[{"model":"draw","kind":"image","input_schema":{"properties":{"prompt":{}}},"endpoints":[
		{"path":"/api/v1/media/images/generations","method":"POST"},
		{"path":"/api/v1/media/images/edits","method":"POST","input_schema":{"properties":{"images":{"type":"array"}}}}
	]}]`))
	require.NoError(t, err)
	rows, err := MergeMedia([]byte(`[{"id":"draw","endpoints":[{"method":"POST","path":"/api/v1/media/images/edits"}]}]`), public, Catalog{}, time.Now())
	require.NoError(t, err)
	require.Equal(t, []string{"images/edits"}, rows["draw"].Protocols)
	require.True(t, gjson.GetBytes(rows["draw"].Schemas["images/edits"], "properties.images").Exists())
	text, err := MergeText([]byte(`[{"id":"vector-1","mode":"embedding"}]`), nil, Catalog{}, time.Now())
	require.NoError(t, err)
	require.True(t, text["vector-1"].Pending)
}

func TestTextRate(t *testing.T) {
	models, err := MergeText([]byte(`{"data":[{"id":"test","pricing":{"unit":"1m_tokens","output":20,"input":5,"cache_read":1,"peak":{"input":7},"long_context":{"threshold":100,"input":8}}},{"id":"missing"},{"id":"new","supported_endpoints":["/custom"]}]}`), nil, Catalog{}, time.Now())
	require.NoError(t, err)
	o := models["test"].Offer(PriceBook{}, PriceBook{}, "v1")
	cost, err := o.TextCost(TokensUsed{Input: 100, Output: 2}, true)
	require.NoError(t, err)
	require.InDelta(t, .00074, cost.Total(), 1e-10)
	cost, err = o.TextCost(TokensUsed{Input: 100, Output: 2, Read: 10}, true)
	require.NoError(t, err)
	require.InDelta(t, .00085, cost.Total(), 1e-10)
	require.Equal(t, "unpriced", models["missing"].Offer(PriceBook{}, PriceBook{}, "").Status)
	require.False(t, models["new"].Pending)
	require.Equal(t, []string{"responses", "chat_completions", "anthropic"}, models["new"].Protocols)
}
func TestSchemaEntitlementAndReceipt(t *testing.T) {
	now := time.Now()
	model := fixtures(t)["happywan"]
	plan := Plan{ExpiresAt: new(now.Add(time.Hour)), Models: map[string]Entitlement{model.ID: {Resolution: "720p", Seconds: 20}}}
	body, s, err := model.Prepare("videos/tasks", []byte(`{"seconds":"20","resolution":"720p","prompt":"test"}`))
	require.NoError(t, err)
	require.True(t, json.Valid(body))
	require.Equal(t, int64(20), gjson.GetBytes(body, "duration").Int())
	require.True(t, plan.Covers(model.ID, s, now))
	require.False(t, plan.Covers(model.ID, s, now.Add(time.Hour)))
	s.Seconds = 21
	require.False(t, plan.Covers(model.ID, s, now))
	_, _, err = model.Prepare("videos/tasks", []byte(`{"seconds":"48"}`))
	require.ErrorIs(t, err, ErrSpec)
	o := model.Offer(PriceBook{}, PriceBook{}, "")
	_, err = o.Quote(Metered(Second, s, []byte(`{}`)))
	require.ErrorIs(t, err, ErrMeter)
	q, err := o.Quote(Metered(Second, s, []byte(`{"result":{"duration":10}}`)))
	require.NoError(t, err)
	require.Equal(t, 10.0, q.Quantity)
}

func TestEcoInputsAndFixedSaleRates(t *testing.T) {
	models, err := MergeText([]byte(`{"data":[
		{"id":"deepseek-v4.1-flash-eco","input_modalities":["text"]},
		{"id":"deepseek-v4.1-flash-eco-1214","input_modalities":["text","image"]},
		{"id":"other","input_modalities":["text"]}
	]}`), nil, Catalog{}, time.Now())
	require.NoError(t, err)
	require.Equal(t, []string{"text"}, models["other"].Modalities)
	for _, id := range []string{"deepseek-v4.1-flash-eco", "deepseek-v4.1-flash-eco-1214"} {
		require.Equal(t, []string{"text", "image"}, models[id].Modalities)
		m := Model{ID: id, Kind: Text, Unit: Tokens, Modalities: []string{"text"},
			Tiers: []Tier{{Key: "input", Price: new(.3)}, {Key: "output", Price: new(1.2)}, {Key: "cache_read", Price: new(.006)}, {Key: "cache_write"},
				{Key: "peak.input", Price: new(.3)}, {Key: "off_peak.input", Price: new(.15)}}}
		require.Equal(t, []string{"text", "image"}, m.InputModalities())
		rules := PriceBook{Rules: map[string]Rule{id: {Prices: map[string]float64{"input": 12.24, "output": 48.96, "cache_read": .2448}}}}
		offer := m.Offer(PriceBook{}, rules, "test")
		for _, peak := range []bool{true, false} {
			cost, err := offer.TextCost(TokensUsed{Input: 1e6, Output: 1e6, Read: 1e6, Write: 1e6}, peak)
			require.NoError(t, err)
			require.InDelta(t, 6.12, cost.Input*.5, 1e-10)
			require.InDelta(t, 24.48, cost.Output*.5, 1e-10)
			require.InDelta(t, .1224, cost.Read*.5, 1e-10)
			require.Equal(t, cost.Input, cost.Write)
			require.NotNil(t, cost.Reference)
		}
	}
}

func TestCompletedMediaUsesOutputDimensions(t *testing.T) {
	img := Spec{Pixels: 9999999, Count: 5}
	offer := fixtures(t)["seedream-5.5"].Offer(PriceBook{}, PriceBook{}, "test")
	unknown := Metered(PerImage, img, []byte(`{"result":{"asset_ids":["one"]}}`))
	_, err := offer.Quote(unknown)
	require.ErrorIs(t, err, ErrMeter)
	m := Metered(PerImage, img, []byte(`{"result":{"images":[{"size":"1024x1024"},{"width":4096,"height":4096}]}}`))
	q, err := offer.Quote(m)
	require.NoError(t, err)
	require.Equal(t, "mixed", q.Key)
	require.Equal(t, 2.0, q.Quantity)
	require.InDelta(t, *offer.rateFor(Spec{Pixels: 1024 * 1024}).Rate+*offer.Price("above").Rate, q.Amount, 1e-10)
	video := Metered(Second, Spec{Resolution: "720p", Seconds: 30}, []byte(`{"result":{"width":1080,"height":1920,"duration":4.24}}`))
	require.Equal(t, "1080p", video.Resolution)
	require.Equal(t, 4.24, video.Seconds)
}
