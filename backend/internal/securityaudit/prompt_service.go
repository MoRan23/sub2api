package securityaudit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type PromptService struct {
	config               ConfigStore
	repo                 *PostgreSQLRepository
	payload              *RedisPayloadStore
	enqueuer             *Enqueuer
	runner               *Runner
	evaluator            *GuardEvaluator
	scanner              *OpenAICompatibleScanner
	metrics              *AtomicMetrics
	clock                Clock
	enforcement          EnforcementRepository
	authCacheInvalidator interface{ InvalidateAuthCacheByUserID(context.Context, int64) }
	notifications        *PromptNotificationWorker

	lifecycleMu  sync.Mutex
	cancel       context.CancelFunc
	background   context.Context
	enqueueWG    sync.WaitGroup
	enqueueSlots chan struct{}
	probeMu      sync.RWMutex
	probes       map[string]ProbeResult
}

// EnforcementRepository is intentionally narrow: the prompt path supplies a
// fully local decision and the repository atomically records its event,
// violation ledger and any user state transition.
type EnforcementRepository interface {
	RecordEnforcedBlocking(context.Context, EnforcementInput) (*EnforcementOutcome, error)
}

// SetEnforcementDependencies wires the optional enforcement path after the
// service graph is built. A nil repository keeps legacy event recording
// semantics, which also lets older deployments upgrade without a new store.
func (s *PromptService) SetEnforcementDependencies(repo EnforcementRepository, invalidator interface{ InvalidateAuthCacheByUserID(context.Context, int64) }) {
	if s == nil {
		return
	}
	s.enforcement = repo
	s.authCacheInvalidator = invalidator
}

func NewPromptService(
	config ConfigStore,
	repo *PostgreSQLRepository,
	payload *RedisPayloadStore,
	scanner *OpenAICompatibleScanner,
	metrics *AtomicMetrics,
) *PromptService {
	enqueuer := NewEnqueuer(config, repo, payload, metrics)
	evaluator := NewGuardEvaluator(scanner, repo, metrics)
	runner := NewRunner(config, repo, payload, scanner, metrics)
	enqueuer.notify = runner.Notify
	return &PromptService{
		config: config, repo: repo, payload: payload, scanner: scanner, metrics: metrics,
		enqueuer: enqueuer, evaluator: evaluator, runner: runner, clock: realClock{},
		enqueueSlots: make(chan struct{}, 128), probes: map[string]ProbeResult{},
	}
}

func (s *PromptService) Start(ctx context.Context) error {
	if s == nil || s.config == nil || s.runner == nil {
		return errors.New("prompt audit service unavailable")
	}
	s.lifecycleMu.Lock()
	if s.cancel != nil {
		s.lifecycleMu.Unlock()
		return nil
	}
	background, cancel := context.WithCancel(ctx)
	s.background, s.cancel = background, cancel
	s.lifecycleMu.Unlock()
	configErr := s.config.Start(background)
	workerErr := s.runner.Start(background)
	if s.notifications != nil {
		s.notifications.Start(background)
	}
	return errors.Join(configErr, workerErr)
}

func (s *PromptService) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.lifecycleMu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.lifecycleMu.Unlock()
	if cancel != nil {
		cancel()
	}
	var workerErr error
	if s.runner != nil {
		workerErr = s.runner.Shutdown(ctx)
	}
	if s.notifications != nil {
		workerErr = errors.Join(workerErr, s.notifications.Shutdown(ctx))
	}
	done := make(chan struct{})
	go func() { s.enqueueWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		if workerErr == nil {
			workerErr = ctx.Err()
		}
	}
	var configErr error
	if s.config != nil {
		configErr = s.config.Shutdown(ctx)
	}
	if workerErr != nil {
		return workerErr
	}
	return configErr
}

func (s *PromptService) EffectiveMode() Mode {
	if s == nil || s.config == nil {
		return ModeOff
	}
	return s.config.EffectiveMode()
}

func (s *PromptService) CheckKeyword(ctx context.Context, req Request) (*PromptDecision, error) {
	if s == nil || s.config == nil {
		return &PromptDecision{Kind: DecisionAllow, AllowNextStage: true}, nil
	}
	if s.config.BlockingActivationDegraded() {
		return nil, &GuardError{Code: ErrorCodeUnavailable}
	}
	cfg, ok := readOnlyActiveConfig(s.config)
	if !ok || (!cfg.KeywordBlockingActive() && !cfg.CombinationBlockingActive()) || !cfg.KeywordIncludesGroup(req.GroupID) {
		return &PromptDecision{Kind: DecisionAllow, AllowNextStage: true}, nil
	}
	if cfg.KeywordWhitelistsKey(req.UserID, req.APIKeyID) {
		return &PromptDecision{Kind: DecisionAllow, AllowNextStage: true}, nil
	}
	if !cfg.KeywordBlockingActive() && !cfg.combinationAppliesTo(req.UserID, req.APIKeyID) {
		// A rule-level exemption skips only its own matcher. When none remain,
		// avoid preparing a large body that is still eligible for the next stage.
		return &PromptDecision{Kind: DecisionAllow, AllowNextStage: true}, nil
	}

	clock := s.clock
	if clock == nil {
		clock = realClock{}
	}
	started := clock.Now()
	req = preparePromptRequest(req)
	err := req.prepared.prepare(req)
	if err == nil && !req.prepared.hasText() {
		err = ErrNoPromptText
	}
	if errors.Is(err, ErrNoPromptText) {
		return &PromptDecision{Kind: DecisionAllow, AllowNextStage: true}, nil
	}
	if err != nil {
		if s.metrics != nil {
			s.metrics.Observe(DecisionInvalid, clock.Now().Sub(started))
		}
		return nil, &GuardError{Code: ErrorCodeInvalidResponse, Cause: err}
	}
	var keyword, content string
	keywordKind := ""
	var matched bool
	if cfg.KeywordBlockingActive() {
		scanText, _ := req.prepared.scanText(req)
		keyword, content, matched = cfg.MatchJailbreakKeyword(scanText)
		if matched {
			keywordKind = "jailbreak"
		}
	}
	if !matched {
		combination, err := s.checkCombinations(ctx, req, cfg, started)
		if err != nil || combination.Kind != DecisionAllow {
			return combination, err
		}
		scanText, _ := req.prepared.scanText(req)
		keyword, content, matched = cfg.MatchOtherKeyword(scanText)
		if !matched {
			return &PromptDecision{Kind: DecisionAllow, AllowNextStage: true}, nil
		}
		keywordKind = "other"
	}
	snapshot, _ := req.prepared.snapshot(req, false)

	digest := sha256.Sum256([]byte(promptKeywordEvidenceText(keyword)))
	keywordHash := hex.EncodeToString(digest[:])
	latency := clock.Now().Sub(started)
	result := &NormalizedResult{
		Decision: EventCritical, RiskLevel: RiskCritical, Action: ActionBlock, Safety: "Unsafe",
		Categories: []string{"keyword"}, MatchedScanners: []string{"keyword"},
		ScannerScores: map[string]float64{"keyword": 1}, ScannerEvidence: map[string]string{"keyword": "sha256:" + keywordHash},
		ScannerBackend: "local-keyword", ScannerVersion: "1", PolicyID: "keyword-substring", PolicyVersion: 1,
		ChunkTotal: 1, LatencyMS: int(latency.Milliseconds()),
		matchedKeyword: keyword, matchedContent: content, keywordKind: keywordKind,
	}
	if s.metrics != nil {
		s.metrics.Observe(DecisionBlock, latency)
		s.metrics.IncKeywordBlocked()
	}
	var outcome *EnforcementOutcome
	if s.repo != nil || s.enforcement != nil {
		var recordErr error
		if keywordKind == "jailbreak" && s.enforcement != nil {
			outcome, recordErr = s.recordEnforced(ctx, req, snapshot, cfg, result, "jailbreak", "", started)
		} else if s.repo != nil {
			_, recordErr = s.repo.RecordBlocking(ctx, snapshot, cfg.ConfigVersion, result, cfg.StorePassEvents)
		}
		if recordErr != nil {
			if s.metrics != nil {
				s.metrics.IncRecordFailed()
			}
			LogWarn(EventResultRecordFailed, mergeLogFields(snapshotLogFields(snapshot), map[string]any{
				"decision": DecisionBlock, "error_code": "result_record_failed", "status": "failed",
			}))
		}
	}
	LogWarn(EventKeywordBlocked, mergeLogFields(snapshotLogFields(snapshot), map[string]any{
		"config_version": cfg.ConfigVersion, "decision": DecisionBlock, "risk_level": RiskCritical,
		"action": ActionBlock, "latency_ms": latency.Milliseconds(), "status": "blocked",
		"error_code": ErrorCodeKeywordBlocked, "keyword_hash": keywordHash,
		"upstream_dispatched": false, "billing_preconsumed": false,
	}))
	return &PromptDecision{
		Kind: DecisionBlock, ErrorCode: ErrorCodeKeywordBlocked, Result: result, AllowNextStage: false, Enforcement: outcome,
	}, nil
}

func (s *PromptService) checkCombinations(ctx context.Context, req Request, cfg ActiveConfig, started time.Time) (*PromptDecision, error) {
	match, err := cfg.MatchCombination(req)
	clock := s.clock
	if clock == nil {
		clock = realClock{}
	}
	latency := clock.Now().Sub(started)
	if err != nil {
		if s.metrics != nil {
			s.metrics.Observe(DecisionInvalid, latency)
		}
		return nil, &GuardError{Code: ErrorCodeInvalidResponse, Cause: err}
	}
	if match == nil {
		return &PromptDecision{Kind: DecisionAllow, AllowNextStage: true}, nil
	}
	snapshot, _ := req.prepared.snapshot(req, false)
	rules, _ := json.Marshal([]string{match.Topic.Rule, match.Intent.Rule})
	digest := sha256.Sum256(rules)
	ruleHash := hex.EncodeToString(digest[:])
	topicDigest := sha256.Sum256([]byte(promptKeywordEvidenceText(match.Topic.Rule)))
	intentDigest := sha256.Sum256([]byte(promptKeywordEvidenceText(match.Intent.Rule)))
	result := &NormalizedResult{
		Decision: EventCritical, RiskLevel: RiskCritical, Action: ActionBlock, Safety: "Unsafe",
		Categories: []string{"combination"}, MatchedScanners: []string{"combination"},
		ScannerScores: map[string]float64{"combination": 1}, ScannerEvidence: map[string]string{
			"combination_topic": "sha256:" + hex.EncodeToString(topicDigest[:]), "combination_intent": "sha256:" + hex.EncodeToString(intentDigest[:]),
		},
		ScannerBackend: "local-combination", ScannerVersion: "1", PolicyID: "combination-topic-intent", PolicyVersion: 1,
		ChunkTotal: 1, LatencyMS: int(latency.Milliseconds()), combinationMatch: match,
	}
	if s.metrics != nil {
		s.metrics.Observe(DecisionBlock, latency)
		s.metrics.IncCombinationBlocked()
	}
	var outcome *EnforcementOutcome
	if s.repo != nil || s.enforcement != nil {
		var recordErr error
		if s.enforcement != nil {
			outcome, recordErr = s.recordEnforced(ctx, req, snapshot, cfg, result, "combination", match.PolicyName, started)
		} else if s.repo != nil {
			_, recordErr = s.repo.RecordBlocking(ctx, snapshot, cfg.ConfigVersion, result, cfg.StorePassEvents)
		}
		if recordErr != nil {
			if s.metrics != nil {
				s.metrics.IncRecordFailed()
			}
			LogWarn(EventResultRecordFailed, mergeLogFields(snapshotLogFields(snapshot), map[string]any{
				"decision": DecisionBlock, "error_code": "result_record_failed", "status": "failed",
			}))
		}
	}
	LogWarn(EventCombinationBlocked, mergeLogFields(snapshotLogFields(snapshot), map[string]any{
		"config_version": cfg.ConfigVersion, "decision": DecisionBlock, "risk_level": RiskCritical,
		"action": ActionBlock, "latency_ms": latency.Milliseconds(), "status": "blocked",
		"error_code": ErrorCodeCombinationBlocked, "combination_hash": ruleHash,
		"upstream_dispatched": false, "billing_preconsumed": false,
	}))
	return &PromptDecision{Kind: DecisionBlock, ErrorCode: ErrorCodeCombinationBlocked, Result: result, Enforcement: outcome}, nil
}

func (s *PromptService) recordEnforced(ctx context.Context, req Request, snapshot PromptSnapshot, cfg ActiveConfig, result *NormalizedResult, kind, groupName string, started time.Time) (*EnforcementOutcome, error) {
	policy := EnforcementPolicy{
		AutoBanEnabled:       cfg.AutoBanEnabled,
		NoBanWhitelisted:     cfg.NoBanWhitelistsKey(req.UserID, req.APIKeyID),
		ViolationWindowHours: cfg.ViolationWindowHours,
		BanThreshold:         cfg.BanThreshold,
		EmailOnHit:           cfg.WarningEmailEnabled,
		EmailMergeMinutes:    cfg.WarningEmailWindowMinutes,
	}
	if !req.EnforcementStartedAt.IsZero() {
		started = req.EnforcementStartedAt
	}
	outcome, err := s.enforcement.RecordEnforcedBlocking(ctx, EnforcementInput{
		Snapshot: snapshot, ConfigVersion: cfg.ConfigVersion, Result: result,
		RequestKey: req.EnforcementID, StartedAt: started, Kind: kind,
		RuleGroupName: groupName, Policy: policy,
	})
	if err != nil {
		return nil, err
	}
	if err == nil && outcome != nil && outcome.UserChanged && s.authCacheInvalidator != nil && snapshot.UserID > 0 {
		s.authCacheInvalidator.InvalidateAuthCacheByUserID(ctx, snapshot.UserID)
	}
	return outcome, err
}

func (s *PromptService) Enqueue(_ context.Context, req Request) error {
	if s == nil || s.enqueuer == nil || s.EffectiveMode() != ModeAsync {
		return nil
	}
	// Do not parse out-of-scope bodies on the handler. Reuse the enqueuer's
	// existing skip/drop accounting, without waiting for a background slot.
	cfg, ok := readOnlyActiveConfig(s.config)
	if !ok || cfg.EffectiveMode() != ModeAsync || !cfg.IncludesGroup(req.GroupID) || len(cfg.EnabledEndpoints()) == 0 {
		return s.enqueuer.enqueueWithConfig(context.Background(), req, cfg, ok)
	}
	select {
	case s.enqueueSlots <- struct{}{}:
	default:
		if s.metrics != nil {
			s.metrics.IncDropped()
		}
		LogWarn(EventEnqueueDropped, map[string]any{"request_id": req.RequestID, "status": "dropped", "error_code": "local_enqueue_busy"})
		return nil
	}
	s.lifecycleMu.Lock()
	background := s.background
	s.lifecycleMu.Unlock()
	if background == nil {
		<-s.enqueueSlots
		return errors.New("prompt audit service not started")
	}
	// Decode while the caller still owns Body, then hand off only extracted text
	// and scalar identity. The goroutine must not keep image payloads or reusable
	// ingress buffers alive. A saved parse error is handled by Enqueuer as before.
	requestCopy := preparePromptRequest(req)
	_ = requestCopy.prepared.prepare(requestCopy)
	requestCopy.Body = nil
	requestCopy.GroupID = cloneInt64Ptr(req.GroupID)
	s.enqueueWG.Add(1)
	go func() {
		defer s.enqueueWG.Done()
		defer func() { <-s.enqueueSlots }()
		ctx, cancel := context.WithTimeout(background, 2*time.Second)
		defer cancel()
		_ = s.enqueuer.Enqueue(ctx, requestCopy)
	}()
	return nil
}

func (s *PromptService) Evaluate(ctx context.Context, req Request) (*PromptDecision, error) {
	if s == nil || s.config == nil || s.evaluator == nil {
		return nil, &GuardError{Code: ErrorCodeUnavailable}
	}
	if s.config.BlockingActivationDegraded() {
		return nil, &GuardError{Code: ErrorCodeUnavailable}
	}
	cfg, ok := readOnlyActiveConfig(s.config)
	if !ok {
		if s.config.EffectiveMode() == ModeBlocking {
			return nil, &GuardError{Code: ErrorCodeUnavailable}
		}
		return &PromptDecision{Kind: DecisionAllow, AllowNextStage: true}, nil
	}
	if cfg.EffectiveMode() != ModeBlocking || !cfg.IncludesGroup(req.GroupID) {
		return &PromptDecision{Kind: DecisionAllow, AllowNextStage: true}, nil
	}
	snapshot, err := ExtractBlockingPromptSnapshot(req, cfg.BlockingLatestTurnOnly)
	if errors.Is(err, ErrNoPromptText) {
		return &PromptDecision{Kind: DecisionAllow, AllowNextStage: true}, nil
	}
	if err != nil {
		return nil, &GuardError{Code: ErrorCodeInvalidResponse, Cause: err}
	}
	return s.evaluator.Evaluate(ctx, cfg, snapshot)
}

func (s *PromptService) GetConfig() (PublicConfig, error) { return s.config.Public() }

func (s *PromptService) SaveConfig(ctx context.Context, req UpdateConfigRequest, actorID int64) (PublicConfig, error) {
	return s.config.Save(ctx, req, actorID)
}

func (s *PromptService) Runtime(ctx context.Context) RuntimeSnapshot {
	expected, activeVersion, loadedAt, loadError := s.config.RuntimeState()
	cfg, hasConfig := readOnlyActiveConfig(s.config)
	mode := s.EffectiveMode()
	workerTotal, queueCapacity := 0, 0
	if hasConfig {
		workerTotal, queueCapacity = cfg.WorkerCount, cfg.QueueCapacity
	}
	runtime := RuntimeSnapshot{
		ProcessStatus: "disabled", EffectiveMode: mode, ExpectedConfigVersion: expected,
		ActiveConfigVersion: activeVersion, ConfigLoadedAt: loadedAt, ConfigLoadError: loadError,
		WorkerTotal: workerTotal, QueueCapacity: queueCapacity, DatabaseStatus: "ok", RedisStatus: "ok",
		Endpoints: s.probeSnapshot(), GuardMetrics: s.metrics.Snapshot(),
	}
	if hasConfig {
		runtime.KeywordBlockingActive = cfg.KeywordBlockingActive()
		runtime.CBRNBlockingActive = cfg.CBRNBlockingActive()
		runtime.CombinationBlockingActive = cfg.CombinationBlockingActive()
	}
	if s.repo != nil {
		stats, err := s.repo.QueueStats(ctx)
		if err != nil {
			runtime.DatabaseStatus = "error"
			runtime.LastErrorCode = "database_unavailable"
		} else {
			runtime.Queue = stats
		}
	} else {
		runtime.DatabaseStatus = "error"
	}
	if s.payload == nil || s.payload.Ping(ctx) != nil {
		runtime.RedisStatus = "error"
		if runtime.LastErrorCode == "" {
			runtime.LastErrorCode = "payload_store_unavailable"
		}
	}
	activeWorkers, processed, failed, heartbeat, lastProcessed, workerCode, workerMessage := s.runner.Snapshot()
	runtime.WorkerActive, runtime.ProcessedTotal, runtime.FailedTotal = activeWorkers, processed, failed
	if s.metrics != nil {
		auditMetrics := s.metrics.AuditSnapshot()
		runtime.EnqueuedTotal, runtime.DroppedTotal = auditMetrics.Enqueued, auditMetrics.Dropped
	}
	runtime.WorkerHeartbeatAt, runtime.LastProcessedAt = heartbeat, lastProcessed
	if workerCode != "" {
		runtime.LastErrorCode, runtime.LastErrorMessage = workerCode, workerMessage
	}
	if mode != ModeOff || runtime.KeywordBlockingActive || runtime.CombinationBlockingActive {
		runtime.ProcessStatus = "running"
		if loadError != "" || runtime.DatabaseStatus != "ok" || runtime.RedisStatus != "ok" || activeVersion != expected {
			runtime.ProcessStatus = "degraded"
		}
		if heartbeat == nil || s.clock.Now().Sub(*heartbeat) > 10*time.Second {
			runtime.ProcessStatus = "degraded"
		}
	}
	return runtime
}

type ProbeRequest struct {
	Endpoint UpdateEndpoint `json:"endpoint"`
}

func (s *PromptService) Probe(ctx context.Context, request ProbeRequest) ProbeResult {
	started := s.clock.Now()
	endpoint, tokenApplied, err := s.resolveProbeEndpoint(request.Endpoint)
	if err != nil {
		return s.finishProbe(request.Endpoint.ID, started, ProbeResult{Status: "failed", ErrorCode: "endpoint_invalid", Message: "审计节点配置无效"})
	}
	LogInfo(EventProbeStarted, map[string]any{"guard_endpoint_id": endpoint.ID, "status": "started"})
	client, err := NewSecureHTTPClient(endpoint)
	if err != nil {
		return s.finishProbe(endpoint.ID, started, ProbeResult{Status: "failed", ErrorCode: "endpoint_unsafe", Message: "审计节点地址不在允许范围", TokenApplied: tokenApplied})
	}
	modelsURL, _ := ModelsURL(endpoint.BaseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return s.finishProbe(endpoint.ID, started, ProbeResult{Status: "failed", ErrorCode: "probe_request_invalid", Message: "无法创建探测请求", TokenApplied: tokenApplied})
	}
	if endpoint.Token != "" {
		req.Header.Set("Authorization", "Bearer "+endpoint.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		code := "connection_failed"
		var netErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			code = "timeout"
		}
		return s.finishProbe(endpoint.ID, started, ProbeResult{Status: "failed", ErrorCode: code, Message: "无法连接审计节点", Retryable: true, TokenApplied: tokenApplied})
	}
	responseBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxGuardResponseBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return s.finishProbe(endpoint.ID, started, ProbeResult{Status: "failed", ErrorCode: "response_read_failed", Message: "审计节点响应读取失败", HTTPStatus: resp.StatusCode, Retryable: true, TokenApplied: tokenApplied})
	}
	if int64(len(responseBody)) > maxGuardResponseBytes {
		return s.finishProbe(endpoint.ID, started, ProbeResult{Status: "failed", ErrorCode: "response_too_large", Message: "审计节点响应无效", HTTPStatus: resp.StatusCode, TokenApplied: tokenApplied})
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && modelsResponseReady(responseBody, endpoint.Model) {
		return s.finishProbe(endpoint.ID, started, ProbeResult{OK: true, Status: "healthy", Message: "审计节点连接正常", HTTPStatus: resp.StatusCode, TokenApplied: tokenApplied})
	}
	if (resp.StatusCode >= 200 && resp.StatusCode < 300) || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		result, scanErr := s.scanner.Scan(ctx, endpoint, "Hello", AllScannerIDs)
		if scanErr == nil && result != nil {
			return s.finishProbe(endpoint.ID, started, ProbeResult{OK: true, Status: "healthy", Message: "审计节点模型调用正常", HTTPStatus: http.StatusOK, TokenApplied: tokenApplied})
		}
		code, status, retryable := guardErrorCode(scanErr), 0, false
		var guardErr *GuardError
		if errors.As(scanErr, &guardErr) {
			status, retryable = guardErr.HTTPStatus, guardErr.Retryable
		}
		if code == "" {
			code = ErrorCodeInvalidResponse
		}
		return s.finishProbe(endpoint.ID, started, ProbeResult{Status: "failed", ErrorCode: code, Message: "审计节点模型调用失败", HTTPStatus: status, Retryable: retryable, TokenApplied: tokenApplied})
	}
	code, retryable := "probe_http_error", resp.StatusCode == 429 || resp.StatusCode >= 500
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		code = "authentication_failed"
	}
	return s.finishProbe(endpoint.ID, started, ProbeResult{Status: "failed", ErrorCode: code, Message: "审计节点探测失败", HTTPStatus: resp.StatusCode, Retryable: retryable, TokenApplied: tokenApplied})
}

func modelsResponseReady(body []byte, model string) bool {
	var response struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &response) != nil || response.Data == nil {
		return false
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return true
	}
	for _, item := range response.Data {
		if strings.TrimSpace(item.ID) == model {
			return true
		}
	}
	return false
}

func (s *PromptService) resolveProbeEndpoint(input UpdateEndpoint) (ActiveEndpoint, bool, error) {
	baseURL, err := NormalizeBaseURL(input.BaseURL)
	if err != nil {
		return ActiveEndpoint{}, false, err
	}
	token := strings.TrimSpace(input.Token)
	if token == "" {
		if cfg, ok := readOnlyActiveConfig(s.config); ok {
			for _, endpoint := range cfg.Endpoints {
				if endpoint.ID != strings.TrimSpace(input.ID) {
					continue
				}
				// Reuse a stored credential only when the probe targets the same
				// normalized base URL. Otherwise an admin probe could exfiltrate
				// the Guard token to an attacker-controlled HTTPS host.
				if endpoint.BaseURL == baseURL {
					token = endpoint.Token
				}
				break
			}
		}
	}
	model := strings.TrimSpace(input.Model)
	if model == "" {
		model = DefaultGuardModel
	}
	timeout := input.TimeoutMS
	if timeout == 0 {
		timeout = DefaultTimeoutMS
	}
	limit := input.InputLimit
	if limit == 0 {
		limit = DefaultInputLimit
	}
	storage := storageConfig{Enabled: false, Strategy: "priority", WorkerCount: DefaultWorkerCount, QueueCapacity: DefaultQueueCapacity, Scanners: append([]string(nil), AllScannerIDs...), AllGroups: true,
		Endpoints: []StorageEndpoint{{ID: strings.TrimSpace(input.ID), Name: strings.TrimSpace(input.Name), Protocol: "openai_compatible", BaseURL: baseURL, Model: model, TimeoutMS: timeout, InputLimit: limit}}}
	if storage.Endpoints[0].ID == "" {
		storage.Endpoints[0].ID = "probe"
	}
	if storage.Endpoints[0].Name == "" {
		storage.Endpoints[0].Name = "Probe"
	}
	if err := validateStorageConfig(storage); err != nil {
		return ActiveEndpoint{}, false, err
	}
	return ActiveEndpoint{ID: storage.Endpoints[0].ID, Name: storage.Endpoints[0].Name, Protocol: "openai_compatible", BaseURL: baseURL, Model: model, Token: token, TimeoutMS: timeout, InputLimit: limit, Enabled: true}, token != "", nil
}

func (s *PromptService) finishProbe(id string, started time.Time, result ProbeResult) ProbeResult {
	result.CheckedAt = s.clock.Now()
	result.LatencyMS = int(result.CheckedAt.Sub(started).Milliseconds())
	if result.OK {
		LogInfo(EventProbeFinished, map[string]any{"guard_endpoint_id": id, "status": result.Status, "latency_ms": result.LatencyMS, "http_status": result.HTTPStatus})
	} else {
		LogWarn(EventProbeFailed, map[string]any{"guard_endpoint_id": id, "status": result.Status, "latency_ms": result.LatencyMS, "http_status": result.HTTPStatus, "error_code": result.ErrorCode, "retryable": result.Retryable})
	}
	s.probeMu.Lock()
	s.probes[id] = result
	s.probeMu.Unlock()
	return result
}

func (s *PromptService) probeSnapshot() map[string]ProbeResult {
	s.probeMu.RLock()
	defer s.probeMu.RUnlock()
	result := make(map[string]ProbeResult, len(s.probes))
	for id, probe := range s.probes {
		result[id] = probe
	}
	return result
}

func (s *PromptService) ListEvents(ctx context.Context, filter EventFilter, page, pageSize int) (*EventPage, error) {
	result, err := s.repo.ListEvents(ctx, filter, page, pageSize)
	if err != nil || result == nil {
		return result, err
	}
	if err := s.attachEventEnforcement(ctx, result.Items); err != nil {
		return nil, err
	}
	return result, nil
}
func (s *PromptService) GetEvent(ctx context.Context, id int64) (*Event, error) {
	event, err := s.repo.GetEvent(ctx, id)
	if err != nil || event == nil {
		return event, err
	}
	if err := s.attachEventEnforcement(ctx, []*Event{event}); err != nil {
		return nil, err
	}
	return event, nil
}

func (s *PromptService) attachEventEnforcement(ctx context.Context, events []*Event) error {
	reader, ok := s.enforcement.(interface {
		GetEventEnforcement(context.Context, []int64) (map[int64]*EnforcementOutcome, error)
	})
	if !ok || len(events) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(events))
	for _, event := range events {
		if event != nil {
			ids = append(ids, event.ID)
		}
	}
	outcomes, err := reader.GetEventEnforcement(ctx, ids)
	if err != nil {
		return err
	}
	for _, event := range events {
		if event != nil {
			event.Enforcement = outcomes[event.ID]
		}
	}
	return nil
}

func (s *PromptService) UnbanUser(ctx context.Context, userID int64) (*EnforcementOutcome, error) {
	store, ok := s.enforcement.(interface {
		UnbanPromptUser(context.Context, int64) (*EnforcementOutcome, error)
	})
	if !ok {
		return nil, errors.New("prompt enforcement unavailable")
	}
	outcome, err := store.UnbanPromptUser(ctx, userID)
	if err == nil && outcome != nil && outcome.UserChanged && s.authCacheInvalidator != nil {
		s.authCacheInvalidator.InvalidateAuthCacheByUserID(ctx, userID)
	}
	return outcome, err
}

func (s *PromptService) DeleteEvent(ctx context.Context, id int64) (*DeleteResult, error) {
	result, err := s.repo.DeleteEvent(ctx, id)
	if err == nil {
		s.deletePayloads(ctx, result.JobIDs)
	}
	return result, err
}
func (s *PromptService) DeleteEventsByIDs(ctx context.Context, ids []int64) (*DeleteResult, error) {
	result, err := s.repo.DeleteEventsByIDs(ctx, ids)
	if err == nil {
		s.deletePayloads(ctx, result.JobIDs)
	}
	return result, err
}

type deleteClaims struct {
	FilterHash    string    `json:"filter_hash"`
	SnapshotMaxID int64     `json:"snapshot_max_id"`
	AdminID       int64     `json:"admin_id"`
	IssuedAt      time.Time `json:"issued_at"`
	ExpiresAt     time.Time `json:"expires_at"`
}

func (s *PromptService) PreviewDelete(ctx context.Context, filter EventFilter, adminID int64) (*DeletePreview, error) {
	preview, err := s.repo.PreviewDelete(ctx, filter)
	if err != nil {
		return nil, err
	}
	now := s.clock.Now()
	expires := now.Add(5 * time.Minute)
	claimsRaw, _ := json.Marshal(deleteClaims{FilterHash: preview.FilterHash, SnapshotMaxID: preview.SnapshotMaxID, AdminID: adminID, IssuedAt: now, ExpiresAt: expires})
	token, err := s.config.Encrypt(string(claimsRaw))
	if err != nil {
		return nil, err
	}
	preview.ConfirmationToken, preview.ExpiresAt = token, expires
	LogInfo(EventDeletePreviewed, map[string]any{"user_id": adminID, "status": "previewed"})
	return preview, nil
}

type DeleteByFilterRequest struct {
	Filter            EventFilter `json:"filter"`
	SnapshotMaxID     int64       `json:"snapshot_max_id"`
	FilterHash        string      `json:"filter_hash"`
	ConfirmationToken string      `json:"confirmation_token"`
	Confirm           bool        `json:"confirm"`
}

func (s *PromptService) DeleteByFilter(ctx context.Context, request DeleteByFilterRequest, adminID int64) (*DeleteResult, error) {
	if !request.Confirm {
		return nil, errors.New("prompt audit filter delete requires confirm=true")
	}
	plain, err := s.config.Decrypt(strings.TrimSpace(request.ConfirmationToken))
	if err != nil {
		return nil, errors.New("prompt audit confirmation token invalid")
	}
	var claims deleteClaims
	if json.Unmarshal([]byte(plain), &claims) != nil {
		return nil, errors.New("prompt audit confirmation token invalid")
	}
	computed := FilterHash(request.Filter, request.SnapshotMaxID)
	if claims.AdminID != adminID || claims.SnapshotMaxID != request.SnapshotMaxID || claims.FilterHash != request.FilterHash || request.FilterHash != computed || !s.clock.Now().Before(claims.ExpiresAt) {
		return nil, errors.New("prompt audit confirmation token does not match deletion request")
	}
	result, err := s.repo.DeleteEventsByFilter(ctx, request.Filter, request.SnapshotMaxID, 200)
	if err == nil {
		s.deletePayloads(ctx, result.JobIDs)
		LogWarn(EventEventsFilterDeleted, map[string]any{"user_id": adminID, "status": "deleted"})
	}
	return result, err
}

func (s *PromptService) deletePayloads(ctx context.Context, jobIDs []int64) {
	for _, id := range jobIDs {
		_ = s.payload.Delete(ctx, id)
	}
}

func parseTimeQuery(value string) *time.Time {
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(value))
	if err != nil {
		return nil
	}
	parsed = parsed.UTC()
	return &parsed
}
