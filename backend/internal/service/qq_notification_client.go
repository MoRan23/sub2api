package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const qqBotResponseLimit = 2 << 20

type qqBotError string

func (e qqBotError) Error() string { return string(e) }

type qqOneBotClient struct {
	http *http.Client
}

func newQQOneBotClient() *qqOneBotClient {
	return &qqOneBotClient{http: &http.Client{
		Timeout: 12 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

// OneBot IDs may be encoded as JSON strings or integers. Preserve the integer
// representation instead of rounding IDs through float64.
type qqOneBotID string

func (id *qqOneBotID) UnmarshalJSON(raw []byte) error {
	value := string(raw)
	if len(raw) > 0 && raw[0] == '"' {
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return errors.New("invalid OneBot identifier")
	}
	*id = qqOneBotID(strconv.FormatInt(n, 10))
	return nil
}

func (c *qqOneBotClient) call(ctx context.Context, endpoint, token, action string, payload []byte) (json.RawMessage, error) {
	method := http.MethodGet
	if payload != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(endpoint, "/")+"/"+action, bytes.NewReader(payload))
	if err != nil {
		return nil, qqBotError("qq_invalid_endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, qqBotError("qq_transport_failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, qqBotError("qq_http_failed")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, qqBotResponseLimit+1))
	if err != nil {
		return nil, qqBotError("qq_read_failed")
	}
	if len(body) > qqBotResponseLimit {
		return nil, qqBotError("qq_response_too_large")
	}
	var envelope struct {
		Status  string          `json:"status"`
		Retcode *int            `json:"retcode"`
		Data    json.RawMessage `json:"data"`
	}
	if err = json.Unmarshal(body, &envelope); err != nil {
		return nil, qqBotError("qq_invalid_response")
	}
	if envelope.Status != "ok" || envelope.Retcode == nil || *envelope.Retcode != 0 || len(envelope.Data) == 0 || bytes.Equal(envelope.Data, []byte("null")) {
		return nil, qqBotError("qq_action_failed")
	}
	return envelope.Data, nil
}

func (c *qqOneBotClient) send(ctx context.Context, endpoint, token, groupID, message string) (string, error) {
	type textData struct {
		Text string `json:"text"`
	}
	type textSegment struct {
		Type string   `json:"type"`
		Data textData `json:"data"`
	}
	payload, err := json.Marshal(struct {
		GroupID string        `json:"group_id"`
		Message []textSegment `json:"message"`
	}{GroupID: groupID, Message: []textSegment{{Type: "text", Data: textData{Text: message}}}})
	if err != nil {
		return "", err
	}
	data, err := c.call(ctx, endpoint, token, "send_group_msg", payload)
	if err != nil {
		return "", err
	}
	var result struct {
		MessageID qqOneBotID `json:"message_id"`
	}
	if err = json.Unmarshal(data, &result); err != nil || result.MessageID == "" {
		return "", qqBotError("qq_invalid_response")
	}
	return string(result.MessageID), nil
}
