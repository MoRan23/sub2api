package handler

import (
	"bytes"
	"context"
	"errors"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/webdelegate"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type webToolTurn[T interface{}] interface {
	*service.OpenAIForwardResult | *service.ForwardResult
	AttachWebToolTurns(*service.WebToolDelegation, []T)
}

// Keep the account and the public protocol fixed for every primary turn.
// The caller still owns slot release, upstream failover and usage submission.
func forwardWithWebTools[T webToolTurn[T]](
	h *OpenAIGatewayHandler, c *gin.Context, account *service.Account, key *service.APIKey, subscription *service.UserSubscription,
	protocol webdelegate.Protocol, body []byte, forward func([]byte) (T, error),
) (T, error) {
	if account.Extra[service.WebToolDelegationKey] == nil || h == nil ||
		protocol == webdelegate.Responses && (service.IsOpenAIResponsesCompactPath(c) || service.IsOpenAINativeCompactionV2(c)) {
		return forward(body)
	}
	cfg, err := account.WebToolConfig()
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return forward(body)
	}
	req := webdelegate.Prepare(protocol, body)
	if req == nil {
		return forward(body)
	}
	if req.Disabled {
		return forward(req.Body)
	}
	subject, _ := middleware2.GetAuthSubjectFromContext(c)
	exec := &webExecution{handler: h, key: key, subscription: subscription, primary: account, cfg: cfg,
		subject: subject, parent: uuid.NewString(), inbound: GetInboundEndpoint(c)}
	if err := h.gatewayService.RestoreWebToolBatch(c, key, account, req); err != nil {
		return nil, errors.New("web tool history unavailable")
	}
	return runWebToolTurns(c, req, exec, forward)
}

type webCallBatch struct {
	done map[string]webdelegate.Executed
	uses map[string]int
}

func (b *webCallBatch) execute(ctx context.Context, req *webdelegate.Request, turn *webdelegate.Turn, round int,
	run func(context.Context, webdelegate.Query, int) webdelegate.Result) ([]webdelegate.Executed, string) {
	// Check the entire batch before dispatching a paid call. A duplicated ID
	// in one turn cannot be paired unambiguously with a single tool output.
	if len(turn.Calls) > 64 {
		return nil, "invalid_tool_batch"
	}
	seen := make(map[string]struct{}, len(turn.Calls))
	newCalls := 0
	for _, call := range turn.Calls {
		if !req.Allows(call.Name) {
			return nil, "tool_choice_violation"
		}
		if _, duplicate := seen[call.ID]; duplicate || call.ID == "" {
			return nil, "invalid_tool_batch"
		}
		seen[call.ID] = struct{}{}
		if prev, ok := b.done[call.ID]; ok {
			if prev.Call.Name != call.Name || !bytes.Equal(prev.Call.Args, call.Args) {
				return nil, "conflicting_tool_call"
			}
			continue
		}
		newCalls++
		if len(b.done)+newCalls > 64 {
			return nil, "invalid_tool_batch"
		}
	}
	steps := make([]webdelegate.Executed, 0, len(turn.Calls))
	failure := ""
	for _, call := range turn.Calls {
		if prev, ok := b.done[call.ID]; ok {
			if prev.Result.Error != "" {
				failure = prev.Result.Error
			}
			steps = append(steps, prev)
			continue
		}
		tool := req.Tools[call.Name]
		q, err := webdelegate.BuildQuery(tool, call)
		step := webdelegate.Executed{Call: call}
		switch {
		case ctx.Err() != nil:
			return nil, "cancelled"
		case err != nil:
			step.Result.Error = "invalid_tool_arguments"
		case tool.MaxUses > 0 && b.uses[tool.Name] >= tool.MaxUses:
			step.Result.Error = "max_uses_exceeded"
		case failure != "" && req.Forced:
			step.Result.Error = failure
		default:
			b.uses[tool.Name]++
			step.Result = run(ctx, q, round)
		}
		b.done[call.ID] = step
		steps = append(steps, step)
		if step.Result.Error != "" {
			failure = step.Result.Error
		}
	}
	return steps, failure
}

func runWebToolTurns[T webToolTurn[T]](c *gin.Context, req *webdelegate.Request, e *webExecution, forward func([]byte) (T, error)) (T, error) {
	dst := c.Writer
	session := &webdelegate.Session{Request: req}
	batch := webCallBatch{done: make(map[string]webdelegate.Executed), uses: make(map[string]int)}
	var turns []T
	var detail *service.WebToolDelegation
	finish := func(failure string) (T, error) {
		if len(turns) == 0 {
			return nil, errors.New("web tool request failed")
		}
		if failure != "" {
			detail.Failure = failure
		}
		last := turns[len(turns)-1]
		last.AttachWebToolTurns(detail, turns[:len(turns)-1:len(turns)-1])
		return last, nil
	}
	fail := func(reason string) (T, error) {
		// No failover after a consumed child or a visible stream. Bill completed
		// rounds even when the final continuation failed or the caller left.
		if c.Request.Context().Err() == nil {
			if session.Emit != nil && dst.Written() {
				_ = session.Fail(reason)
			}
			if !dst.Written() {
				envelope := struct {
					Type  string            `json:"type,omitempty"`
					Error map[string]string `json:"error"`
				}{Error: map[string]string{"type": "web_tool_error", "message": reason}}
				if req.Protocol == webdelegate.Messages {
					envelope.Type = "error"
				}
				c.JSON(http.StatusBadGateway, envelope)
			}
		}
		return finish(reason)
	}
	stop := false
	for round := 1; round <= e.cfg.MaxRounds+1; round++ {
		if c.Request.Context().Err() != nil {
			return fail("cancelled")
		}
		w := newWebTurnWriter()
		if req.Stream {
			session.Emit = func(data []byte) error {
				w.header.Set("Content-Type", "text/event-stream")
				if err := w.commit(dst, data); err != nil {
					return err
				}
				dst.Flush()
				return nil
			}
			w.stream = session.NewStream()
		}
		res, forwardErr := func() (T, error) {
			c.Writer = w
			defer func() { c.Writer = dst }()
			return forward(req.Body)
		}()
		if res != nil {
			detail = &service.WebToolDelegation{ParentID: e.parent, Operation: "main", Round: round}
			turns = append(turns, res)
		}
		if forwardErr != nil || w.status >= 300 || service.GetOpsCyberPolicy(c) != nil {
			if round == 1 && w.err == nil {
				if w.body.Len() > 0 {
					_ = w.commit(dst, w.body.Bytes())
				}
				return res, forwardErr
			}
			return fail("model_continuation_failed")
		}
		turn, err := w.readTurn(req)
		if err != nil {
			return fail("invalid_model_response")
		}
		if len(turn.Calls) > 0 && (turn.Failed || stop || round > e.cfg.MaxRounds) {
			return fail("incomplete_tool_call")
		}
		if len(turn.Calls) == 0 && req.Forced && !turn.Failed {
			return fail("required_web_tool_not_called")
		}
		var steps []webdelegate.Executed
		if len(turn.Calls) > 0 {
			if res == nil {
				return fail("missing_model_usage")
			}
			res.AttachWebToolTurns(detail, nil)
			ctx, cancel := context.WithCancel(c.Request.Context())
			func() {
				defer cancel()
				defer webToolKeepalive(ctx, session, cancel)()
				steps, detail.Failure = batch.execute(ctx, req, turn, round, e.execute)
			}()
			if len(steps) == 0 || (detail.Failure != "" && req.Forced) {
				return fail(detail.Failure)
			}
			stop = round == e.cfg.MaxRounds || detail.Failure != ""
			if turn.Mixed() {
				if err := e.handler.gatewayService.StoreWebToolBatch(c, e.key, e.primary, req, turn.External, session.PublicResponseID(turn), steps); err != nil {
					return fail("web_tool_history_unavailable")
				}
			}
		}
		last := len(turn.Calls) == 0 || turn.Mixed()
		response, err := session.Advance(turn, steps, last)
		if err != nil {
			return fail("stream_interrupted")
		}
		if !last {
			req.Continue(turn, steps, stop)
			continue
		}
		if w.streaming() {
			err = w.stream.Finish(response)
		}
		if !w.streaming() {
			err = w.commit(dst, response)
		}
		if round == 1 && len(steps) == 0 {
			return res, err
		}
		if err != nil {
			return finish("client_disconnected")
		}
		return finish("")
	}
	return fail("web_tool_limit_exceeded")
}

func forwardParsedWebTools(h *OpenAIGatewayHandler, c *gin.Context, account *service.Account, key *service.APIKey, sub *service.UserSubscription,
	protocol webdelegate.Protocol, body []byte, parsed *service.ParsedRequest,
	forward func([]byte, *service.ParsedRequest) (*service.ForwardResult, error)) (*service.ForwardResult, error) {
	first := true
	return forwardWithWebTools(h, c, account, key, sub, protocol, body, func(payload []byte) (*service.ForwardResult, error) {
		if parsed == nil || len(body) > 0 && len(payload) > 0 && &body[0] == &payload[0] {
			return forward(payload, parsed)
		}
		clone, err := parsed.CloneForBody(payload)
		if err != nil {
			return nil, err
		}
		if first {
			clone.OnUpstreamAccepted = parsed.OnUpstreamAccepted
			first = false
		}
		c.Set("parsed_request", clone)
		defer c.Set("parsed_request", parsed)
		return forward(payload, clone)
	})
}
