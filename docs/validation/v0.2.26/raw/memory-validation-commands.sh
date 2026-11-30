#!/usr/bin/env bash
# Run from backend in WSL. Shared binaries also serve the protocol/admin checks.
set -euo pipefail
export PATH="/mnt/d/DevCache/go-mod/golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64/bin:$PATH"
export GOEXPERIMENT=greenteagc,jsonv2 GOTOOLCHAIN=local GOMAXPROCS=2
log_dir=../docs/validation/v0.2.26/raw
go test -p 1 ./internal/pkg/requestmodel -count=1 > "$log_dir/memory-requestmodel-unit.log" 2>&1
go test -p 1 -tags=unit -c ./internal/service -o /tmp/sub2-merge026-current-service.test > "$log_dir/memory-service-compile.log" 2>&1
go test -p 1 -tags=unit -c ./internal/handler -o /tmp/sub2-merge026-current-handler.test > "$log_dir/memory-handler-compile.log" 2>&1
/tmp/sub2-merge026-current-service.test -test.run='Test(ContentModeration|ExtractContentModerationInput_AnthropicURLImageSources|CompactionNormalization|CompactionTriggerOrderFastPath|OpenAICompactKeepalive|StopOpenAICompactSSEKeepaliveCommitted|OpenAINativeStreamKeepaliveThenFailover)' -test.count=1 -test.v > "$log_dir/memory-service-unit.log" 2>&1
/tmp/sub2-merge026-current-handler.test -test.run='Test(GatewayMessagesStickyWritebackAfterForward|OpenAIGatewayHandlerResponsesPassthroughKeepaliveFailoverAcrossAttempts)' -test.count=1 -test.v > "$log_dir/memory-handler-unit.log" 2>&1
go test -p 1 -tags=unit ./internal/repository -run '^TestGatewayCacheCompareAndBindSessionAccountID$' -count=1 -v > "$log_dir/memory-sticky-repository-unit.log" 2>&1
go test -p 1 -tags=unit -race -c ./internal/service -o /tmp/sub2-merge026-current-service-race.test > "$log_dir/memory-service-race-compile.log" 2>&1
/tmp/sub2-merge026-current-service-race.test -test.run='Test(ContentModerationQueue|ContentModerationDequeue|ContentModerationAuditOnly_FreezesRequestConfig|ContentModerationAuditOnlyReminderEvidenceIsBounded|ExtractContentModerationInput_AnthropicURLImageSources|OpenAICompactKeepaliveAdjustedWrittenSize|StopOpenAICompactSSEKeepaliveCommitted)' -test.count=1 -test.v > "$log_dir/memory-service-race.log" 2>&1
