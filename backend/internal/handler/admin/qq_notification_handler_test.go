//go:build unit

package admin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type qqHandlerConfigRepository struct {
	service.QQNotificationRepository
	config service.QQNotificationConfig
	err    error
}

func (r *qqHandlerConfigRepository) GetConfig(context.Context) (*service.QQNotificationConfig, error) {
	c := r.config
	return &c, r.err
}

func TestQQNotificationHandlerDoesNotExposeTokenOrTransportError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &qqHandlerConfigRepository{config: service.QQNotificationConfig{
		Version: 1, Endpoint: service.QQNotificationDefaultEndpoint, AccessToken: "private-bot-token", Routes: []service.QQNotificationRoute{},
	}}
	h := NewQQNotificationHandler(service.NewQQNotificationService(repo))
	router := gin.New()
	router.GET("/config", h.Config)
	router.PUT("/config", h.SaveConfig)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/config", nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, "private, no-store", response.Header().Get("Cache-Control"))
	require.Contains(t, response.Body.String(), `"access_token_configured":true`)
	require.NotContains(t, response.Body.String(), "private-bot-token")
	require.NotContains(t, response.Body.String(), `"access_token":`)

	conflict := httptest.NewRecorder()
	router.ServeHTTP(conflict, httptest.NewRequest(http.MethodPut, "/config", strings.NewReader(`{"version":0}`)))
	require.Equal(t, http.StatusConflict, conflict.Code)

	repo.err = errors.New("failed url with private-bot-token")
	failure := httptest.NewRecorder()
	router.ServeHTTP(failure, httptest.NewRequest(http.MethodGet, "/config", nil))
	require.Equal(t, http.StatusBadGateway, failure.Code)
	require.NotContains(t, failure.Body.String(), "private-bot-token")
}
