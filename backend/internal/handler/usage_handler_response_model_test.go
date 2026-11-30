package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type responseModelUsageRepo struct {
	userUsageRepoCapture
	detailRows []service.UsageLog
}

func (r *responseModelUsageRepo) GetByID(_ context.Context, id int64) (*service.UsageLog, error) {
	return &r.detailRows[id-1], nil
}

type responseModelChannelRepo struct {
	service.ChannelRepository
	channels []service.Channel
}

func (r *responseModelChannelRepo) ListAll(context.Context) ([]service.Channel, error) {
	return r.channels, nil
}

func TestUserUsageResponseModelVisibilityAndOwnership(t *testing.T) {
	gin.SetMode(gin.TestMode)
	exposedID, hiddenID, missingID := int64(1), int64(2), int64(404)
	upstream, final, chain, upstreamID := "mapped-private", "final-model", "public→mapped-private→final-model", "upstream-private"
	rows := make([]service.UsageLog, 5)
	for i := range rows {
		rows[i] = service.UsageLog{
			ID: int64(i + 1), UserID: 42, Model: "billing-private", RequestedModel: "public",
			UpstreamModel: &upstream, UpstreamResponseModel: &final, ModelMappingChain: &chain,
			GrokSafetyRejection: &service.GrokSafetyRejection{Code: "safety", Fee: 0.2, HTTPStatus: 400, UpstreamClientRequestID: upstreamID},
		}
	}
	rows[0].ChannelID = &exposedID
	rows[1].ChannelID = &hiddenID
	rows[2].ChannelID = &missingID
	rows[4].ChannelID = &exposedID
	rows[4].UserID = 99
	repo := &responseModelUsageRepo{userUsageRepoCapture: userUsageRepoCapture{listRows: rows[:4]}, detailRows: rows}
	channels := &responseModelChannelRepo{channels: []service.Channel{
		{ID: exposedID, FeaturesConfig: map[string]any{"expose_response_model": true}},
		{ID: hiddenID},
	}}
	channelSvc := service.NewChannelService(channels, nil, nil, nil, nil)
	h := NewUsageHandler(service.NewUsageService(repo, nil, nil, nil), nil, nil, nil, channelSvc)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 42})
	})
	router.GET("/usage", h.List)
	router.GET("/usage/:id", h.GetByID)
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	assertRedacted := func(body string) {
		t.Helper()
		require.NotContains(t, body, "mapped-private")
		require.NotContains(t, body, "billing-private")
		require.NotContains(t, body, "upstream-private")
		require.NotContains(t, body, "model_mapping_chain")
		require.NotContains(t, body, "upstream_response_model")
	}
	list := get("/usage")
	require.Equal(t, http.StatusOK, list.Code)
	require.Equal(t, int64(42), repo.listFilters.UserID)
	require.Equal(t, "final-model", gjson.Get(list.Body.String(), "data.items.0.response_model").String())
	for _, index := range []string{"1", "2", "3"} {
		require.False(t, gjson.Get(list.Body.String(), "data.items."+index+".response_model").Exists())
	}
	assertRedacted(list.Body.String())
	detail := get("/usage/1")
	require.Equal(t, http.StatusOK, detail.Code)
	require.Equal(t, "public", gjson.Get(detail.Body.String(), "data.model").String())
	require.Equal(t, "final-model", gjson.Get(detail.Body.String(), "data.response_model").String())
	require.Equal(t, 0.2, gjson.Get(detail.Body.String(), "data.grok_safety_rejection.fee").Float())
	assertRedacted(detail.Body.String())
	require.Equal(t, http.StatusForbidden, get("/usage/5").Code)
	channels.channels = []service.Channel{{ID: exposedID}}
	channelSvc.InvalidateCache()
	detail = get("/usage/1")
	require.Equal(t, http.StatusOK, detail.Code)
	require.False(t, gjson.Get(detail.Body.String(), "data.response_model").Exists())
	assertRedacted(detail.Body.String())
}
