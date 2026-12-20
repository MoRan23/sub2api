//go:build unit

package service

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func newMultimodalProbeTest(t *testing.T, a *Account, send func(*http.Request, int64) (int, string)) *AccountTestService {
	t.Helper()
	raw, err := os.ReadFile("../pkg/multimodal/testdata/media_catalog.json")
	require.NoError(t, err)
	prices, err := mm.RateCatalog(raw)
	require.NoError(t, err)
	models, err := mm.MergeMedia(raw, prices, mm.Catalog{}, time.Now())
	require.NoError(t, err)
	models["chat"] = mm.Model{ID: "chat", Kind: mm.Text, Protocols: []string{"responses", "chat_completions", "anthropic"}}
	state := MediaCatalogState{Revision: mediaRevision(a), Catalog: mm.Catalog{Version: "v1", Models: models}}
	g := &OpenAIGatewayService{accountRepo: mmAccounts{entries: []*Account{a}}, httpUpstream: mmTransport{send: send}}
	g.Multimodal = NewMultimodalService(g, &mmState{states: map[int64]MediaCatalogState{a.ID: state}})
	t.Cleanup(g.Multimodal.Stop)
	return &AccountTestService{accountRepo: g.accountRepo, openAIGatewayService: g}
}

func TestMultimodalProbeText(t *testing.T) {
	a := mmAccount(42, mm.Plan{AllowPaid: true})
	require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"alias":"chat"}}`), &a.Credentials))
	for _, tc := range []struct{ protocol, path, promptField, response string }{
		{"responses", "/v1/responses", "input", `{"model":"actual","output":[{"type":"message","content":[{"type":"output_text","text":"ok!"}]}]}`},
		{"chat_completions", "/v1/chat/completions", "messages.0.content", `{"model":"actual","choices":[{"message":{"content":"ok!"}}]}`},
		{"anthropic", "/v1/messages", "messages.0.content", `{"model":"actual","content":[{"type":"text","text":"ok!"}]}`},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			calls := 0
			probe := newMultimodalProbeTest(t, a, func(r *http.Request, id int64) (int, string) {
				calls++
				require.Equal(t, a.ID, id)
				require.Equal(t, http.MethodPost, r.Method)
				require.Equal(t, tc.path, r.URL.Path)
				require.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
				raw, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Equal(t, "chat", gjson.GetBytes(raw, "model").String())
				require.Equal(t, "hello", gjson.GetBytes(raw, tc.promptField).String())
				if tc.protocol == "anthropic" {
					require.NotEmpty(t, r.Header.Get("Anthropic-Version"))
				}
				return 200, tc.response
			})
			models, err := probe.FetchMultimodalTestModels(t.Context(), a)
			require.NoError(t, err)
			require.Len(t, models, 1)
			require.Equal(t, "alias", models[0].ID)
			require.Equal(t, []string{"responses", "chat_completions", "anthropic"}, models[0].Protocols)
			require.Zero(t, calls)
			c, w := newTestContext()
			require.NoError(t, probe.TestAccountConnection(c, a.ID, "alias", " hello ", "model", AccountTestOptions{Protocol: tc.protocol}))
			require.Equal(t, 1, calls)
			require.Contains(t, w.Body.String(), `"text":"ok!"`)
			require.Contains(t, w.Body.String(), `"upstream_model":"actual"`)
			require.Contains(t, w.Body.String(), `"code":"model"`)
		})
	}
}

func TestMultimodalProbeMedia(t *testing.T) {
	a := mmAccount(42, mm.Plan{Models: map[string]mm.Entitlement{"seedream-5.5": {Resolution: "1K"}, "happywan": {Seconds: 2, Resolution: "480p"}, "magi-2": {Resolution: "720p"}, "kling-4.5-preview": {Resolution: "480p", Seconds: 3}}})
	var pngData bytes.Buffer
	require.NoError(t, png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 3, 3))))
	var calls []string
	probe := newMultimodalProbeTest(t, a, func(r *http.Request, id int64) (int, string) {
		require.Equal(t, a.ID, id)
		path := strings.TrimPrefix(r.URL.Path, mediaPrefix)
		calls = append(calls, r.Method+" "+path)
		if r.Method == http.MethodPost {
			require.NotEmpty(t, r.Header.Get("Idempotency-Key"))
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, "a cat", gjson.GetBytes(raw, "prompt").String())
			switch path {
			case "images/generations":
				require.Equal(t, "seedream-5.5", gjson.GetBytes(raw, "model").String())
				require.Equal(t, "1K", gjson.GetBytes(raw, "size").String())
				return 200, `{"data":{"id":"img","status":"completed","result":{"asset_ids":["picture"]}}}`
			case "videos/tasks":
				require.Equal(t, "happywan", gjson.GetBytes(raw, "model").String())
				require.Equal(t, "480p", gjson.GetBytes(raw, "resolution").String())
				require.Equal(t, int64(2), gjson.GetBytes(raw, "duration").Int())
				return 202, `{"task_id":"vid","status":"queued"}`
			}
		}
		switch path {
		case "assets/picture/content":
			return 200, pngData.String()
		case "videos/tasks/vid":
			return 200, `{"data":{"task_id":"vid","status":"succeeded"}}`
		case "videos/tasks/vid/content":
			return 200, "\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isommp41"
		}
		return 404, ""
	})
	list, err := probe.FetchMultimodalTestModels(t.Context(), a)
	require.NoError(t, err)
	require.Len(t, list, 3)
	require.Equal(t, "happywan · 480p · 2s", list[0].DisplayName)
	require.Equal(t, "kling-4.5-preview · 480p · 3s", list[1].DisplayName)
	require.Equal(t, "seedream-5.5 · 1K", list[2].DisplayName)
	c, w := newTestContext()
	require.NoError(t, probe.TestAccountConnection(c, a.ID, "seedream-5.5", "a cat", "model"))
	require.Contains(t, w.Body.String(), `"image_url":"data:image/png;base64,`)
	c, w = newTestContext()
	require.NoError(t, probe.TestAccountConnection(c, a.ID, "happywan", "a cat", "model"))
	require.Contains(t, w.Body.String(), `"video_url":"data:video/mp4;base64,`)
	require.Contains(t, w.Body.String(), `"code":"generating"`)
	require.Contains(t, w.Body.String(), `"success":true`)
	require.Equal(t, []string{"POST images/generations", "GET assets/picture/content", "POST videos/tasks", "GET videos/tasks/vid", "GET videos/tasks/vid/content"}, calls)
}

func TestMultimodalProbeRejectsInvalidTests(t *testing.T) {
	a := mmAccount(42, mm.Plan{AllowPaid: true})
	require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"alias":"chat","happywan":"happywan"}}`), &a.Credentials))
	for _, tc := range []struct {
		model, protocol, result string
		requests                int
	}{
		{"", "", "", 0},
		{"chat", "", "", 0},
		{"alias", "images/generations", "", 0},
		{"alias", "responses", `{"status":"incomplete","output_text":"truncated"}`, 1},
		{"alias", "responses", `{"status":"completed","output":[]}`, 1},
		{"happywan", "", `{"task_id":"vid","status":"failed"}`, 1},
		{"happywan", "", `{"task_id":"../other","status":"queued"}`, 1},
		{"happywan", "", `{"id":"vid","status":"completed"}`, 2},
	} {
		calls := 0
		probe := newMultimodalProbeTest(t, a, func(*http.Request, int64) (int, string) {
			calls++
			return 200, tc.result
		})
		c, w := newTestContext()
		require.Error(t, probe.TestAccountConnection(c, a.ID, tc.model, "", "model", AccountTestOptions{Protocol: tc.protocol}))
		require.Equal(t, tc.requests, calls)
		require.NotContains(t, w.Body.String(), `"success":true`)
	}
}
