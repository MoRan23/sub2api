package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestQQOneBotSendPreservesTextAndIDs(t *testing.T) {
	for _, responseID := range []string{`-1234567`, `"9007199254740993"`} {
		t.Run(responseID, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/send_group_msg", r.URL.Path)
				require.Equal(t, http.MethodPost, r.Method)
				require.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
				var body struct {
					GroupID string `json:"group_id"`
					Message []struct {
						Type string `json:"type"`
						Data struct {
							Text string `json:"text"`
						} `json:"data"`
					} `json:"message"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				require.Equal(t, "123456789", body.GroupID)
				require.Len(t, body.Message, 1)
				require.Equal(t, "text", body.Message[0].Type)
				require.Equal(t, "账号 [CQ:at,qq=all]\n已过期", body.Message[0].Data.Text)
				_, _ = fmt.Fprintf(w, `{"status":"ok","retcode":0,"data":{"message_id":%s}}`, responseID)
			}))
			defer server.Close()
			id, err := newQQOneBotClient().send(context.Background(), server.URL, "test-token", "123456789", "账号 [CQ:at,qq=all]\n已过期")
			require.NoError(t, err)
			require.Equal(t, strings.Trim(responseID, `"`), id)
		})
	}
}

func TestQQOneBotRejectsFailedAndUnboundedResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		code   string
	}{
		{"http", 403, "upstream-secret", "qq_http_failed"},
		{"retcode", 200, `{"status":"ok","retcode":1,"data":{},"message":"upstream-secret"}`, "qq_action_failed"},
		{"missing_retcode", 200, `{"status":"ok","data":{}}`, "qq_action_failed"},
		{"status", 200, `{"status":"failed","retcode":0,"data":{}}`, "qq_action_failed"},
		{"null", 200, `{"status":"ok","retcode":0,"data":null}`, "qq_action_failed"},
		{"invalid", 200, "upstream-secret", "qq_invalid_response"},
		{"large", 200, strings.Repeat(" ", qqBotResponseLimit+1), "qq_response_too_large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			_, err := newQQOneBotClient().call(context.Background(), server.URL, "test-token", "get_status", nil)
			require.EqualError(t, err, tc.code)
		})
	}
}

func TestQQOneBotDoesNotFollowCredentialRedirect(t *testing.T) {
	var reached atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Store(true) }))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	_, err := newQQOneBotClient().call(context.Background(), server.URL, "test-token", "get_status", nil)
	require.EqualError(t, err, "qq_http_failed")
	require.False(t, reached.Load())
}

func TestQQOneBotCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := newQQOneBotClient().call(ctx, "https://invalid.example", "test-token", "get_status", nil)
	require.EqualError(t, err, "qq_transport_failed")
}
