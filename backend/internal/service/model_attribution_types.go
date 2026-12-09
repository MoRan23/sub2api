package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
)

const AttributionDefaultModel = "gpt-6-astra"
const InitialPelicanDefaultModel = "gpt-6.1-sol"

var (
	ErrAttributionInvalid  = errors.New("invalid attribution configuration")
	ErrAttributionConflict = errors.New("attribution configuration changed")
	ErrAttributionNotFound = errors.New("attribution result not found")
	ErrAttributionDisabled = errors.New("attribution detection is disabled")
)

type AttributionPolicy struct {
	Model            string                    `json:"model"`
	ExpectedModels   []string                  `json:"expected_models,omitempty"`
	HighModels       []string                  `json:"high_models"`
	LowModels        []string                  `json:"low_models"`
	HighModelMapping *AttributionModelMappings `json:"high_model_mapping,omitempty"`
	LowModelMapping  *AttributionModelMappings `json:"low_model_mapping,omitempty"`
	HighGroupIDs     *[]int64                  `json:"high_group_ids,omitempty"`
	LowGroupIDs      *[]int64                  `json:"low_group_ids,omitempty"`
}
type AttributionGroupPolicy struct {
	GroupID int64 `json:"group_id"`
	Enabled bool  `json:"enabled"`
	AttributionPolicy
}
type NewAccountTestConfig struct {
	Attribution      bool   `json:"attribution"`
	Pelican          bool   `json:"pelican"`
	AttributionModel string `json:"attribution_model"`
	PelicanModel     string `json:"pelican_model"`
	// nil inherits the account policy; an explicit empty list follows the initial probe.
	AttributionExpectedModels *[]string `json:"attribution_expected_models"`
}

type AttributionProbeOptions struct {
	Model          string    `json:"model"`
	ExpectedModels *[]string `json:"expected_models"`
}

// Upstream model IDs may contain ordinary spaces. Keep them intact instead of
// treating them as separators; only leading and trailing whitespace is trimmed
// by callers. Detector reference IDs retain their separate validation.
func validAttributionRequestModel(model string) bool {
	return model != "" && len(model) <= 200 && !strings.ContainsFunc(model, func(r rune) bool {
		return r == '*' || unicode.IsControl(r) || (unicode.IsSpace(r) && r != ' ')
	})
}

func NormalizeAttributionExpectedModels(models []string) ([]string, error) {
	if len(models) > 500 {
		return nil, ErrAttributionInvalid
	}
	out := []string{}
	seen := map[string]bool{}
	for _, id := range models {
		id = strings.TrimSpace(id)
		if id == "" || len(id) > 200 || strings.ContainsAny(id, "*\r\n\t ") {
			return nil, fmt.Errorf("%w: 期望模型须为具体模型 ID", ErrAttributionInvalid)
		}
		if !seen[id] {
			out = append(out, id)
			seen[id] = true
		}
	}
	sort.Strings(out)
	return out, nil
}

func NormalizeAttributionProbeOptions(o AttributionProbeOptions) (AttributionProbeOptions, error) {
	o.Model = strings.TrimSpace(o.Model)
	if o.Model != "" && !validAttributionRequestModel(o.Model) {
		return o, ErrAttributionInvalid
	}
	if o.ExpectedModels != nil {
		models, err := NormalizeAttributionExpectedModels(*o.ExpectedModels)
		if err != nil {
			return o, err
		}
		o.ExpectedModels = &models
	}
	return o, nil
}

// Use the job's own probe for legacy snapshots and explicit follow-probe policies.
func ExpectedAttributionModels(p AttributionPolicy) []string {
	if len(p.ExpectedModels) == 0 {
		return []string{p.Model}
	}
	models := append([]string(nil), p.ExpectedModels...)
	sort.Strings(models)
	return models
}

func AttributionPolicyDigest(s AttributionSnapshot) string {
	p := s.Policy
	if s.Version < 5 || s.EffectiveResultMode() != AttributionResultModeReplace {
		p = p.WithoutActions()
	}
	p.ExpectedModels = ExpectedAttributionModels(p)
	if s.Version >= 2 {
		p.HighModels = append([]string{}, p.HighModels...)
		p.LowModels = append([]string{}, p.LowModels...)
		sort.Strings(p.HighModels)
		sort.Strings(p.LowModels)
		if s.Version >= 4 {
			return AttributionDigest([]any{4, p, s.Detector, s.EffectiveResultMode()})
		}
		return AttributionDigest([]any{2, p, s.Detector})
	}
	// Preserve the old baseline when the effective condition is unchanged.
	if len(p.ExpectedModels) == 1 && p.ExpectedModels[0] == p.Model {
		p.ExpectedModels = nil
	}
	return AttributionDigest([]any{s.GroupID, p, s.Detector})
}

// AttributionDaybreakCondition compares the actual successful probe requests,
// not the account's desired preferences or failed physical attempts.
func AttributionDaybreakCondition(result AttributionResult) (string, bool) {
	if result.CompletedProbes != 3 || len(result.Daybreak) != 3 {
		return "", false
	}
	cyber := ""
	for i, evidence := range result.Daybreak {
		if evidence == nil || (evidence.Cyber != "" && evidence.Cyber != "daybreak_blue" && evidence.Cyber != "daybreak_red") {
			return "", false
		}
		if i == 0 {
			cyber = evidence.Cyber
		} else if evidence.Cyber != cyber {
			return "", false
		}
	}
	return cyber, true
}

func AttributionDaybreakIssue(snapshot AttributionSnapshot, result AttributionResult) string {
	if snapshot.Version < 3 {
		return ""
	}
	if snapshot.Daybreak == nil || result.CompletedProbes != 3 || len(result.Daybreak) != 3 {
		return "daybreak_evidence_missing"
	}
	for _, evidence := range result.Daybreak {
		if evidence == nil || (evidence.Cyber != "" && evidence.Cyber != "daybreak_blue" && evidence.Cyber != "daybreak_red") {
			return "daybreak_evidence_missing"
		}
	}
	if _, consistent := AttributionDaybreakCondition(result); !consistent {
		return "daybreak_conditions_mixed"
	}
	return ""
}

// AttributionResultPolicyDigest is a consecutive-pass baseline. Keep it separate
// from policy comparison so a current configuration need not invent wire evidence.
func AttributionResultPolicyDigest(snapshot AttributionSnapshot, result AttributionResult) string {
	policy := AttributionPolicyDigest(snapshot)
	if snapshot.Version < 3 {
		return policy
	}
	cyber, consistent := AttributionDaybreakCondition(result)
	return AttributionDigest([]any{3, policy, snapshot.Daybreak, cyber, consistent})
}

type AttributionConfig struct {
	MaxConcurrentJobs int                      `json:"max_concurrent_jobs"`
	Version           int64                    `json:"version"`
	Enabled           bool                     `json:"enabled"`
	BaseURL           string                   `json:"base_url"`
	Detector          *AttributionDetector     `json:"detector,omitempty"`
	Default           AttributionPolicy        `json:"default"`
	Groups            []AttributionGroupPolicy `json:"groups"`
	GroupPriority     []int64                  `json:"group_priority"`
	ExcludedGroupIDs  []int64                  `json:"excluded_group_ids"`
	NewAccountTests   NewAccountTestConfig     `json:"new_account_tests"`
}

func DefaultAttributionConfig() AttributionConfig {
	return AttributionConfig{MaxConcurrentJobs: 8, Version: 1, Default: AttributionPolicy{Model: AttributionDefaultModel, HighModels: []string{}, LowModels: []string{}}, Groups: []AttributionGroupPolicy{}, GroupPriority: []int64{}, ExcludedGroupIDs: []int64{}, NewAccountTests: NewAccountTestConfig{Attribution: true, Pelican: true, AttributionModel: AttributionDefaultModel, PelicanModel: InitialPelicanDefaultModel}}
}

func (c AttributionConfig) ExcludesAutomaticChanges(groups []AccountGroup) bool {
	if len(groups) != 1 {
		return false
	}
	return slices.Contains(c.ExcludedGroupIDs, groups[0].GroupID)
}

func AttributionBaseURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%w: 检测器地址须为 HTTP(S) 服务地址，不含凭据、查询参数或片段", ErrAttributionInvalid)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func NormalizeAttributionConfig(c AttributionConfig) (AttributionConfig, error) {
	if c.MaxConcurrentJobs == 0 {
		c.MaxConcurrentJobs = 8
	}
	if c.MaxConcurrentJobs < 1 || c.MaxConcurrentJobs > 64 {
		return c, fmt.Errorf("%w: max_concurrent_jobs must be between 1 and 64", ErrAttributionInvalid)
	}
	if c.Version < 1 || len(c.Groups) > 1000 {
		return c, ErrAttributionInvalid
	}
	for _, ids := range []*[]int64{&c.GroupPriority, &c.ExcludedGroupIDs} {
		if len(*ids) > 1000 {
			return c, ErrAttributionInvalid
		}
		if *ids == nil {
			*ids = []int64{}
		}
		seen := make(map[int64]bool, len(*ids))
		for _, id := range *ids {
			if id < 1 || seen[id] {
				return c, ErrAttributionInvalid
			}
			seen[id] = true
		}
	}
	var err error
	if c.NewAccountTests.AttributionExpectedModels != nil {
		models, e := NormalizeAttributionExpectedModels(*c.NewAccountTests.AttributionExpectedModels)
		if e != nil {
			return c, e
		}
		c.NewAccountTests.AttributionExpectedModels = &models
	}
	for _, field := range []struct {
		model       *string
		fallback    string
		allowSpaces bool
	}{
		{&c.NewAccountTests.AttributionModel, AttributionDefaultModel, true},
		{&c.NewAccountTests.PelicanModel, InitialPelicanDefaultModel, false},
	} {
		*field.model = strings.TrimSpace(*field.model)
		if *field.model == "" {
			*field.model = field.fallback
		}
		valid := validAttributionRequestModel(*field.model)
		if !field.allowSpaces {
			valid = len(*field.model) <= 200 && !strings.ContainsAny(*field.model, "*\r\n\t ")
		}
		if !valid {
			return c, fmt.Errorf("%w: 首测模型须为具体模型 ID", ErrAttributionInvalid)
		}
	}
	if c.Enabled || strings.TrimSpace(c.BaseURL) != "" {
		c.BaseURL, err = AttributionBaseURL(c.BaseURL)
		if err != nil {
			return c, err
		}
	}
	normalize := func(p *AttributionPolicy, required bool) error {
		if err := normalizeAttributionActions(p); err != nil {
			return err
		}
		p.Model = strings.TrimSpace(p.Model)
		if p.Model == "" {
			p.Model = AttributionDefaultModel
		}
		if !validAttributionRequestModel(p.Model) {
			return fmt.Errorf("%w: 探针模型须为具体模型 ID", ErrAttributionInvalid)
		}
		p.ExpectedModels, err = NormalizeAttributionExpectedModels(p.ExpectedModels)
		if err != nil {
			return err
		}
		for _, list := range []*[]string{&p.HighModels, &p.LowModels} {
			out := []string{}
			seen := map[string]bool{}
			if len(*list) > 500 {
				return ErrAttributionInvalid
			}
			for _, id := range *list {
				id = strings.TrimSpace(id)
				if !validAttributionRequestModel(id) {
					return fmt.Errorf("%w: 白名单须为具体模型 ID", ErrAttributionInvalid)
				}
				if !seen[id] {
					out = append(out, id)
					seen[id] = true
				}
			}
			if required && len(out) == 0 {
				return fmt.Errorf("%w: 开启前必须配置高级和低级白名单", ErrAttributionInvalid)
			}
			*list = out
		}
		return nil
	}
	if err = normalize(&c.Default, c.Enabled); err != nil {
		return c, err
	}
	seen := map[int64]bool{}
	if c.Groups == nil {
		c.Groups = []AttributionGroupPolicy{}
	}
	for i := range c.Groups {
		g := &c.Groups[i]
		if g.GroupID < 1 || seen[g.GroupID] {
			return c, ErrAttributionInvalid
		}
		seen[g.GroupID] = true
		if err = normalize(&g.AttributionPolicy, g.Enabled); err != nil {
			return c, err
		}
	}
	return c, nil
}

func ResolveAttributionPolicy(c AttributionConfig, groups []AccountGroup) (AttributionPolicy, int64) {
	ordered := append([]AccountGroup(nil), groups...)
	rank := make(map[int64]int, len(c.GroupPriority))
	for i, id := range c.GroupPriority {
		rank[id] = i
	}
	sort.Slice(ordered, func(i, j int) bool {
		a, aSet := rank[ordered[i].GroupID]
		b, bSet := rank[ordered[j].GroupID]
		if aSet != bSet {
			return aSet
		}
		if aSet && a != b {
			return a < b
		}
		if ordered[i].Priority != ordered[j].Priority {
			return ordered[i].Priority < ordered[j].Priority
		}
		return ordered[i].GroupID < ordered[j].GroupID
	})
	if len(ordered) == 0 {
		return c.Default, 0
	}
	// Choose the group first. Inheriting global settings must not cause a
	// higher-priority group to lose to a lower-priority independent policy.
	groupID := ordered[0].GroupID
	for _, p := range c.Groups {
		if p.Enabled && p.GroupID == groupID {
			return p.AttributionPolicy, groupID
		}
	}
	return c.Default, groupID
}

func AttributionSkipReason(a *Account, now time.Time, manual bool) string {
	if a == nil {
		return "account_missing"
	}
	eligible := a.IsOpenAIOAuth() || a.IsOpenAIAPIKeyAutoAttributionEnabled() || (manual && a.IsOpenAIApiKey())
	if !eligible {
		return "unsupported_account"
	}
	// Explicit administrator probes do not participate in automatic scheduling.
	// Existence and authorization are still checked at the transport boundary.
	if manual {
		return ""
	}
	if a.IsShadow() {
		return "shadow_account"
	}
	if a.IsOpenAIOAuth() && a.IsOpenAIPassthroughEnabled() {
		return "passthrough_account"
	}
	if a.Status != StatusActive {
		return "account_inactive"
	}
	if !a.Schedulable && a.OpenAIAttributionReplacesWhitelist() {
		return "scheduling_disabled"
	}
	if a.ExpiresAt != nil && !now.Before(*a.ExpiresAt) {
		return "account_expired"
	}
	if AccountDiagnosticRateLimited(a, "", now) {
		return ErrDiagnosticRateLimited.Error()
	}
	return ""
}

// AttributionDigest fences authorization/configuration snapshots. Tokens never
// leave memory; only a one-way digest is retained for static authentication.
func AttributionDigest(value any) string {
	b, _ := json.Marshal(value)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Preserve non-identity aliases, including wildcard aliases. Aliases take
// precedence over new identity entries, exactly as in the account editor.
func AttributionModelMapping(current map[string]any, models []string) map[string]any {
	out := make(map[string]any, len(current)+len(models))
	for _, id := range models {
		out[id] = id
	}
	for from, target := range current {
		if text, ok := target.(string); !ok || from != text || strings.Contains(from, "*") {
			out[from] = target
		}
	}
	return out
}

// Version is checked at the HTTP boundary and included in the saved policy baseline.
type AttributionDetector struct {
	Provider          string `json:"provider"`
	Protocol          int    `json:"protocol"`
	Revision          string `json:"revision"`
	Algorithm         string `json:"algorithm"`
	BankBuiltAt       string `json:"bank_built_at"`
	ReferenceSHA256   string `json:"reference_sha256"`
	RankerSHA256      string `json:"ranker_sha256"`
	CalibrationSHA256 string `json:"calibration_sha256"`
}

func (d *AttributionDetector) Valid() bool {
	if d == nil || d.Provider != "lm_fingerprint_detector" || d.Protocol != 1 || (d.Algorithm != "shared-detector-v1" && d.Algorithm != "shared-detector-v2") {
		return false
	}
	for _, item := range []struct {
		text string
		size int
	}{{d.Revision, 40}, {d.ReferenceSHA256, 64}, {d.RankerSHA256, 64}, {d.CalibrationSHA256, 64}} {
		decoded, err := hex.DecodeString(item.text)
		if err != nil || len(decoded)*2 != item.size || item.text != strings.ToLower(item.text) {
			return false
		}
	}
	_, err := time.Parse(time.RFC3339Nano, d.BankBuiltAt)
	return err == nil
}

func (d *AttributionDetector) Version() string {
	if d == nil {
		return ""
	}
	return strings.Join([]string{d.Revision, d.RankerSHA256, d.ReferenceSHA256, d.CalibrationSHA256}, ":")
}

func SameAttributionDetector(a, b *AttributionDetector) bool {
	return a.Valid() && b.Valid() && *a == *b
}

type AttributionConnection struct {
	Models   []string             `json:"models"`
	Detector *AttributionDetector `json:"detector"`
}

type AttributionCandidate struct {
	Model       string   `json:"model"`
	Probability *float64 `json:"probability"`
	Score       *float64 `json:"score,omitempty"`
}
type AttributionDiagnostic struct {
	Index          int  `json:"index"`
	ParsedNumbers  int  `json:"parsed_numbers"`
	MinimumNumbers int  `json:"minimum_numbers"`
	Accepted       bool `json:"accepted"`
}
type AttributionAnalysis struct {
	Prediction        string                  `json:"prediction"`
	Probability       *float64                `json:"probability"`
	RankingScore      *float64                `json:"ranking_score,omitempty"`
	ProbabilityStatus string                  `json:"probability_status,omitempty"`
	Method            string                  `json:"method,omitempty"`
	Detector          *AttributionDetector    `json:"detector,omitempty"`
	UsedOutputs       int                     `json:"used_outputs"`
	Results           []AttributionCandidate  `json:"results"`
	Diagnostics       []AttributionDiagnostic `json:"diagnostics"`
}
type AttributionSnapshot struct {
	Version       int                        `json:"version,omitempty"`
	AccountGroups *[]AttributionAccountGroup `json:"account_groups,omitempty"`
	// Only manual API-key diagnostics freeze this permission. Missing evidence
	// on a legacy manual job must not grant permission to change routing state.
	ManualResultUpdatesAllowed *bool                          `json:"manual_result_updates_allowed,omitempty"`
	AutomaticChangesExcluded   bool                           `json:"automatic_changes_excluded,omitempty"`
	ResultMode                 string                         `json:"result_mode,omitempty"`
	SchedulingRevision         int64                          `json:"scheduling_revision,omitempty"`
	Daybreak                   *DiagnosticDaybreakPreferences `json:"daybreak,omitempty"`
	Overrides                  AttributionProbeOptions        `json:"overrides"`
	MappingDigest              string                         `json:"mapping_digest,omitempty"`
	ConfigVersion              int64                          `json:"config_version"`
	GroupID                    int64                          `json:"group_id"`
	Policy                     AttributionPolicy              `json:"policy"`
	Detector                   *AttributionDetector           `json:"detector,omitempty"`
	Authorization              string                         `json:"-"`
	Fence                      string                         `json:"-"`
}

const (
	AttributionResultModeReplace  = "replace"
	AttributionResultModeSchedule = "schedule"
)

// Old jobs always retain allowlist replacement semantics. The account's current
// mode must never reinterpret a result created under a different policy.
func (s AttributionSnapshot) EffectiveResultMode() string {
	if s.Version >= 4 && s.ResultMode == AttributionResultModeSchedule {
		return AttributionResultModeSchedule
	}
	return AttributionResultModeReplace
}

type AttributionResult struct {
	AppliedTier                string                        `json:"applied_tier,omitempty"`
	GroupsBefore               *[]int64                      `json:"groups_before,omitempty"`
	GroupsAfter                *[]int64                      `json:"groups_after,omitempty"`
	CompletedProbes            int                           `json:"completed_probes"`
	Daybreak                   []*DiagnosticDaybreakEvidence `json:"daybreak,omitempty"`
	Analysis                   *AttributionAnalysis          `json:"analysis,omitempty"`
	Usage                      []*OpenAIUsage                `json:"usage,omitempty"`
	ActualModels               []string                      `json:"actual_models,omitempty"`
	UpstreamModels             []string                      `json:"upstream_models,omitempty"`
	DurationMS                 int64                         `json:"duration_ms"`
	Retries                    int                           `json:"retries,omitempty"`
	Action                     string                        `json:"action"`
	PassStreak                 int                           `json:"pass_streak,omitempty"`
	ExecutionFailureStreak     int                           `json:"execution_failure_streak,omitempty"`
	ExecutionFailureAsMismatch bool                          `json:"execution_failure_as_mismatch,omitempty"`
	Before                     map[string]any                `json:"before"`
	After                      map[string]any                `json:"after"`
	SchedulingBefore           *bool                         `json:"scheduling_before,omitempty"`
	SchedulingAfter            *bool                         `json:"scheduling_after,omitempty"`
}
type AttributionJob struct {
	ID            int64                  `json:"id"`
	AccountID     int64                  `json:"account_id"`
	AccountName   string                 `json:"account_name"`
	Source        string                 `json:"source"`
	Status        string                 `json:"status"`
	Reason        string                 `json:"reason,omitempty"`
	Snapshot      AttributionSnapshot    `json:"snapshot"`
	Result        AttributionResult      `json:"result"`
	CreatedAt     time.Time              `json:"created_at"`
	StartedAt     *time.Time             `json:"started_at,omitempty"`
	FinishedAt    *time.Time             `json:"finished_at,omitempty"`
	NextAttemptAt *time.Time             `json:"next_attempt_at,omitempty"`
	Checkpoint    *AttributionCheckpoint `json:"-"`
	Claim         string                 `json:"-"`
}

// ManualResultWritebackReason keeps diagnostics available without granting them
// account-management authority. OAuth has no account-level automatic switch.
// Call with the account loaded under the result transaction's row lock.
func (j *AttributionJob) ManualResultWritebackReason(a *Account) string {
	if j.Source != "manual" || a == nil || !a.IsOpenAIApiKey() {
		return ""
	}
	if !a.IsOpenAIAPIKeyAutoAttributionEnabled() || (j.Snapshot.ManualResultUpdatesAllowed != nil && !*j.Snapshot.ManualResultUpdatesAllowed) {
		return "manual_auto_attribution_disabled"
	}
	if j.Snapshot.ManualResultUpdatesAllowed == nil {
		return "manual_auto_attribution_unrecorded"
	}
	return ""
}

// AttributionCheckpoint is private recovery data, stored separately from the
// public job snapshot/result. Terminal transitions must erase the raw answers.
type AttributionCheckpoint struct {
	Version            int                          `json:"version"`
	Challenges         []AttributionChallenge       `json:"challenges"`
	Outputs            []AttributionOutput          `json:"outputs,omitempty"` // Version 1 successful prefix.
	OrdinaryRetries    int                          `json:"ordinary_retries,omitempty"`
	UnavailableRetries int                          `json:"unavailable_retries,omitempty"`
	Slots              []AttributionProbeCheckpoint `json:"slots,omitempty"`
	RemainingBudgetMS  int64                        `json:"remaining_budget_ms"`
	ProbeAuthorization string                       `json:"probe_authorization,omitempty"`
}

// Slots retain challenge order even when requests complete in a different order.
// Only explicit 503 waits survive a lease release; ordinary retries stay bounded
// by the round's shared execution budget.
type AttributionProbeCheckpoint struct {
	Output             *AttributionOutput `json:"output,omitempty"`
	OrdinaryRetries    int                `json:"ordinary_retries,omitempty"`
	UnavailableRetries int                `json:"unavailable_retries,omitempty"`
	NextAttemptAt      *time.Time         `json:"next_attempt_at,omitempty"`
}
type AttributionSummary struct {
	Latest                        *AttributionJob `json:"latest,omitempty"`
	Active                        *AttributionJob `json:"active,omitempty"`
	SkipReason                    string          `json:"skip_reason,omitempty"`
	SchedulingPausedByAttribution bool            `json:"scheduling_paused_by_attribution"`
}
type AttributionPage struct {
	Items     []*AttributionJob `json:"items"`
	Total     int               `json:"total"`
	Page      int               `json:"page"`
	PageSize  int               `json:"page_size"`
	Queued    int               `json:"queued"`
	Running   int               `json:"running"`
	RetryWait int               `json:"retry_wait"`
}

type AttributionRepository interface {
	Config(context.Context) (AttributionConfig, error)
	SaveConfig(context.Context, AttributionConfig) (AttributionConfig, error)
	Enqueue(context.Context, []int64, bool, ...AttributionProbeOptions) ([]*AttributionJob, error)
	EnqueueNewAccounts(context.Context) error
	Claim(context.Context) (*AttributionJob, error)
	Heartbeat(context.Context, *AttributionJob) (bool, error)
	Validate(context.Context, *AttributionJob) (bool, error)
	SaveCheckpoint(context.Context, *AttributionJob) (bool, error)
	DeferRetry(context.Context, *AttributionJob, time.Time) (bool, error)
	Cancel(context.Context, int64) (*AttributionJob, error)
	Finish(context.Context, *AttributionJob) error
	List(context.Context, int64, int, int) (*AttributionPage, error)
	Get(context.Context, int64) (*AttributionJob, error)
	Summaries(context.Context, []int64) (map[int64]*AttributionSummary, error)
}
