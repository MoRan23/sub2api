package routes

import (
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/gin-gonic/gin"
)

func registerQQNotificationRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	if h.Admin.QQNotifications == nil {
		return
	}
	api := admin.Group("/qq-notifications")
	api.Use(func(c *gin.Context) {
		c.Header("Cache-Control", "private, no-store")
	})
	api.GET("/config", h.Admin.QQNotifications.Config)
	api.PUT("/config", h.Admin.QQNotifications.SaveConfig)
	api.POST("/connection-test", h.Admin.QQNotifications.ConnectionTest)
	api.POST("/groups", h.Admin.QQNotifications.Groups)
	api.POST("/test-message", h.Admin.QQNotifications.TestMessage)
	api.GET("/deliveries", h.Admin.QQNotifications.Deliveries)
	api.POST("/deliveries/:id/retry", h.Admin.QQNotifications.Retry)
}
