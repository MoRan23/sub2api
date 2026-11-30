package service

import (
	"context"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
)

func ProvideQQNotificationService(repo QQNotificationRepository, cache SchedulerCache) *QQNotificationService {
	s := NewQQNotificationService(repo)
	s.SetAccountsDeletedHook(func(ctx context.Context, ids []int64) {
		for _, id := range ids {
			if err := cache.DeleteAccount(ctx, id); err != nil {
				logger.LegacyPrintf("qq_notifications", "account cache eviction deferred to scheduler outbox: account=%d", id)
			}
		}
	})
	return s
}
