package handler

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

func (h *OpenAIGatewayHandler) SyncMediaModels(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id < 1 {
		response.BadRequest(c, "Invalid account")
		return
	}
	state, err := h.gatewayService.Multimodal.Sync(c.Request.Context(), id)
	if err != nil {
		response.Error(c, 502, "Unable to synchronize model catalog")
		return
	}
	models := slices.Sorted(maps.Keys(state.Catalog.Models))
	response.Success(c, gin.H{"models": models, "synced_at": state.Catalog.SyncedAt, "sync_error": state.LastError})
}

func (h *OpenAIGatewayHandler) MediaPricing(c *gin.Context) {
	scope := c.Param("scope")
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 || scope != "group" && scope != "channel" {
		response.BadRequest(c, "Invalid pricing scope")
		return
	}
	s := h.gatewayService.Multimodal
	ctx := c.Request.Context()
	if c.Request.Method == http.MethodPut {
		var book mm.PriceBook
		if c.ShouldBindJSON(&book) != nil || book.Rules == nil {
			response.BadRequest(c, "Invalid price book")
			return
		}
		_, err = s.SavePrices(ctx, scope, id, book)
		if errors.Is(err, service.ErrMediaConflict) {
			response.Error(c, 409, "Prices have changed. Reload before saving.")
			return
		}
		if errors.Is(err, mm.ErrSpec) || errors.Is(err, mm.ErrPrice) {
			response.BadRequest(c, "Invalid price or specification")
			return
		}
		if err != nil {
			response.InternalError(c, "Cannot save price book")
			return
		}
	}
	view, err := s.Pricing(ctx, scope, id)
	if err != nil {
		response.InternalError(c, "Cannot load price book")
		return
	}
	response.Success(c, view)
}
