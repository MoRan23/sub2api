package service

import (
	"context"
	"errors"
	"time"
)

const QQNotificationDefaultEndpoint = "https://ds.huhstsec.top/onebot/http"

var (
	ErrQQNotificationConfigConflict = errors.New("QQ notification configuration changed; reload before saving")
	ErrQQNotificationNotFound       = errors.New("QQ notification not found")
	ErrQQNotificationClaimLost      = errors.New("QQ notification claim lost")
)

type QQNotificationRoute struct {
	ID        string  `json:"id"`
	Enabled   bool    `json:"enabled"`
	QQGroupID string  `json:"qq_group_id"`
	GroupIDs  []int64 `json:"group_ids"`
}

// AccessToken is stored only in settings. Public responses must use Public().
type QQNotificationConfig struct {
	Version               int64                 `json:"version"`
	Enabled               bool                  `json:"enabled"`
	AutoDelete            bool                  `json:"auto_delete"`
	Endpoint              string                `json:"endpoint"`
	AccessToken           string                `json:"access_token,omitempty"`
	AccessTokenConfigured bool                  `json:"access_token_configured"`
	Routes                []QQNotificationRoute `json:"routes"`
}

func (c QQNotificationConfig) Public() QQNotificationConfig {
	c.AccessTokenConfigured = c.AccessToken != ""
	c.AccessToken = ""
	return c
}

type QQNotificationConfigUpdate struct {
	Version     int64                 `json:"version"`
	Enabled     bool                  `json:"enabled"`
	AutoDelete  bool                  `json:"auto_delete"`
	Endpoint    string                `json:"endpoint"`
	TokenAction string                `json:"token_action"`
	AccessToken string                `json:"access_token"`
	Routes      []QQNotificationRoute `json:"routes"`
}

type QQBotStatus struct {
	Online   bool   `json:"online"`
	Good     bool   `json:"good"`
	UserID   string `json:"user_id"`
	Nickname string `json:"nickname"`
}

type QQBotGroup struct {
	GroupID   string `json:"group_id"`
	GroupName string `json:"group_name"`
}

type QQNotificationCosts struct {
	UserCost    float64    `json:"user_cost"`
	AccountCost float64    `json:"account_cost"`
	Requests    int64      `json:"requests"`
	From        *time.Time `json:"from,omitempty"`
	Until       time.Time  `json:"until"`
}

type QQDeletedAccount struct {
	ID    int64               `json:"id"`
	Name  string              `json:"name"`
	Costs QQNotificationCosts `json:"costs"`
}

type QQNotificationEvent struct {
	ID                int64                `json:"id"`
	Kind              string               `json:"kind"`
	AccountID         int64                `json:"account_id,omitempty"`
	AccountName       string               `json:"account_name,omitempty"`
	GroupIDs          []int64              `json:"group_ids"`
	GroupNames        []string             `json:"group_names"`
	GroupGenerations  []int64              `json:"group_generations,omitempty"`
	TargetQQGroupID   string               `json:"target_qq_group_id,omitempty"`
	OccurredAt        time.Time            `json:"occurred_at"`
	ExpectedExpiresAt *time.Time           `json:"expected_expires_at,omitempty"`
	Changes           []string             `json:"changes,omitempty"`
	DeletedAccounts   []QQDeletedAccount   `json:"deleted_accounts,omitempty"`
	Costs             *QQNotificationCosts `json:"costs,omitempty"`
}

type QQNotificationDelivery struct {
	ID            int64               `json:"id"`
	Event         QQNotificationEvent `json:"event"`
	QQGroupID     string              `json:"qq_group_id"`
	RouteIDs      []string            `json:"route_ids"`
	Status        string              `json:"status"`
	Attempts      int                 `json:"attempts"`
	ClaimVersion  int64               `json:"-"`
	NextAttemptAt time.Time           `json:"next_attempt_at"`
	CreatedAt     time.Time           `json:"created_at"`
	SentAt        *time.Time          `json:"sent_at,omitempty"`
	MessageID     string              `json:"message_id,omitempty"`
	LastError     string              `json:"last_error,omitempty"`
}

type QQNotificationDeliveryPage struct {
	Items      []QQNotificationDelivery `json:"items"`
	NextCursor int64                    `json:"next_cursor,omitempty"`
}

type QQNotificationRepository interface {
	GetConfig(context.Context) (*QQNotificationConfig, error)
	SaveConfig(context.Context, QQNotificationConfig, int64) (*QQNotificationConfig, error)
	Reconcile(context.Context, time.Time, int) ([]int64, error)
	Claim(context.Context, time.Time, time.Duration) (*QQNotificationDelivery, error)
	// IsCurrent returns the exact configuration snapshot used to validate delivery,
	// or nil when the claim or event is no longer eligible.
	IsCurrent(context.Context, *QQNotificationDelivery, time.Time) (*QQNotificationConfig, error)
	Complete(context.Context, int64, int64, string, time.Time) error
	Fail(context.Context, int64, int64, string, time.Time) error
	ListDeliveries(context.Context, int64, int) (*QQNotificationDeliveryPage, error)
	Retry(context.Context, int64, time.Time) error
}
