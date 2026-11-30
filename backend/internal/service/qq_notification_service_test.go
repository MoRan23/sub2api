package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type qqTestRepository struct {
	getConfig       func(context.Context) (*QQNotificationConfig, error)
	config          QQNotificationConfig
	saveVersion     int64
	reconcile       func(context.Context) ([]int64, error)
	claim           func(context.Context) (*QQNotificationDelivery, error)
	current         bool
	deliveryConfig  *QQNotificationConfig
	completeID      int64
	completeVersion int64
	messageID       string
	failure         string
}

func (r *qqTestRepository) GetConfig(ctx context.Context) (*QQNotificationConfig, error) {
	if r.getConfig != nil {
		return r.getConfig(ctx)
	}
	result := r.config
	return &result, nil
}
func (r *qqTestRepository) SaveConfig(_ context.Context, config QQNotificationConfig, version int64) (*QQNotificationConfig, error) {
	r.saveVersion = version
	r.config = config
	r.config.Version++
	result := r.config
	return &result, nil
}
func (r *qqTestRepository) Reconcile(ctx context.Context, _ time.Time, _ int) ([]int64, error) {
	if r.reconcile != nil {
		return r.reconcile(ctx)
	}
	return nil, nil
}
func (r *qqTestRepository) Claim(ctx context.Context, _ time.Time, _ time.Duration) (*QQNotificationDelivery, error) {
	if r.claim != nil {
		return r.claim(ctx)
	}
	return nil, nil
}
func (r *qqTestRepository) IsCurrent(context.Context, *QQNotificationDelivery, time.Time) (*QQNotificationConfig, error) {
	if !r.current {
		return nil, nil
	}
	if r.deliveryConfig != nil {
		result := *r.deliveryConfig
		return &result, nil
	}
	result := r.config
	return &result, nil
}
func (r *qqTestRepository) Complete(_ context.Context, id, version int64, messageID string, _ time.Time) error {
	r.completeID, r.completeVersion, r.messageID = id, version, messageID
	return nil
}
func (r *qqTestRepository) Fail(_ context.Context, _, _ int64, code string, _ time.Time) error {
	r.failure = code
	return nil
}
func (r *qqTestRepository) ListDeliveries(context.Context, int64, int) (*QQNotificationDeliveryPage, error) {
	return &QQNotificationDeliveryPage{}, nil
}
func (r *qqTestRepository) Retry(context.Context, int64, time.Time) error { return nil }

func TestQQNotificationConfigurationSecretAndVersion(t *testing.T) {
	repo := &qqTestRepository{config: QQNotificationConfig{Version: 4, AccessToken: "old-secret", Endpoint: QQNotificationDefaultEndpoint}}
	s := NewQQNotificationService(repo)
	request := QQNotificationConfigUpdate{Version: 4, Endpoint: QQNotificationDefaultEndpoint, TokenAction: "keep"}
	saved, err := s.UpdateConfig(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, int64(4), repo.saveVersion)
	require.Equal(t, "old-secret", repo.config.AccessToken)
	require.True(t, saved.AccessTokenConfigured)
	require.Empty(t, saved.AccessToken)
	raw, err := json.Marshal(saved)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "old-secret")
	_, err = s.UpdateConfig(context.Background(), request)
	require.ErrorIs(t, err, ErrQQNotificationConfigConflict)
	request.Version, request.TokenAction, request.AccessToken = 5, "replace", "new-secret"
	_, err = s.UpdateConfig(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, "new-secret", repo.config.AccessToken)
	request.Version, request.TokenAction = 6, "clear"
	saved, err = s.UpdateConfig(context.Background(), request)
	require.NoError(t, err)
	require.Empty(t, repo.config.AccessToken)
	require.False(t, saved.AccessTokenConfigured)
}

func TestQQNotificationConfigurationValidation(t *testing.T) {
	for _, endpoint := range []string{"file:///tmp/key", "https://user:pass@example.com", "https://example.com?token=x", "https://example.com/#fragment", "https:///path"} {
		_, err := qqConnectionConfig(QQNotificationConfig{}, QQNotificationConfigUpdate{Endpoint: endpoint})
		require.Error(t, err, endpoint)
	}
	config := QQNotificationConfig{Enabled: true, AccessToken: "token", Routes: []QQNotificationRoute{{ID: "first", Enabled: true, QQGroupID: "12345", GroupIDs: []int64{1, 2}}}}
	require.NoError(t, validateQQRoutes(config))
	config.Routes = append(config.Routes, config.Routes[0])
	require.Error(t, validateQQRoutes(config))
	config.Routes = config.Routes[:1]
	config.Routes[0].GroupIDs = []int64{1, 1}
	require.Error(t, validateQQRoutes(config))
	config.Routes = nil
	require.Error(t, validateQQRoutes(config))
	config.Enabled = false
	require.NoError(t, validateQQRoutes(config))
}

func TestQQNotificationConnectionChecksNeverSend(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		require.Equal(t, "Bearer existing-secret", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/get_status":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"online":true,"good":true}}`))
		case "/get_login_info":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"user_id":123456789,"nickname":"测试机器人"}}`))
		case "/get_group_list":
			_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":[{"group_id":"987654321","group_name":"测试群"}]}`))
		default:
			t.Errorf("unexpected action: %s", r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	repo := &qqTestRepository{config: QQNotificationConfig{Version: 3, Endpoint: "https://old.example", AccessToken: "existing-secret"}}
	s := NewQQNotificationService(repo)
	request := QQNotificationConfigUpdate{Endpoint: server.URL, TokenAction: "keep"}
	status, err := s.CheckConnection(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, "123456789", status.UserID)
	require.True(t, status.Online)
	groups, err := s.ListGroups(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, []QQBotGroup{{GroupID: "987654321", GroupName: "测试群"}}, groups)
	require.Equal(t, []string{"/get_status", "/get_login_info", "/get_group_list"}, calls)
	require.Equal(t, "https://old.example", repo.config.Endpoint)
	_, err = s.TestMessage(context.Background(), "987654321")
	require.Error(t, err)
}

func TestQQNotificationDeliveryFencingAndFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		current  bool
		response string
		sent     bool
	}{
		{"stale", false, "", false},
		{"success", true, `{"status":"ok","retcode":0,"data":{"message_id":-45}}`, true},
		{"failure", true, `{"status":"failed","retcode":1,"message":"do not expose secret","data":{}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; _, _ = w.Write([]byte(tc.response)) }))
			defer server.Close()
			repo := &qqTestRepository{config: QQNotificationConfig{Enabled: true, Endpoint: server.URL, AccessToken: "secret"}, current: tc.current}
			repo.claim = func(context.Context) (*QQNotificationDelivery, error) {
				return &QQNotificationDelivery{ID: 22, ClaimVersion: 7, QQGroupID: "12345", Event: QQNotificationEvent{ID: 9, Kind: "account_error", OccurredAt: time.Now()}}, nil
			}
			require.True(t, NewQQNotificationService(repo).deliverOne(context.Background()))
			if !tc.current {
				require.Zero(t, calls)
				require.Zero(t, repo.completeID)
				return
			}
			require.Equal(t, 1, calls)
			if tc.sent {
				require.Equal(t, int64(22), repo.completeID)
				require.Equal(t, int64(7), repo.completeVersion)
				require.Equal(t, "-45", repo.messageID)
				return
			}
			require.Equal(t, "qq_send_failed", repo.failure)
			require.Zero(t, repo.completeID)
		})
	}
}

func TestQQNotificationDeliveryUsesValidatedConfiguration(t *testing.T) {
	var oldCalls, newCalls atomic.Int32
	oldEndpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oldCalls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer oldEndpoint.Close()
	newEndpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		newCalls.Add(1)
		require.Equal(t, "Bearer rotated-token", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"status":"ok","retcode":0,"data":{"message_id":123}}`))
	}))
	defer newEndpoint.Close()
	repo := &qqTestRepository{
		config:         QQNotificationConfig{Version: 1, Enabled: true, Endpoint: oldEndpoint.URL, AccessToken: "old-token"},
		current:        true,
		deliveryConfig: &QQNotificationConfig{Version: 2, Enabled: true, Endpoint: newEndpoint.URL, AccessToken: "rotated-token"},
		claim: func(context.Context) (*QQNotificationDelivery, error) {
			return &QQNotificationDelivery{ID: 31, ClaimVersion: 4, QQGroupID: "12345", Event: QQNotificationEvent{ID: 12, Kind: "account_error", OccurredAt: time.Now()}}, nil
		},
	}
	require.True(t, NewQQNotificationService(repo).deliverOne(context.Background()))
	require.Zero(t, oldCalls.Load())
	require.Equal(t, int32(1), newCalls.Load())
	require.Equal(t, int64(31), repo.completeID)
	require.Equal(t, "123", repo.messageID)
	require.Empty(t, repo.failure)
}

func TestQQNotificationWorkerStopsConcurrentLoops(t *testing.T) {
	reconcileStarted, deliveryStarted := make(chan struct{}, 1), make(chan struct{}, 1)
	repo := &qqTestRepository{config: QQNotificationConfig{Enabled: true}}
	repo.reconcile = func(ctx context.Context) ([]int64, error) {
		reconcileStarted <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	repo.claim = func(ctx context.Context) (*QQNotificationDelivery, error) {
		deliveryStarted <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	s := NewQQNotificationService(repo)
	var starters sync.WaitGroup
	for i := 0; i < 10; i++ {
		starters.Add(1)
		go func() { defer starters.Done(); s.Start(context.Background()) }()
	}
	starters.Wait()
	select {
	case <-reconcileStarted:
	case <-time.After(time.Second):
		t.Fatal("reconcile did not start")
	}
	select {
	case <-deliveryStarted:
	case <-time.After(time.Second):
		t.Fatal("delivery did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, s.Stop(ctx))
	require.NoError(t, s.Stop(ctx))
}

func TestQQNotificationDisabledWorkerSleepsUntilWake(t *testing.T) {
	var enabled atomic.Bool
	var claims atomic.Int32
	checked, claimed := make(chan struct{}, 4), make(chan struct{}, 1)
	repo := &qqTestRepository{}
	repo.getConfig = func(context.Context) (*QQNotificationConfig, error) {
		select {
		case checked <- struct{}{}:
		default:
		}
		return &QQNotificationConfig{Enabled: enabled.Load()}, nil
	}
	repo.claim = func(context.Context) (*QQNotificationDelivery, error) {
		claims.Add(1)
		select {
		case claimed <- struct{}{}:
		default:
		}
		return nil, nil
	}
	s := NewQQNotificationService(repo)
	s.Start(context.Background())
	select {
	case <-checked:
	case <-time.After(time.Second):
		t.Fatal("configuration not checked")
	}
	require.Zero(t, claims.Load())
	select {
	case <-claimed:
		t.Fatal("disabled worker claimed a delivery")
	case <-time.After(30 * time.Millisecond):
	}
	enabled.Store(true)
	s.Wake()
	select {
	case <-claimed:
	case <-time.After(time.Second):
		t.Fatal("enabled worker did not wake")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, s.Stop(ctx))
}

func TestQQNotificationDeletionHookOnPartialReconcileFailure(t *testing.T) {
	repo := &qqTestRepository{reconcile: func(context.Context) ([]int64, error) { return []int64{5, 6}, errors.New("later batch failed") }}
	s := NewQQNotificationService(repo)
	var cleaned []int64
	s.SetAccountsDeletedHook(func(_ context.Context, ids []int64) { cleaned = ids })
	s.reconcileOnce(context.Background())
	require.Equal(t, []int64{5, 6}, cleaned)
}

func TestQQNotificationMessageReportsSettledCostsAndTime(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	message := formatQQNotification(QQNotificationEvent{ID: 15, Kind: "account_deleted", AccountID: 6, AccountName: "测试\n账号", OccurredAt: now, ExpectedExpiresAt: &now,
		DeletedAccounts: []QQDeletedAccount{{ID: 6, Name: "母账号", Costs: QQNotificationCosts{UserCost: 1.25, AccountCost: .25, Requests: 12}}, {ID: 7, Name: "影子", Costs: QQNotificationCosts{Requests: 1}}},
		Costs:           &QQNotificationCosts{UserCost: 1.25, AccountCost: .25, Requests: 13, From: &now, Until: now}})
	for _, text := range []string{"已自动删除", "含 1 个影子账号", "$1.25000000", "$0.25000000", "13 次请求", "2026-12-01 08:00:00 北京时间", "当前保留记录中已入账费用", "事件 #15", "测试 账号"} {
		require.True(t, strings.Contains(message, text), text)
	}
}
