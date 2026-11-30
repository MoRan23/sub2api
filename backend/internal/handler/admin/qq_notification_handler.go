package admin

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type QQNotificationHandler struct {
	service *service.QQNotificationService
}

func NewQQNotificationHandler(s *service.QQNotificationService) *QQNotificationHandler {
	return &QQNotificationHandler{service: s}
}

func qqNotificationError(c *gin.Context, err error) {
	var validation *service.QQNotificationValidationError
	switch {
	case errors.As(err, &validation):
		response.BadRequest(c, validation.Error())
	case errors.Is(err, service.ErrQQNotificationConfigConflict):
		response.Error(c, http.StatusConflict, "Configuration changed; reload before saving")
	case errors.Is(err, service.ErrQQNotificationNotFound):
		response.NotFound(c, "QQ notification not found")
	default:
		response.Error(c, http.StatusBadGateway, "QQ notification operation failed; check the connection and retry")
	}
}

func bindQQConfig(c *gin.Context) (service.QQNotificationConfigUpdate, bool) {
	var input service.QQNotificationConfigUpdate
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	if c.ShouldBindJSON(&input) != nil {
		response.BadRequest(c, "Invalid QQ notification configuration")
		return input, false
	}
	return input, true
}

func (h *QQNotificationHandler) Config(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	config, err := h.service.GetConfig(c.Request.Context())
	if err != nil {
		qqNotificationError(c, err)
		return
	}
	response.Success(c, config)
}

func (h *QQNotificationHandler) SaveConfig(c *gin.Context) {
	input, ok := bindQQConfig(c)
	if !ok {
		return
	}
	config, err := h.service.UpdateConfig(c.Request.Context(), input)
	if err != nil {
		qqNotificationError(c, err)
		return
	}
	response.Success(c, config)
}

func (h *QQNotificationHandler) ConnectionTest(c *gin.Context) {
	input, ok := bindQQConfig(c)
	if !ok {
		return
	}
	status, err := h.service.CheckConnection(c.Request.Context(), input)
	if err != nil {
		qqNotificationError(c, err)
		return
	}
	response.Success(c, status)
}

func (h *QQNotificationHandler) Groups(c *gin.Context) {
	input, ok := bindQQConfig(c)
	if !ok {
		return
	}
	groups, err := h.service.ListGroups(c.Request.Context(), input)
	if err != nil {
		qqNotificationError(c, err)
		return
	}
	response.Success(c, groups)
}

func (h *QQNotificationHandler) TestMessage(c *gin.Context) {
	var input struct {
		QQGroupID string `json:"qq_group_id"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1024)
	if c.ShouldBindJSON(&input) != nil {
		response.BadRequest(c, "Invalid QQ group")
		return
	}
	id, err := h.service.TestMessage(c.Request.Context(), input.QQGroupID)
	if err != nil {
		qqNotificationError(c, err)
		return
	}
	response.Success(c, gin.H{"message_id": id})
}

func (h *QQNotificationHandler) Deliveries(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	before, err := strconv.ParseInt(c.DefaultQuery("before_id", "0"), 10, 64)
	if err != nil || before < 0 {
		response.BadRequest(c, "Invalid delivery cursor")
		return
	}
	limit, err := strconv.Atoi(c.DefaultQuery("limit", "50"))
	if err != nil || limit < 1 || limit > 100 {
		response.BadRequest(c, "Limit must be between 1 and 100")
		return
	}
	page, err := h.service.ListDeliveries(c.Request.Context(), before, limit)
	if err != nil {
		qqNotificationError(c, err)
		return
	}
	response.Success(c, page)
}

func (h *QQNotificationHandler) Retry(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "Invalid notification ID")
		return
	}
	if err := h.service.RetryDelivery(c.Request.Context(), id); err != nil {
		qqNotificationError(c, err)
		return
	}
	response.Success(c, gin.H{"queued": true})
}
