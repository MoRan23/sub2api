package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type QQNotificationValidationError struct{ Message string }

func (e *QQNotificationValidationError) Error() string { return e.Message }

type QQNotificationService struct {
	repo              QQNotificationRepository
	bot               *qqOneBotClient
	mu                sync.Mutex
	cancel            context.CancelFunc
	done              chan struct{}
	deliveryWake      chan struct{}
	reconcileWake     chan struct{}
	onAccountsDeleted func(context.Context, []int64)
}

func NewQQNotificationService(repo QQNotificationRepository) *QQNotificationService {
	return &QQNotificationService{repo: repo, bot: newQQOneBotClient(), deliveryWake: make(chan struct{}, 1), reconcileWake: make(chan struct{}, 1)}
}

func (s *QQNotificationService) SetAccountsDeletedHook(hook func(context.Context, []int64)) {
	s.mu.Lock()
	s.onAccountsDeleted = hook
	s.mu.Unlock()
}

func (s *QQNotificationService) GetConfig(ctx context.Context) (*QQNotificationConfig, error) {
	config, err := s.repo.GetConfig(ctx)
	if err != nil {
		return nil, err
	}
	public := config.Public()
	return &public, nil
}

func (s *QQNotificationService) UpdateConfig(ctx context.Context, req QQNotificationConfigUpdate) (*QQNotificationConfig, error) {
	stored, err := s.repo.GetConfig(ctx)
	if err != nil {
		return nil, err
	}
	if stored.Version != req.Version {
		return nil, ErrQQNotificationConfigConflict
	}
	config, err := qqConnectionConfig(*stored, req)
	if err != nil {
		return nil, err
	}
	config.Version, config.Enabled, config.AutoDelete = req.Version, req.Enabled, req.AutoDelete
	config.Routes = req.Routes
	if config.Routes == nil {
		config.Routes = []QQNotificationRoute{}
	}
	if err = validateQQRoutes(config); err != nil {
		return nil, err
	}
	saved, err := s.repo.SaveConfig(ctx, config, req.Version)
	if err != nil {
		return nil, err
	}
	public := saved.Public()
	s.Wake()
	return &public, nil
}

func qqConnectionConfig(stored QQNotificationConfig, req QQNotificationConfigUpdate) (QQNotificationConfig, error) {
	stored.Endpoint = strings.TrimRight(strings.TrimSpace(req.Endpoint), "/")
	u, err := url.Parse(stored.Endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || len(stored.Endpoint) > 2048 {
		return stored, &QQNotificationValidationError{"请输入不含账号、查询参数或片段的 HTTP(S) 机器人地址"}
	}
	switch req.TokenAction {
	case "", "keep":
	case "replace":
		stored.AccessToken = strings.TrimSpace(req.AccessToken)
		if stored.AccessToken == "" || len(stored.AccessToken) > 4096 || strings.ContainsAny(stored.AccessToken, "\r\n\t") {
			return stored, &QQNotificationValidationError{"请输入有效的机器人 Access Token"}
		}
	case "clear":
		stored.AccessToken = ""
	default:
		return stored, &QQNotificationValidationError{"无效的 Token 更新操作"}
	}
	stored.AccessTokenConfigured = stored.AccessToken != ""
	return stored, nil
}

func validateQQRoutes(config QQNotificationConfig) error {
	if len(config.Routes) > 50 {
		return &QQNotificationValidationError{"最多配置 50 条通知规则"}
	}
	ids := make(map[string]struct{}, len(config.Routes))
	enabled := false
	for _, route := range config.Routes {
		if strings.TrimSpace(route.ID) == "" || len(route.ID) > 128 {
			return &QQNotificationValidationError{"通知规则 ID 无效"}
		}
		if _, exists := ids[route.ID]; exists {
			return &QQNotificationValidationError{"通知规则 ID 重复"}
		}
		ids[route.ID] = struct{}{}
		if !qqPositiveID(route.QQGroupID) {
			return &QQNotificationValidationError{"请选择有效的 QQ 群"}
		}
		if len(route.GroupIDs) == 0 || len(route.GroupIDs) > 100 {
			return &QQNotificationValidationError{"每条通知规则请选择 1 至 100 个监控分组"}
		}
		groups := make(map[int64]struct{}, len(route.GroupIDs))
		for _, id := range route.GroupIDs {
			if id <= 0 {
				return &QQNotificationValidationError{"监控分组 ID 无效"}
			}
			if _, exists := groups[id]; exists {
				return &QQNotificationValidationError{"监控分组重复"}
			}
			groups[id] = struct{}{}
		}
		enabled = enabled || route.Enabled
	}
	if config.Enabled && (config.AccessToken == "" || !enabled) {
		return &QQNotificationValidationError{"开启通知前请配置机器人 Token 和至少一条启用的通知规则"}
	}
	return nil
}

func qqPositiveID(value string) bool {
	id, err := strconv.ParseInt(value, 10, 64)
	return err == nil && id > 0 && strconv.FormatInt(id, 10) == value
}

func (s *QQNotificationService) connection(ctx context.Context, req QQNotificationConfigUpdate) (QQNotificationConfig, error) {
	stored, err := s.repo.GetConfig(ctx)
	if err != nil {
		return QQNotificationConfig{}, err
	}
	config, err := qqConnectionConfig(*stored, req)
	if err != nil {
		return config, err
	}
	if config.AccessToken == "" {
		return config, &QQNotificationValidationError{"请先填写机器人 Access Token"}
	}
	return config, nil
}

func (s *QQNotificationService) CheckConnection(ctx context.Context, req QQNotificationConfigUpdate) (*QQBotStatus, error) {
	config, err := s.connection(ctx, req)
	if err != nil {
		return nil, err
	}
	data, err := s.bot.call(ctx, config.Endpoint, config.AccessToken, "get_status", nil)
	if err != nil {
		return nil, err
	}
	var result struct {
		Online *bool `json:"online"`
		Good   *bool `json:"good"`
	}
	if err = json.Unmarshal(data, &result); err != nil || result.Online == nil || result.Good == nil {
		return nil, qqBotError("qq_invalid_response")
	}
	status := &QQBotStatus{Online: *result.Online, Good: *result.Good}
	if !status.Online {
		return status, nil
	}
	data, err = s.bot.call(ctx, config.Endpoint, config.AccessToken, "get_login_info", nil)
	if err != nil {
		return nil, err
	}
	var login struct {
		UserID   qqOneBotID `json:"user_id"`
		Nickname string     `json:"nickname"`
	}
	if err = json.Unmarshal(data, &login); err != nil || !qqPositiveID(string(login.UserID)) {
		return nil, qqBotError("qq_invalid_response")
	}
	status.UserID, status.Nickname = string(login.UserID), login.Nickname
	return status, nil
}

func (s *QQNotificationService) ListGroups(ctx context.Context, req QQNotificationConfigUpdate) ([]QQBotGroup, error) {
	config, err := s.connection(ctx, req)
	if err != nil {
		return nil, err
	}
	data, err := s.bot.call(ctx, config.Endpoint, config.AccessToken, "get_group_list", nil)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		GroupID   qqOneBotID `json:"group_id"`
		GroupName string     `json:"group_name"`
	}
	if err = json.Unmarshal(data, &raw); err != nil {
		return nil, qqBotError("qq_invalid_response")
	}
	groups := make([]QQBotGroup, 0, len(raw))
	for _, group := range raw {
		if !qqPositiveID(string(group.GroupID)) {
			return nil, qqBotError("qq_invalid_response")
		}
		groups = append(groups, QQBotGroup{GroupID: string(group.GroupID), GroupName: group.GroupName})
	}
	return groups, nil
}

func (s *QQNotificationService) TestMessage(ctx context.Context, groupID string) (string, error) {
	config, err := s.repo.GetConfig(ctx)
	if err != nil {
		return "", err
	}
	allowed := false
	for _, route := range config.Routes {
		allowed = allowed || route.Enabled && route.QQGroupID == groupID
	}
	if !allowed || !qqPositiveID(groupID) || config.AccessToken == "" {
		return "", &QQNotificationValidationError{"请先保存包含目标 QQ 群的启用规则及机器人 Token"}
	}
	return s.bot.send(ctx, config.Endpoint, config.AccessToken, groupID, "Sub2API QQ 通知连接测试\n"+qqMessageTime(time.Now())+"\n这是一条由管理员手动发送的测试消息。")
}

func (s *QQNotificationService) ListDeliveries(ctx context.Context, before int64, limit int) (*QQNotificationDeliveryPage, error) {
	if before < 0 || limit < 1 || limit > 100 {
		return nil, &QQNotificationValidationError{"无效的通知记录分页参数"}
	}
	return s.repo.ListDeliveries(ctx, before, limit)
}

func (s *QQNotificationService) RetryDelivery(ctx context.Context, id int64) error {
	if id <= 0 {
		return &QQNotificationValidationError{"无效的通知记录 ID"}
	}
	if err := s.repo.Retry(ctx, id, time.Now().UTC()); err != nil {
		return err
	}
	s.Wake()
	return nil
}

func qqMessageTime(t time.Time) string {
	return t.In(time.FixedZone("CST", 8*60*60)).Format("2006-01-02 15:04:05") + " 北京时间"
}

func formatQQNotification(event QQNotificationEvent) string {
	titles := map[string]string{
		"expiring": "短期账号即将到期", "expired_active": "已到预期时间，账号仍可使用",
		"expired_error": "短期账号已到期且错误", "account_error": "OAuth 账号错误",
		"account_deleted": "已自动删除到期且错误的短期账号", "attribution_changed": "降智检测已修改账号",
		"group_unavailable": "需要上号：分组没有可用且检测通过的 OAuth 账号",
	}
	var message strings.Builder
	message.WriteString(titles[event.Kind])
	if event.AccountID > 0 {
		fmt.Fprintf(&message, "\n账号：%s（#%d）", qqMessageLabel(event.AccountName), event.AccountID)
	}
	if len(event.GroupNames) > 0 {
		names := make([]string, 0, len(event.GroupNames))
		for _, name := range event.GroupNames[:min(5, len(event.GroupNames))] {
			names = append(names, qqMessageLabel(name))
		}
		fmt.Fprintf(&message, "\n分组：%s", strings.Join(names, "、"))
		if len(event.GroupNames) > 5 {
			fmt.Fprintf(&message, " 等 %d 个分组", len(event.GroupNames))
		}
	}
	if event.ExpectedExpiresAt != nil {
		fmt.Fprintf(&message, "\n预期过期：%s", qqMessageTime(*event.ExpectedExpiresAt))
	}
	for _, change := range event.Changes[:min(8, len(event.Changes))] {
		fmt.Fprintf(&message, "\n%s", qqMessageLabel(change))
	}
	if len(event.DeletedAccounts) > 0 {
		fmt.Fprintf(&message, "\n已删除 %d 个账号（含 %d 个影子账号）", len(event.DeletedAccounts), len(event.DeletedAccounts)-1)
		for _, account := range event.DeletedAccounts[:min(5, len(event.DeletedAccounts))] {
			fmt.Fprintf(&message, "\n%s（#%d）：用户扣费 $%.8f，账号成本 $%.8f，%d 次请求", qqMessageLabel(account.Name), account.ID, account.Costs.UserCost, account.Costs.AccountCost, account.Costs.Requests)
		}
		if len(event.DeletedAccounts) > 5 {
			message.WriteString("\n其余账号费用已计入合计")
		}
	}
	if event.Costs != nil {
		fmt.Fprintf(&message, "\n合计：用户扣费 $%.8f，账号成本 $%.8f，%d 次请求", event.Costs.UserCost, event.Costs.AccountCost, event.Costs.Requests)
		message.WriteString("\n费用口径：当前保留记录中已入账费用")
		if event.Costs.From != nil {
			fmt.Fprintf(&message, "\n记录起始：%s", qqMessageTime(*event.Costs.From))
		}
		fmt.Fprintf(&message, "\n统计截止：%s", qqMessageTime(event.Costs.Until))
	}
	fmt.Fprintf(&message, "\n发生时间：%s\n事件 #%d", qqMessageTime(event.OccurredAt), event.ID)
	return message.String()
}

func qqMessageLabel(value string) string {
	runes := []rune(strings.Join(strings.Fields(value), " "))
	if len(runes) > 160 {
		return string(runes[:160]) + "…"
	}
	return string(runes)
}
