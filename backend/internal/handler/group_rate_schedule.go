package handler

import (
	"log/slog"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// Load personal rates at most once per response and only when the visible
// groups include a schedule. Keep personal prices out of shared group caches.
func groupSchedules(c *gin.Context, keys *service.APIKeyService) func(*service.Group) *service.GroupRateSchedule {
	at := time.Now()
	var rates map[int64]float64
	loaded := false
	return func(group *service.Group) *service.GroupRateSchedule {
		if group == nil || len(group.TemporaryRates) == 0 {
			return nil
		}
		if !loaded {
			loaded = true
			if subject, ok := middleware.GetAuthSubjectFromContext(c); ok && keys != nil {
				var err error
				rates, err = keys.GetUserGroupRates(c.Request.Context(), subject.UserID)
				if err != nil {
					slog.WarnContext(c.Request.Context(), "group schedule user rates unavailable", "error", err)
				}
			}
		}
		return group.RateSchedule(rates, at)
	}
}
