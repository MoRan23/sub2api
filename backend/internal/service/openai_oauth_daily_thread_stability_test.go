package service

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func dailyThreadStabilityBody(t *testing.T, session, thread, parent, fork string) []byte {
	t.Helper()
	metadata := map[string]any{
		"session_id": session, "thread_id": thread,
		"turn_id": uuid.Must(uuid.NewV7()).String(),
	}
	if parent != "" {
		metadata["parent_thread_id"] = parent
	}
	if fork != "" {
		metadata["forked_from_thread_id"] = fork
	}
	nested, err := json.Marshal(metadata)
	require.NoError(t, err)
	body, err := json.Marshal(map[string]any{
		"model": "gpt-5.4", "stream": true, "input": "next turn",
		"client_metadata": map[string]any{
			"session_id": session, "thread_id": thread, openAIWSTurnMetadataHeader: string(nested),
		},
	})
	require.NoError(t, err)
	return body
}

// Each materialization uses a new HTTP request context and a different turn ID.
// Checking the projected carriers prevents a stable plan from hiding a second
// identity allocation during final wire construction.
func dailyThreadStabilityResolve(t *testing.T, svc *OpenAIGatewayService, account *Account, apiKeyID int64, session, thread, parent, fork string) OpenAICodexTurnIdentity {
	t.Helper()
	body := dailyThreadStabilityBody(t, session, thread, parent, fork)
	return dailyThreadStabilityResolveBody(t, svc, account, apiKeyID, body)
}

func dailyThreadStabilityResolveBody(t *testing.T, svc *OpenAIGatewayService, account *Account, apiKeyID int64, body []byte) OpenAICodexTurnIdentity {
	t.Helper()
	c := newOutboundIdentityTestContext(t, nil)
	c.Set("api_key", &APIKey{ID: apiKeyID})
	setOpenAIClientRequestedStream(c, true)
	plan, err := svc.ResolveOpenAIOAuthIdentityPlan(context.Background(), c, account,
		CaptureOpenAIOAuthIdentity(c, body, ""),
		OpenAIOAuthIdentityPlanOptions{TurnIdentityEnabled: true, InstallationPolicy: OpenAIOAuthInstallationPreserve})
	require.NoError(t, err)
	plan, err = FinalizeOpenAICodexWirePlan(plan, "turn", CodexModelCapabilities{})
	require.NoError(t, err)
	headers := make(http.Header)
	outbound, err := ApplyOpenAIOAuthIdentityPlan(headers, body, plan)
	require.NoError(t, err)
	identity := plan.TurnIdentity
	require.NoError(t, ValidateOpenAICodexTurnIdentity(identity))
	if svc.oauthDailySessionRotationEnabled(context.Background()) {
		require.False(t, IsNewOpenAICodexSession(c, identity.SessionID), "allocating a thread must not mark the existing pool root as newly created")
	}
	for _, carrier := range []string{headers.Get(openAIWSTurnMetadataHeader), gjson.GetBytes(outbound, "client_metadata.x-codex-turn-metadata").String()} {
		require.Equal(t, identity.SessionID, gjson.Get(carrier, "session_id").String())
		require.Equal(t, identity.ThreadID, gjson.Get(carrier, "thread_id").String())
		require.Equal(t, identity.ParentThreadID, gjson.Get(carrier, "parent_thread_id").String())
		require.Equal(t, identity.ForkedFromThreadID, gjson.Get(carrier, "forked_from_thread_id").String())
	}
	return identity
}

func withDailyThreadStabilityStores(t *testing.T, daily bool, run func(*testing.T, *OpenAIGatewayService, *Account)) {
	t.Helper()
	for _, name := range []string{"local fallback", "primary store"} {
		t.Run(name, func(t *testing.T) {
			resetProcessCodexIdentityStore(t)
			svc, account := guardianIdentityService(t, daily)
			if name == "primary store" {
				svc.cache = &outboundIdentityGatewayCacheStub{}
			}
			run(t, svc, account)
		})
	}
}

func TestOAuthDailyThreadStabilityRepeatedHTTPMainThread(t *testing.T) {
	withDailyThreadStabilityStores(t, true, func(t *testing.T, svc *OpenAIGatewayService, account *Account) {
		session := uuid.Must(uuid.NewV7()).String()
		root := svc.oauthDailySessionRepo.(*fakeOAuthDailyAffinityRepository).affinity.StreamSessionID
		first := dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", "")
		require.Equal(t, root, first.SessionID)
		require.NotEqual(t, root, first.ThreadID)
		require.Empty(t, first.ParentThreadID)
		require.Equal(t, OpenAICodexTurnRelationIndependent, first.Relation)
		for range 4 {
			next := dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", "")
			require.Equal(t, first, next, "new HTTP turns must reuse the same independent thread")
		}
	})
}

func TestOAuthDailyThreadStabilityRealSubthreadsKeepMappedLineage(t *testing.T) {
	withDailyThreadStabilityStores(t, true, func(t *testing.T, svc *OpenAIGatewayService, account *Account) {
		session, thread := uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String()
		main := dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", "")
		child := dailyThreadStabilityResolve(t, svc, account, 9972, session, thread, session, session)
		require.Equal(t, main.SessionID, child.SessionID)
		require.NotEqual(t, main.ThreadID, child.ThreadID)
		require.Equal(t, main.ThreadID, child.ParentThreadID, "a real child's parent is the materialized logical main thread")
		require.Equal(t, main.ThreadID, child.ForkedFromThreadID)
		for range 3 {
			require.Equal(t, child, dailyThreadStabilityResolve(t, svc, account, 9972, session, thread, session, session))
		}
		grandchildKey := uuid.Must(uuid.NewV7()).String()
		grandchild := dailyThreadStabilityResolve(t, svc, account, 9972, session, grandchildKey, thread, thread)
		require.Equal(t, child.ThreadID, grandchild.ParentThreadID)
		require.Equal(t, child.ThreadID, grandchild.ForkedFromThreadID)
		require.NotEqual(t, child.ThreadID, grandchild.ThreadID)
		require.Equal(t, grandchild, dailyThreadStabilityResolve(t, svc, account, 9972, session, grandchildKey, thread, thread))
		require.Equal(t, main, dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", ""))
	})
}

func TestOAuthDailyTurnLineageFollowsRealParentOnly(t *testing.T) {
	withDailyThreadStabilityStores(t, true, func(t *testing.T, svc *OpenAIGatewayService, account *Account) {
		session := uuid.NewString()
		main := dailyThreadStabilityBody(t, session, session, "", "")
		parentPlan, header, _ := guardianResolvePlan(t, svc, account, 9972, main)
		parentMeta := gjson.Parse(header.Get(openAIWSTurnMetadataHeader))
		turn := parentMeta.Get("turn_id").String()
		require.NotEmpty(t, turn)
		require.Equal(t, turn, parentMeta.Get("root_turn_id").String())
		require.False(t, parentMeta.Get("parent_thread_id").Exists())

		child := dailyThreadStabilityBody(t, session, uuid.NewString(), session, "")
		const path = "client_metadata.x-codex-turn-metadata"
		metadata, err := sjson.Set(gjson.GetBytes(child, path).String(), "parent_turn_id", turn)
		require.NoError(t, err)
		metadata, err = sjson.Set(metadata, "root_turn_id", turn)
		require.NoError(t, err)
		child, err = sjson.SetBytes(child, path, metadata)
		require.NoError(t, err)
		_, header, out := guardianResolvePlan(t, svc, account, 9972, child)
		for _, carrier := range []string{header.Get(openAIWSTurnMetadataHeader), gjson.GetBytes(out, path).String()} {
			require.Equal(t, parentPlan.TurnIdentity.ThreadID, gjson.Get(carrier, "parent_thread_id").String())
			require.Equal(t, turn, gjson.Get(carrier, "parent_turn_id").String())
			require.Equal(t, turn, gjson.Get(carrier, "root_turn_id").String())
			require.NotEqual(t, turn, gjson.Get(carrier, "turn_id").String())
			require.False(t, gjson.Get(carrier, "forked_from_thread_id").Exists())
		}
	})
}

func TestOAuthDailyThreadStabilityIsolatesAPIKeyAccountAndLogicalSession(t *testing.T) {
	withDailyThreadStabilityStores(t, true, func(t *testing.T, svc *OpenAIGatewayService, account *Account) {
		session := uuid.Must(uuid.NewV7()).String()
		first := dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", "")
		otherKey := dailyThreadStabilityResolve(t, svc, account, 9973, session, session, "", "")
		otherAccount := *account
		otherAccount.ID++
		otherOwner := dailyThreadStabilityResolve(t, svc, &otherAccount, 9972, session, session, "", "")
		otherSession := uuid.Must(uuid.NewV7()).String()
		otherLogical := dailyThreadStabilityResolve(t, svc, account, 9972, otherSession, otherSession, "", "")
		// This fixture intentionally returns the same pooled root for every lookup;
		// the child mapping must still retain all ownership and logical boundaries.
		seen := map[string]bool{}
		for _, identity := range []OpenAICodexTurnIdentity{first, otherKey, otherOwner, otherLogical} {
			require.Equal(t, first.SessionID, identity.SessionID)
			require.False(t, seen[identity.ThreadID], "different ownership/logical tuples must not share a child")
			seen[identity.ThreadID] = true
		}
		require.Equal(t, first, dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", ""))
		require.Equal(t, otherKey, dailyThreadStabilityResolve(t, svc, account, 9973, session, session, "", ""))
		require.Equal(t, otherOwner, dailyThreadStabilityResolve(t, svc, &otherAccount, 9972, session, session, "", ""))
		require.Equal(t, otherLogical, dailyThreadStabilityResolve(t, svc, account, 9972, otherSession, otherSession, "", ""))
	})
}

func TestOAuthDailyThreadStabilityScopesChildrenToResolvedDailyRoot(t *testing.T) {
	withDailyThreadStabilityStores(t, true, func(t *testing.T, svc *OpenAIGatewayService, account *Account) {
		session, thread := uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String()
		repo := svc.oauthDailySessionRepo.(*fakeOAuthDailyAffinityRepository)
		original := repo.affinity
		firstMain := dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", "")
		firstChild := dailyThreadStabilityResolve(t, svc, account, 9972, session, thread, session, session)
		// Simulate the repository choosing the next day's pool, without depending
		// on wall-clock midnight or resetting the process's identity store.
		repo.affinity.StreamSessionID = uuid.Must(uuid.NewV7()).String()
		repo.affinity.BusinessDate = OAuthDailyBusinessDate(time.Now().Add(24 * time.Hour))
		repo.affinity.Generation = uuid.Must(uuid.NewV7()).String()
		secondMain := dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", "")
		secondChild := dailyThreadStabilityResolve(t, svc, account, 9972, session, thread, session, session)
		require.Equal(t, firstMain, secondMain)
		require.Equal(t, firstChild, secondChild)
		newChild := dailyThreadStabilityResolve(t, svc, account, 9972, session, uuid.NewString(), thread, "")
		require.Equal(t, firstMain.SessionID, newChild.SessionID)
		require.Equal(t, firstChild.ThreadID, newChild.ParentThreadID)
		require.Empty(t, newChild.ForkedFromThreadID)
		newMain := dailyThreadStabilityResolve(t, svc, account, 9972, "fresh", "fresh", "", "")
		require.Equal(t, repo.affinity.StreamSessionID, newMain.SessionID)
		require.Equal(t, secondMain.ThreadID, secondChild.ParentThreadID)
		require.Equal(t, secondMain.ThreadID, secondChild.ForkedFromThreadID)
		require.Equal(t, secondMain, dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", ""))
		require.Equal(t, secondChild, dailyThreadStabilityResolve(t, svc, account, 9972, session, thread, session, session))
		// Resolving an earlier frozen daily root must not collide with the next
		// day's session entry or replace its already materialized child mappings.
		repo.affinity = original
		require.Equal(t, firstMain, dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", ""))
		require.Equal(t, firstChild, dailyThreadStabilityResolve(t, svc, account, 9972, session, thread, session, session))
	})
}

func TestOAuthDailyThreadStabilityDisabledPreservesLegacyRootAndThreads(t *testing.T) {
	withDailyThreadStabilityStores(t, false, func(t *testing.T, svc *OpenAIGatewayService, account *Account) {
		session, thread := uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String()
		main := dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", "")
		require.Equal(t, OpenAICodexTurnRelationRoot, main.Relation)
		require.Equal(t, main.SessionID, main.ThreadID)
		require.Empty(t, main.ParentThreadID)
		require.NotEqual(t, svc.oauthDailySessionRepo.(*fakeOAuthDailyAffinityRepository).affinity.StreamSessionID, main.SessionID)
		child := dailyThreadStabilityResolve(t, svc, account, 9972, session, thread, session, session)
		require.Equal(t, main.SessionID, child.SessionID)
		require.Equal(t, main.ThreadID, child.ParentThreadID)
		require.Equal(t, main.ThreadID, child.ForkedFromThreadID)
		for range 3 {
			require.Equal(t, main, dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", ""))
			require.Equal(t, child, dailyThreadStabilityResolve(t, svc, account, 9972, session, thread, session, session))
		}
	})
}

func TestOAuthDailyThreadStabilityWithoutClientIdentity(t *testing.T) {
	withDailyThreadStabilityStores(t, true, func(t *testing.T, svc *OpenAIGatewayService, account *Account) {
		// Neither the headers nor the body contain session/thread/installation IDs.
		body := []byte(`{"model":"gpt-5.4","stream":true,"input":"first request"}`)
		first := dailyThreadStabilityResolveBody(t, svc, account, 9972, body)
		require.Equal(t, svc.oauthDailySessionRepo.(*fakeOAuthDailyAffinityRepository).affinity.StreamSessionID, first.SessionID)
		require.Empty(t, first.ParentThreadID)
		nextBody := []byte(`{"model":"gpt-5.4","stream":true,"input":"another request"}`)
		next := dailyThreadStabilityResolveBody(t, svc, account, 9972, nextBody)
		require.Equal(t, first.SessionID, next.SessionID)
		require.NotEqual(t, first.ThreadID, next.ThreadID)
		otherKey := dailyThreadStabilityResolveBody(t, svc, account, 9973, nextBody)
		require.NotEqual(t, first.ThreadID, otherKey.ThreadID)
		shared := []byte(`{"model":"gpt-5.4","stream":true,"input":"hello","prompt_cache_key":"shared","client_metadata":{"x-codex-installation-id":"017e3722-0457-7123-8456-123456789abc"}}`)
		a := dailyThreadStabilityResolveBody(t, svc, account, 9972, shared)
		b := dailyThreadStabilityResolveBody(t, svc, account, 9972, shared)
		require.NotEqual(t, a.ThreadID, b.ThreadID)
	})
}

func TestOAuthDailyThreadStabilityConcurrentHTTPMaterialization(t *testing.T) {
	withDailyThreadStabilityStores(t, true, func(t *testing.T, svc *OpenAIGatewayService, account *Account) {
		const requestCount = 24
		session := uuid.Must(uuid.NewV7()).String()
		contexts := make([]*gin.Context, requestCount)
		bodies := make([][]byte, requestCount)
		for i := range requestCount {
			bodies[i] = dailyThreadStabilityBody(t, session, session, "", "")
			contexts[i] = newOutboundIdentityTestContext(t, nil)
			contexts[i].Set("api_key", &APIKey{ID: 9972})
			setOpenAIClientRequestedStream(contexts[i], true)
		}
		type result struct {
			identity OpenAICodexTurnIdentity
			newRoot  bool
			err      error
		}
		results := make(chan result, requestCount)
		start := make(chan struct{})
		for i := range requestCount {
			go func() {
				<-start
				c := contexts[i]
				plan, err := svc.ResolveOpenAIOAuthIdentityPlan(context.Background(), c, account,
					CaptureOpenAIOAuthIdentity(c, bodies[i], ""),
					OpenAIOAuthIdentityPlanOptions{TurnIdentityEnabled: true, InstallationPolicy: OpenAIOAuthInstallationPreserve})
				results <- result{identity: plan.TurnIdentity, newRoot: IsNewOpenAICodexSession(c, plan.TurnIdentity.SessionID), err: err}
			}()
		}
		close(start)
		var first OpenAICodexTurnIdentity
		for i := range requestCount {
			result := <-results
			require.NoError(t, result.err)
			require.NoError(t, ValidateOpenAICodexTurnIdentity(result.identity))
			require.False(t, result.newRoot)
			if i == 0 {
				first = result.identity
			}
			require.Equal(t, first, result.identity, "competing requests must use the single store winner")
		}
		require.Equal(t, first, dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", ""))
	})
}

func TestOAuthDailyThreadExpiresAfterSevenIdleDays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetProcessCodexIdentityStore(t)
		svc, account := guardianIdentityService(t, true)
		repo := svc.oauthDailySessionRepo.(*fakeOAuthDailyAffinityRepository)
		main := dailyThreadStabilityResolve(t, svc, account, 9972, "a", "a", "", "")
		time.Sleep(6 * 24 * time.Hour)
		repo.affinity.StreamSessionID = uuid.Must(uuid.NewV7()).String()
		repo.affinity.BusinessDate = OAuthDailyBusinessDate(time.Now())
		child := dailyThreadStabilityResolve(t, svc, account, 9972, "a", "b", "a", "")
		require.Equal(t, main.ThreadID, child.ParentThreadID)
		time.Sleep(168*time.Hour - time.Second)
		require.Equal(t, main, dailyThreadStabilityResolve(t, svc, account, 9972, "a", "a", "", ""))
		time.Sleep(168 * time.Hour)
		repo.affinity.StreamSessionID = uuid.Must(uuid.NewV7()).String()
		repo.affinity.BusinessDate = OAuthDailyBusinessDate(time.Now())
		fresh := dailyThreadStabilityResolve(t, svc, account, 9972, "a", "a", "", "")
		require.Equal(t, repo.affinity.StreamSessionID, fresh.SessionID)
		require.NotEqual(t, main.ThreadID, fresh.ThreadID)
	})
}

func TestOAuthDailyThreadPromotesAfterStoreRecovery(t *testing.T) {
	resetProcessCodexIdentityStore(t)
	svc, account := guardianIdentityService(t, true)
	cache := &outboundIdentityGatewayCacheStub{fail: true}
	svc.cache = cache
	first := dailyThreadStabilityResolve(t, svc, account, 9972, "a", "a", "", "")
	repo := svc.oauthDailySessionRepo.(*fakeOAuthDailyAffinityRepository)
	repo.affinity.StreamSessionID = uuid.Must(uuid.NewV7()).String()
	repo.affinity.BusinessDate = OAuthDailyBusinessDate(time.Now().Add(24 * time.Hour))
	cache.fail = false
	require.Equal(t, first, dailyThreadStabilityResolve(t, svc, account, 9972, "a", "a", "", ""))
	processOpenAICodexTurnIdentityStore = newOpenAICodexIdentityLocalStore()
	require.Equal(t, first, dailyThreadStabilityResolve(t, svc, account, 9972, "a", "a", "", ""))
	cache.fail = true
	require.Equal(t, first, dailyThreadStabilityResolve(t, svc, account, 9972, "a", "a", "", ""))
}

func TestOAuthDailyThreadStabilityPrimaryStoreSurvivesLocalReset(t *testing.T) {
	resetProcessCodexIdentityStore(t)
	svc, account := guardianIdentityService(t, true)
	cache := &outboundIdentityGatewayCacheStub{}
	svc.cache = cache
	session, thread := uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String()
	main := dailyThreadStabilityResolve(t, svc, account, 9972, session, session, "", "")
	child := dailyThreadStabilityResolve(t, svc, account, 9972, session, thread, session, session)
	processOpenAICodexTurnIdentityStore = newOpenAICodexIdentityLocalStore()
	otherService, _ := guardianIdentityService(t, true)
	otherService.cache = cache
	otherService.oauthDailySessionRepo = svc.oauthDailySessionRepo
	// Resolve the child first, as another gateway process can receive a subagent
	// before it receives the corresponding main thread's next turn.
	require.Equal(t, child, dailyThreadStabilityResolve(t, otherService, account, 9972, session, thread, session, session))
	require.Equal(t, main, dailyThreadStabilityResolve(t, otherService, account, 9972, session, session, "", ""))
}

func TestOAuthDailySyncIngressUsesSSEUpstream(t *testing.T) {
	const responses = `{"model":"gpt-5.4","stream":false,"input":"hello"}`
	for _, test := range []struct{ name, path, body string }{
		{"responses", "/v1/responses", responses},
		{"passthrough", "/v1/responses", responses},
		{"chat", "/v1/chat/completions", `{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":false}`},
		{"messages", "/v1/messages", `{"model":"claude-sonnet-4-5","max_tokens":16,"messages":[{"role":"user","content":"hello"}],"stream":false}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			resetProcessCodexIdentityStore(t)
			upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_sync", "gpt-5.4")}
			svc, _ := newOpenAIIdentityPathService(t, true, upstream)
			daily, _ := guardianIdentityService(t, true)
			svc.settingService = daily.settingService
			svc.oauthDailySessionRepo = daily.oauthDailySessionRepo
			account := newOpenAIIdentityPathOAuthAccount(9971)
			if test.name == "passthrough" {
				require.NoError(t, json.Unmarshal([]byte(`{"openai_passthrough":true}`), &account.Extra))
			}
			svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
			body := []byte(test.body)
			c, recorder := newOpenAIIdentityPathContext(t, test.path, body, 9972)
			c.Request.Header.Set("session-id", uuid.Must(uuid.NewV7()).String())
			ctx := context.Background()
			var err error
			switch test.name {
			case "chat":
				_, err = svc.ForwardAsChatCompletions(ctx, c, account, body, "compat-path-key", "gpt-5.4")
			case "messages":
				_, err = svc.ForwardAsAnthropic(ctx, c, account, body, "compat-path-key", "gpt-5.4")
			default:
				_, err = svc.Forward(ctx, c, account, body)
			}
			require.NoError(t, err)
			require.Len(t, upstream.bodies, 1)
			wireBody := upstream.decodedBody(t, 0)
			require.Equal(t, "text/event-stream", upstream.lastReq.Header.Get("Accept"))
			require.Equal(t, gjson.True, gjson.GetBytes(wireBody, "stream").Type)
			pair := requireOpenAIIdentityPathPair(t, upstream.lastReq.Header, wireBody)
			require.Equal(t, daily.oauthDailySessionRepo.(*fakeOAuthDailyAffinityRepository).pool.SyncSessionID, pair.SessionID)
			require.NotEqual(t, pair.SessionID, pair.ThreadID)
			require.Empty(t, upstream.lastReq.Header.Get("x-codex-parent-thread-id"))
			require.Equal(t, http.StatusOK, recorder.Code)
			require.True(t, json.Valid(recorder.Body.Bytes()), "expected a single JSON response, got %s", recorder.Body)
		})
	}
}

func TestOAuthDailyThreadStabilityForwardObservesOneThreadAcrossHTTPRequests(t *testing.T) {
	resetProcessCodexIdentityStore(t)
	enableOpenAIIdentityPathFingerprintObservation(t)
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		openAICompatSSECompletedResponse("resp_daily_stable_first", "gpt-5.4"),
		openAICompatSSECompletedResponse("resp_daily_stable_second", "gpt-5.4"),
	}}
	svc, _ := newOpenAIIdentityPathService(t, true, upstream)
	daily, _ := guardianIdentityService(t, true)
	svc.settingService = daily.settingService
	svc.oauthDailySessionRepo = daily.oauthDailySessionRepo
	account := newOpenAIIdentityPathOAuthAccount(9971)
	session := uuid.Must(uuid.NewV7()).String()
	repo := svc.oauthDailySessionRepo.(*fakeOAuthDailyAffinityRepository)
	original := repo.affinity
	var first OpenAIOutboundSessionIdentity
	for i := range 2 {
		body := dailyThreadStabilityBody(t, session, session, "", "")
		if i == 1 {
			repo.affinity.StreamSessionID = uuid.Must(uuid.NewV7()).String()
			repo.affinity.BusinessDate = OAuthDailyBusinessDate(time.Now().Add(24 * time.Hour))
			history := []byte(`[{"type":"function_call","namespace":"collaboration","name":"spawn_agent","call_id":"call_001","arguments":"{}"},{"type":"function_call_output","call_id":"call_001","output":"ok"}]`)
			var err error
			body, err = sjson.SetRawBytes(body, "input", history)
			require.NoError(t, err)
		}
		c, _ := newOpenAIIdentityPathContext(t, "/v1/responses", body, 9972)
		result, err := svc.Forward(context.Background(), c, account, body)
		require.NoError(t, err)
		require.NotNil(t, result)
		identity := requireOpenAIIdentityPathPair(t, upstream.lastReq.Header, upstream.lastBody)
		require.Equal(t, original.StreamSessionID, identity.SessionID)
		if i == 0 {
			first = identity
			require.NotContains(t, string(upstream.lastBody), "spawn_agent")
			continue
		}
		require.Equal(t, first, identity)
		call := gjson.GetBytes(upstream.lastBody, `input.#(name=="spawn_agent")`)
		output := gjson.GetBytes(upstream.lastBody, `input.#(type=="function_call_output")`)
		require.Equal(t, "fc_001", call.Get("call_id").String())
		require.Equal(t, call.Get("call_id").String(), output.Get("call_id").String())
		require.Equal(t, "ok", output.Get("output").String())
	}
	entries := SnapshotFingerprintObservations(0)
	require.Len(t, entries, 2)
	for _, entry := range entries {
		require.Equal(t, first.SessionID, entry.SessionID)
		require.Equal(t, first.ThreadID, entry.ThreadID)
		require.Empty(t, entry.ParentThreadID)
		require.True(t, entry.DailyFixedRootEnabled)
		require.Equal(t, original.BusinessDate, entry.DailyFixedRootBusinessDate)
	}
	snapshot := buildFingerprintObservationSnapshot("daily-stability", [32]byte{}, time.Now(), time.Now().Add(time.Minute), entries)
	require.Len(t, snapshot.sessionsByID, 1)
	require.Len(t, snapshot.threadsByID, 1)
	for _, node := range snapshot.sessionsByID {
		require.Equal(t, 1, node.summary.ThreadCount)
		require.Zero(t, node.summary.ChildThreadCount)
		require.False(t, node.summary.HasRootThread)
		require.Equal(t, 2, node.summary.ObservationCount)
	}
	for _, node := range snapshot.threadsByID {
		require.Equal(t, FingerprintObservationThreadRelationIndependent, node.summary.Relation)
		require.Equal(t, 2, node.summary.ObservationCount)
	}
}
