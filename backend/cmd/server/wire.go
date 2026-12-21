//go:build wireinject
// +build wireinject

package main

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openaicookies"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	"github.com/Wei-Shaw/sub2api/internal/server"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/google/wire"
	"github.com/imroc/req/v3"
	"github.com/redis/go-redis/v9"
)

type AppLifecycle struct {
	// StopBackground stops periodic schedulers and queue consumers immediately when
	// a retiring worker begins draining, while keeping request-serving dependencies
	// (DB, Redis, usage/billing worker pools, audit sinks) alive until all streams end.
	StopBackground func()
	Cleanup        func()
}

type Application struct {
	Server          *http.Server
	PromptAudit     *securityaudit.PromptService
	PluginManager   *service.PluginManager
	CandyTests      *service.AccountCandyTestService
	Attribution     *service.ModelAttributionService
	QQNotifications *service.QQNotificationService
	Lifecycle       *AppLifecycle
	Cleanup         func()
}

func initializeApplication(buildInfo handler.BuildInfo) (*Application, error) {
	wire.Build(
		// Infrastructure layer ProviderSets
		config.ProviderSet,

		// Business layer ProviderSets
		repository.ProviderSet,
		service.ProviderSet,
		securityaudit.ProviderSet,
		payment.ProviderSet,
		middleware.ProviderSet,
		handler.ProviderSet,

		// Server layer ProviderSet
		server.ProviderSet,

		// Privacy client factory for OpenAI training opt-out
		providePrivacyClientFactory,

		// BuildInfo provider
		provideServiceBuildInfo,
		providePluginHostInfo,

		// Lifecycle and cleanup function providers
		provideAppLifecycle,
		provideCleanupFromLifecycle,

		// Application struct
		wire.Struct(new(Application), "Server", "PromptAudit", "PluginManager", "CandyTests", "Attribution", "QQNotifications", "Lifecycle", "Cleanup"),
	)
	return nil, nil
}

func providePrivacyClientFactory(cookies *openaicookies.Manager) service.PrivacyClientFactory {
	return func(proxyURL string) (*req.Client, error) {
		return repository.CreatePrivacyReqClientWithCookies(proxyURL, cookies)
	}
}

func provideServiceBuildInfo(buildInfo handler.BuildInfo) service.BuildInfo {
	return service.BuildInfo{
		Version:   buildInfo.Version,
		BuildType: buildInfo.BuildType,
	}
}

func providePluginHostInfo(buildInfo handler.BuildInfo) service.PluginHostInfo {
	return service.PluginHostInfo{
		Version:   buildInfo.Version,
		BuildType: buildInfo.BuildType,
	}
}

func provideCleanupFromLifecycle(lifecycle *AppLifecycle) func() {
	if lifecycle == nil || lifecycle.Cleanup == nil {
		return func() {}
	}
	return lifecycle.Cleanup
}

func provideAppLifecycle(
	entClient *ent.Client,
	rdb *redis.Client,
	opsMetricsCollector *service.OpsMetricsCollector,
	opsAggregation *service.OpsAggregationService,
	opsAlertEvaluator *service.OpsAlertEvaluatorService,
	opsCleanup *service.OpsCleanupService,
	opsScheduledReport *service.OpsScheduledReportService,
	opsSystemLogSink *service.OpsSystemLogSink,
	opsService *service.OpsService,
	opsIngressReject *service.OpsIngressRejectAggregator,
	apiKeyService *service.APIKeyService,
	authCacheInvalidationWorker *service.AuthCacheInvalidationWorker,
	groupApplicationWorker *service.GroupApplicationWorker,
	schedulerSnapshot *service.SchedulerSnapshotService,
	tokenRefresh *service.TokenRefreshService,
	accountExpiry *service.AccountExpiryService,
	codexEngineCapacitySync *service.CodexEngineCapacitySyncService,
	codexEngineBilling *service.CodexEngineBillingService,
	cnProviderBalanceCheck *service.CNProviderBalanceCheckService,
	codexVersionSync *service.OpenAICodexVersionSyncService,
	openAIOAuthOSProfiles *service.OpenAIOAuthOSProfileBackfill,
	claudeCodeVersionSync *service.ClaudeCodeVersionSyncService,
	proxyExpiry *service.ProxyExpiryService,
	subscriptionExpiry *service.SubscriptionExpiryService,
	usageCleanup *service.UsageCleanupService,
	idempotencyCleanup *service.IdempotencyCleanupService,
	geminiCachedContent *service.GeminiCachedContentService,
	batchImageCleanup *service.BatchImageCleanupService,
	batchImageWorker *service.BatchImageWorkerRuntime,
	pricing *service.PricingService,
	emailQueue *service.EmailQueueService,
	billingCache *service.BillingCacheService,
	usageRecordWorkerPool *service.UsageRecordWorkerPool,
	usageBillingLanes *service.UsageBillingLaneCombiner,
	balanceNotify *service.BalanceNotifyService,
	digestSessions *service.DigestSessionStore,
	subscriptionService *service.SubscriptionService,
	oauth *service.OAuthService,
	openaiOAuth *service.OpenAIOAuthService,
	geminiOAuth *service.GeminiOAuthService,
	antigravityOAuth *service.AntigravityOAuthService,
	grokOAuth *service.GrokOAuthService,
	openAIGateway *service.OpenAIGatewayService,
	codexTelemetry *service.CodexTelemetryService,
	candyTests *service.AccountCandyTestService,
	attribution *service.ModelAttributionService,
	qqNotifications *service.QQNotificationService,
	egressLocation *service.OpenAIEgressLocationService,
	adminService service.AdminService,
	openAIOutboundSessionV1Cleanup *service.OpenAIOutboundSessionV1CleanupWorker,
	scheduledTestRunner *service.ScheduledTestRunnerService,
	backupSvc *service.BackupService,
	paymentOrderExpiry *service.PaymentOrderExpiryService,
	subscriptionTopupMail *service.SubscriptionTopupMailService,
	channelMonitorRunner *service.ChannelMonitorRunner,
	channelMonitorV2Aggregator *service.ChannelMonitorV2Aggregator,
	officialStatus *service.OfficialStatusService,
	quotaFlusher *service.UserPlatformQuotaUsageFlusher,
	upstreamBillingProbe *service.UpstreamBillingProbeService,
	ollamaCloudUsage *service.OllamaCloudUsageService,
	opencodeGoUsage *service.OpenCodeGoUsageService,
	auditLog *service.AuditLogService,
	openAIAutoReset *service.OpenAIQuotaAutoResetService,
	promptAudit *securityaudit.PromptService,
	contentModeration *service.ContentModerationService,
	pluginManager *service.PluginManager,
	usageExports *service.UsageExportService,
) *AppLifecycle {
	type cleanupStep struct {
		name string
		fn   func() error
	}

	runParallel := func(steps []cleanupStep) {
		var wg sync.WaitGroup
		for i := range steps {
			step := steps[i]
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := step.fn(); err != nil {
					log.Printf("[Cleanup] %s failed: %v", step.name, err)
					return
				}
				log.Printf("[Cleanup] %s succeeded", step.name)
			}()
		}
		wg.Wait()
	}

	// Background schedulers & queue consumers that should stop as soon as a
	// retiring worker begins draining (guarded by bgStopOnce so they never run twice).
	backgroundSteps := []cleanupStep{
		{"GroupApplicationWorker", func() error {
			if groupApplicationWorker != nil {
				groupApplicationWorker.Stop()
			}
			return nil
		}},
		{"CodexEngineCapacitySyncService", func() error {
			if codexEngineCapacitySync != nil {
				codexEngineCapacitySync.Stop()
			}
			return nil
		}},
		{"OpenAIOAuthOSProfileBackfill", func() error {
			if openAIOAuthOSProfiles != nil {
				openAIOAuthOSProfiles.Stop()
			}
			return nil
		}},
		{"AccountCandyTestService", func() error {
			if candyTests != nil {
				candyTests.Stop()
			}
			return nil
		}},
		{"ModelAttributionService", func() error {
			if attribution != nil {
				attribution.Stop()
			}
			return nil
		}},
		{"OpenAIOutboundSessionV1Cleanup", func() error {
			if openAIOutboundSessionV1Cleanup != nil {
				openAIOutboundSessionV1Cleanup.Stop()
			}
			return nil
		}},
		{"SubscriptionTopupMailService", func() error {
			if subscriptionTopupMail != nil {
				subscriptionTopupMail.Stop()
			}
			return nil
		}},
		{"OfficialStatusService", func() error {
			if officialStatus != nil {
				officialStatus.Stop()
			}
			return nil
		}},
		{"UsageExportService", func() error {
			if usageExports != nil {
				usageExports.Stop()
			}
			return nil
		}},
		{"PublicCodexCatalog", func() error {
			if openAIGateway != nil {
				openAIGateway.StopPublicCodexCatalog()
			}
			return nil
		}},
		{"MultimodalPolling", func() error {
			if openAIGateway != nil && openAIGateway.Multimodal != nil {
				openAIGateway.Multimodal.StopPolling()
			}
			return nil
		}},
		{"ProxyGeoBackfill", func() error {
			if maintenance, ok := adminService.(interface{ StopProxyGeoBackfill() }); ok {
				maintenance.StopProxyGeoBackfill()
			}
			return nil
		}},
		{"QQNotificationService", func() error {
			if qqNotifications == nil {
				return nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			return qqNotifications.Stop(ctx)
		}},
		{"OpenAIQuotaAutoResetService", func() error {
			if openAIAutoReset != nil {
				openAIAutoReset.Stop()
			}
			return nil
		}},
		{"OpsScheduledReportService", func() error {
			if opsScheduledReport != nil {
				opsScheduledReport.Stop()
			}
			return nil
		}},
		{"OpsCleanupService", func() error {
			if opsCleanup != nil {
				opsCleanup.Stop()
			}
			return nil
		}},
		{"OpsAlertEvaluatorService", func() error {
			if opsAlertEvaluator != nil {
				opsAlertEvaluator.Stop()
			}
			return nil
		}},
		{"OpsAggregationService", func() error {
			if opsAggregation != nil {
				opsAggregation.Stop()
			}
			return nil
		}},
		{"UsageCleanupService", func() error {
			if usageCleanup != nil {
				usageCleanup.Stop()
			}
			return nil
		}},
		{"IdempotencyCleanupService", func() error {
			if idempotencyCleanup != nil {
				idempotencyCleanup.Stop()
			}
			return nil
		}},
		{"BatchImageCleanupService", func() error {
			if batchImageCleanup != nil {
				batchImageCleanup.Stop()
			}
			return nil
		}},
		{"BatchImageWorkerRuntime", func() error {
			if batchImageWorker != nil {
				batchImageWorker.Stop()
			}
			return nil
		}},
		{"AccountExpiryService", func() error {
			if accountExpiry != nil {
				accountExpiry.Stop()
			}
			return nil
		}},
		{"CNProviderBalanceCheckService", func() error {
			if cnProviderBalanceCheck != nil {
				cnProviderBalanceCheck.Stop()
			}
			return nil
		}},
		{"OpenAICodexVersionSyncService", func() error {
			if codexVersionSync != nil {
				codexVersionSync.Stop()
			}
			return nil
		}},
		{"ClaudeCodeVersionSyncService", func() error {
			if claudeCodeVersionSync != nil {
				claudeCodeVersionSync.Stop()
			}
			return nil
		}},
		{"ProxyExpiryService", func() error {
			if proxyExpiry != nil {
				proxyExpiry.Stop()
			}
			return nil
		}},
		{"SubscriptionExpiryService", func() error {
			if subscriptionExpiry != nil {
				subscriptionExpiry.Stop()
			}
			return nil
		}},
		{"ScheduledTestRunnerService", func() error {
			if scheduledTestRunner != nil {
				scheduledTestRunner.Stop()
			}
			return nil
		}},
		{"BackupService", func() error {
			if backupSvc != nil {
				backupSvc.Stop()
			}
			return nil
		}},
		{"PaymentOrderExpiryService", func() error {
			if paymentOrderExpiry != nil {
				paymentOrderExpiry.Stop()
			}
			return nil
		}},
		{"ChannelMonitorV2Aggregator", func() error {
			if channelMonitorV2Aggregator != nil {
				channelMonitorV2Aggregator.Stop()
			}
			return nil
		}},
		{"ChannelMonitorRunner", func() error {
			if channelMonitorRunner != nil {
				channelMonitorRunner.Stop()
			}
			return nil
		}},
		{"UpstreamBillingProbeService", func() error {
			if upstreamBillingProbe != nil {
				upstreamBillingProbe.Stop()
			}
			return nil
		}},
		{"OllamaCloudUsageService", func() error {
			if ollamaCloudUsage != nil {
				ollamaCloudUsage.Stop()
			}
			return nil
		}},
		{"OpenCodeGoUsageService", func() error {
			if opencodeGoUsage != nil {
				opencodeGoUsage.Stop()
			}
			return nil
		}},
	}

	var bgStopOnce sync.Once
	stopBackground := func() {
		bgStopOnce.Do(func() {
			runParallel(backgroundSteps)
		})
	}

	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			stopBackground()
			if contentModeration != nil {
				contentModeration.Stop()
			}
			if codexEngineBilling != nil {
				codexEngineBilling.Stop()
			}
			if egressLocation != nil {
				egressLocation.Stop()
			}
			if codexTelemetry != nil {
				codexTelemetry.Stop()
			}
			if openAIGateway != nil && openAIGateway.Multimodal != nil {
				openAIGateway.Multimodal.Stop()
			}

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			requestSupportSteps := []cleanupStep{
				{"DigestSessionStore", func() error {
					if digestSessions != nil {
						digestSessions.Close()
					}
					return nil
				}},
				{"PluginManager", func() error {
					if pluginManager != nil {
						pluginManager.Stop()
					}
					return nil
				}},
				{"OpsIngressRejectAggregator", func() error {
					if opsIngressReject != nil {
						opsIngressReject.Stop()
					}
					return nil
				}},
				{"AuthCacheInvalidationWorker", func() error {
					if authCacheInvalidationWorker != nil {
						authCacheInvalidationWorker.Stop()
					}
					return nil
				}},
				{"AuthCacheInvalidationSubscriber", func() error {
					if apiKeyService != nil {
						apiKeyService.StopAuthCacheInvalidationSubscriber()
					}
					return nil
				}},
				{"OpsRuntimeSettingsRefresh", func() error {
					if opsService != nil {
						opsService.StopRuntimeSettingsRefresh()
					}
					return nil
				}},
				{"PromptAuditService", func() error {
					if promptAudit != nil {
						return promptAudit.Shutdown(ctx)
					}
					return nil
				}},
				{"OpsSystemLogSink", func() error {
					if opsSystemLogSink != nil {
						opsSystemLogSink.Stop()
					}
					return nil
				}},
				{"AuditLogService", func() error {
					if auditLog != nil {
						auditLog.Stop()
					}
					return nil
				}},
				{"OpsMetricsCollector", func() error {
					if opsMetricsCollector != nil {
						opsMetricsCollector.Stop()
					}
					return nil
				}},
				{"SchedulerSnapshotService", func() error {
					if schedulerSnapshot != nil {
						schedulerSnapshot.Stop()
					}
					return nil
				}},
				{"GeminiCachedContentService", func() error {
					if geminiCachedContent != nil {
						geminiCachedContent.Stop()
					}
					return nil
				}},
				{"TokenRefreshService", func() error {
					if tokenRefresh != nil {
						tokenRefresh.Stop()
					}
					return nil
				}},
				{"OAuthService", func() error {
					if oauth != nil {
						oauth.Stop()
					}
					return nil
				}},
				{"OpenAIOAuthService", func() error {
					if openaiOAuth != nil {
						openaiOAuth.Stop()
					}
					return nil
				}},
				{"GeminiOAuthService", func() error {
					if geminiOAuth != nil {
						geminiOAuth.Stop()
					}
					return nil
				}},
				{"AntigravityOAuthService", func() error {
					if antigravityOAuth != nil {
						antigravityOAuth.Stop()
					}
					return nil
				}},
				{"GrokOAuthService", func() error {
					if grokOAuth != nil {
						grokOAuth.Stop()
					}
					return nil
				}},
				{"OpenAIWSPool", func() error {
					if openAIGateway != nil {
						openAIGateway.CloseOpenAIWSPool()
					}
					return nil
				}},
			}

			// Final usage records may still enqueue charges and notifications.
			billingSteps := []cleanupStep{
				{"UsageRecordWorkerPool", func() error {
					if usageRecordWorkerPool != nil {
						usageRecordWorkerPool.Stop()
					}
					return nil
				}},
				{"UsageBillingLaneCombiner", func() error {
					if usageBillingLanes != nil {
						usageBillingLanes.Stop()
					}
					return nil
				}},
				{"SubscriptionService", func() error {
					if subscriptionService != nil {
						subscriptionService.Stop()
					}
					return nil
				}},
				{"PricingService", func() error {
					if pricing != nil {
						pricing.Stop()
					}
					return nil
				}},
				{"BalanceNotifyService", func() error {
					if balanceNotify != nil {
						balanceNotify.Stop()
					}
					return nil
				}},
				{"EmailQueueService", func() error {
					if emailQueue != nil {
						emailQueue.Stop()
					}
					return nil
				}},
				{"BillingCacheService", func() error {
					if billingCache != nil {
						billingCache.Stop()
					}
					return nil
				}},
				{"UserPlatformQuotaUsageFlusher", func() error {
					if quotaFlusher != nil {
						quotaFlusher.Stop()
					}
					return nil
				}},
			}
			infraSteps := []cleanupStep{
				{"Redis", func() error {
					if rdb == nil {
						return nil
					}
					return rdb.Close()
				}},
				{"Ent", func() error {
					if entClient == nil {
						return nil
					}
					return entClient.Close()
				}},
			}

			runSequential := func(steps []cleanupStep) {
				for i := range steps {
					step := steps[i]
					if err := step.fn(); err != nil {
						log.Printf("[Cleanup] %s failed: %v", step.name, err)
						continue
					}
					log.Printf("[Cleanup] %s succeeded", step.name)
				}
			}

			runParallel(requestSupportSteps)
			runSequential(billingSteps)
			runSequential(infraSteps)

			select {
			case <-ctx.Done():
				log.Printf("[Cleanup] Warning: cleanup timed out after 10 seconds")
			default:
				log.Printf("[Cleanup] All cleanup steps completed")
			}
		})
	}

	return &AppLifecycle{
		StopBackground: stopBackground,
		Cleanup:        cleanup,
	}
}
