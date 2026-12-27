package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

type codexTelemetryHTTPContextKey struct{}
type codexTelemetryHTTPResponseKey struct{}

// Only ordinary inference entry points opt into telemetry. Keep the caller's
// lifetime separate from the detached context used by the inference transport.
func markCodexTelemetryHTTPRequest(request *http.Request, caller context.Context) *http.Request {
	if request == nil || caller == nil {
		return request
	}
	return request.WithContext(context.WithValue(request.Context(), codexTelemetryHTTPContextKey{}, caller))
}

func (s *OpenAIGatewayService) beginCodexTelemetryHTTPRequest(request *http.Request, proxyURL string, account *Account) *CodexTelemetryAttempt {
	if s == nil || !s.codexTelemetry.Enabled() || account == nil || !account.IsOpenAIOAuth() || request == nil || request.GetBody == nil || request.URL == nil || !strings.HasSuffix(strings.TrimRight(request.URL.Path, "/"), "/responses") {
		return nil
	}
	caller, ok := request.Context().Value(codexTelemetryHTTPContextKey{}).(context.Context)
	if !ok {
		return nil
	}
	// Borrow the finalizer's immutable wire snapshot for this synchronous
	// projection. Compatibility requests still use a separate reader; neither
	// path consumes the inference body. Begin retains only extracted metadata.
	body, err := readOpenAIUpstreamRequestBodySnapshot(request)
	if err != nil {
		return nil
	}
	snapshot, _ := caller.Value(codexTelemetryGatewayContextKey{}).(codexTelemetryGatewaySnapshot)
	if snapshot.remoteV2 && compactionTriggerIsLastInputItem(body) {
		// Compactions have no user turn and no analytics payload. Only keep
		// the account and model for the local delivery record.
		service := s.codexTelemetry
		service.mu.Lock()
		defer service.mu.Unlock()
		if !service.enabledLocked() || !service.observationEnabled {
			return nil
		}
		service.nextAttempt++
		service.counters.Attempts++
		profile := codexTelemetryProfile{
			client: codexTelemetryClient{localID: account.ID, name: account.Name},
			model:  strings.Clone(gjson.GetBytes(body, "model").String()), source: "observed", attemptCount: 1,
		}
		entry := service.newObservationLocked(profile, service.nextAttempt, "remote_compaction_v2", []string{"remote_compaction_v2"}, 0)
		entry.Status = "in_flight"
		return &CodexTelemetryAttempt{service: service, id: service.nextAttempt, httpObservation: entry}
	}
	return s.beginCodexTelemetryFromWire(caller, account, request.Header, body, proxyURL, false)
}

// Local observations never increment telemetry queue or delivery counters.
// Remote V2 is local-only and owns no persisted sampling reservation.
func (a *CodexTelemetryAttempt) finishHTTPObservation(result CodexTelemetryResult) bool {
	entry := a.httpObservation
	if entry == nil {
		return false
	}
	a.service.mu.Lock()
	defer a.service.mu.Unlock()
	entry.Status, entry.UpdatedAt = "observed", time.Now()
	entry.HTTPStatus, entry.ResponseStatus, entry.DeliveryStatus = result.HTTPStatus, result.Status, result.DeliveryStatus
	return entry.Type == "remote_compaction_v2"
}

type codexTelemetryHTTPAttempt interface {
	Finish(CodexTelemetryResult)
	Retry(CodexTelemetryResult)
}

func observeCodexTelemetryHTTPResponse(attempt codexTelemetryHTTPAttempt, response *http.Response, sendErr error) {
	if attempt == nil {
		return
	}
	status := 0
	if response != nil {
		status = response.StatusCode
	}
	if sendErr != nil || response == nil || status < 200 || status >= 300 {
		attempt.Retry(CodexTelemetryResult{Status: "failed", DeliveryStatus: "incomplete", HTTPStatus: status, FinishedAt: time.Now()})
		return
	}
	if response.Body == nil {
		attempt.Retry(CodexTelemetryResult{Status: "incomplete", DeliveryStatus: "incomplete", HTTPStatus: status, FinishedAt: time.Now()})
		return
	}
	collector := &codexTelemetryHTTPCollector{attempt: attempt, status: status}
	request := response.Request
	if request == nil {
		request = &http.Request{}
	}
	response.Request = request.WithContext(context.WithValue(request.Context(), codexTelemetryHTTPResponseKey{}, collector))
	response.Body = &codexTelemetryHTTPBody{ReadCloser: response.Body, collector: collector}
}

type codexTelemetryHTTPBody struct {
	io.ReadCloser
	collector *codexTelemetryHTTPCollector
}

func (b *codexTelemetryHTTPBody) Close() error {
	err := b.ReadCloser.Close()
	b.collector.close()
	return err
}

// The existing gateway SSE/JSON parsers call this before any model/tool rewrite.
// No second parser, reader goroutine, body buffering, or response limit is added.
func observeCodexTelemetryHTTPPayload(response *http.Response, payload []byte, eventType string) {
	observeOpenAIHTTPResponseEvidencePayload(response, payload)
	if response == nil || response.Request == nil {
		return
	}
	collector, _ := response.Request.Context().Value(codexTelemetryHTTPResponseKey{}).(*codexTelemetryHTTPCollector)
	if collector != nil {
		collector.observe(payload, eventType)
	}
}

// The gateway may reject an otherwise completed response (for example an empty
// answer eligible for failover). Commit only after its existing parser returns.
func completeCodexTelemetryHTTPResponse(response *http.Response, parseErr error) {
	completeCodexTelemetryHTTPStream(response, parseErr, false)
}

func completeCodexTelemetryHTTPStream(response *http.Response, parseErr error, disconnected bool) {
	if response == nil || response.Request == nil {
		return
	}
	collector, _ := response.Request.Context().Value(codexTelemetryHTTPResponseKey{}).(*codexTelemetryHTTPCollector)
	if collector != nil {
		collector.complete(parseErr, disconnected)
	}
}

func beginCodexTelemetryHTTPParsing(response *http.Response) {
	if response == nil || response.Request == nil {
		return
	}
	collector, _ := response.Request.Context().Value(codexTelemetryHTTPResponseKey{}).(*codexTelemetryHTTPCollector)
	if collector != nil {
		collector.mu.Lock()
		collector.parsing = true
		collector.mu.Unlock()
	}
}

func observeCodexTelemetryHTTPBody(response *http.Response, body []byte) {
	if response == nil || response.Request == nil {
		return
	}
	if bodyHasSSEFraming(body) {
		forEachOpenAISSEFrame(string(body), func(eventType string, payload []byte) {
			observeCodexTelemetryHTTPPayload(response, payload, eventType)
		})
		return
	}
	observeCodexTelemetryHTTPPayload(response, body, "")
}

type codexTelemetryHTTPCollector struct {
	remoteV2Delivered bool
	mu                sync.Mutex
	attempt           codexTelemetryHTTPAttempt
	status            int
	done              bool
	parsing           bool
	stream            codexTelemetryStream
}

func confirmCodexHTTPCompactionDelivery(resp *http.Response, delivery *openAICodexCompactionDelivery) {
	if resp == nil || resp.Request == nil || !delivery.ValidForMode(CodexCompactionModeRemoteV2) {
		return
	}
	collector, _ := resp.Request.Context().Value(codexTelemetryHTTPResponseKey{}).(*codexTelemetryHTTPCollector)
	if collector != nil {
		collector.mu.Lock()
		collector.remoteV2Delivered = true
		collector.mu.Unlock()
	}
}

func (c *codexTelemetryHTTPCollector) observe(payload []byte, eventType string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return
	}
	// These callbacks run after the existing parser. They cannot measure the
	// precise wait for an SSE event without including buffering/downstream work;
	// leave that optional metric absent instead of reporting a false duration.
	c.stream.observe(payload, eventType, time.Now(), -1)
}

func (c *codexTelemetryHTTPCollector) complete(parseErr error, disconnected bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return
	}
	c.done = true
	result := c.stream.result
	result.HTTPStatus = c.status
	if result.FinishedAt.IsZero() {
		result.FinishedAt = time.Now()
	}
	result.DeliveryStatus = "incomplete"
	if !disconnected && parseErr == nil && result.Status != "" {
		result.DeliveryStatus = "delivered"
	}
	if !disconnected && parseErr != nil {
		result.DeliveryStatus = "rejected"
	}
	if errors.Is(parseErr, errOpenAIReasoningOnly) {
		result.Status = "incomplete"
	}
	if a, ok := c.attempt.(*CodexTelemetryAttempt); ok && a.httpObservation != nil && a.httpObservation.Type == "remote_compaction_v2" &&
		!c.remoteV2Delivered && result.Status == "completed" {
		result.Status, result.DeliveryStatus = "incomplete", "incomplete"
	}
	if result.DeliveryStatus == "delivered" && result.Status == "completed" {
		c.attempt.Finish(result)
		return
	}
	if result.Status == "" {
		result.Status = "incomplete"
	}
	c.attempt.Retry(result)
}

func (c *codexTelemetryHTTPCollector) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return
	}
	if c.parsing || c.stream.result.Status != "" {
		// A parser can close the body before returning its acceptance decision.
		return
	}
	c.done = true
	result := c.stream.result
	if result.Status == "" {
		result.Status = "incomplete"
	}
	result.HTTPStatus, result.DeliveryStatus, result.FinishedAt = c.status, "incomplete", time.Now()
	c.attempt.Retry(result)
}
