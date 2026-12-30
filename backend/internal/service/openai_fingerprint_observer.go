package service

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// fingerprintObservationCapacity is the fixed process-local ring size. The
// observer is a live diagnostic view rather than durable storage, so keeping a
// bounded window avoids retaining request metadata indefinitely.
const fingerprintObservationCapacity = 500

const fingerprintObservationOutboundIdentityContextKey = "fingerprint_observation_outbound_identity"
const fingerprintObservationFinalWireIdentityContextKey = "fingerprint_observation_final_wire_identity"

const fingerprintObservationTimezonePathMappingContextKey = "fingerprint_observation_timezone_path_mapping"
const fingerprintObservationDailyRootContextKey = "fingerprint_observation_daily_root"

const (
	FingerprintObservationEventHTTP        = "http_request"
	FingerprintObservationEventWSHandshake = "ws_handshake"
	FingerprintObservationEventWSFrame     = "ws_response_create"
)

// FingerprintObservationEntry captures a final OpenAI request or WS send event
// while observation is enabled. Hierarchical fields require Codex provenance;
// ordinary API-key requests can report timezone/header data without inventing
// a server-owned session or thread UUID.
type FingerprintObservationEntry struct {
	SequenceID                   uint64                         `json:"sequence_id"`
	Timestamp                    time.Time                      `json:"timestamp"`
	UserID                       int64                          `json:"user_id"`
	Username                     string                         `json:"username"`
	Email                        string                         `json:"email"`
	APIKeyID                     int64                          `json:"api_key_id"`
	APIKeyName                   string                         `json:"api_key_name"`
	AccountID                    int64                          `json:"account_id"`
	AccountName                  string                         `json:"account_name"`
	Pinned                       bool                           `json:"pinned"`
	ClientReportedInstallationID string                         `json:"client_reported_installation_id"`
	OutboundInstallationID       string                         `json:"outbound_installation_id"`
	RoutingOSFamily              string                         `json:"routing_os_family,omitempty"`
	RoutingOSSource              string                         `json:"routing_os_source,omitempty"`
	SessionID                    string                         `json:"session_id"`
	ThreadID                     string                         `json:"thread_id"`
	ParentThreadID               string                         `json:"parent_thread_id"`
	ForkedFromThreadID           string                         `json:"forked_from_thread_id"`
	ForkedFromOrdinalExclusive   *uint64                        `json:"forked_from_ordinal_exclusive,omitempty"`
	ParentTurnID                 string                         `json:"parent_turn_id"`
	RootTurnID                   string                         `json:"root_turn_id"`
	TurnID                       string                         `json:"turn_id"`
	TurnStartedAtUnixMS          int64                          `json:"turn_started_at_unix_ms,omitempty"`
	WindowID                     string                         `json:"window_id"`
	WindowNumber                 *uint64                        `json:"window_number,omitempty"`
	ContextWindowID              string                         `json:"context_window_id"`
	AgentName                    string                         `json:"agent_name"`
	SubagentKind                 string                         `json:"subagent_kind"`
	OpenAISubagent               string                         `json:"openai_subagent"`
	ThreadSource                 string                         `json:"thread_source"`
	TurnTrigger                  string                         `json:"turn_trigger"`
	Sandbox                      string                         `json:"sandbox"`
	SandboxMode                  string                         `json:"sandbox_mode"`
	AutoReviewEnabled            *bool                          `json:"auto_review_enabled,omitempty"`
	NodeREPLAutoReviewRequired   *bool                          `json:"node_repl_auto_review_required,omitempty"`
	NodeREPLDisabled             *bool                          `json:"node_repl_disabled,omitempty"`
	Workspaces                   []string                       `json:"workspaces,omitempty"`
	RequestKind                  CodexWireRequestKind           `json:"request_kind,omitempty"`
	HistoryIngestRequested       *bool                          `json:"history_ingest_requested,omitempty"`
	HistoryInitialization        CodexHistoryInitialization     `json:"history_initialization,omitempty"`
	GuardianRecordedItems        *bool                          `json:"guardian_recorded_items,omitempty"`
	AnalyticsEnabled             *bool                          `json:"analytics_enabled,omitempty"`
	MCPAttribution               *FingerprintMCPAttribution     `json:"mcp_attribution,omitempty"`
	PromptCacheKey               *FingerprintPromptCacheKey     `json:"prompt_cache_key,omitempty"`
	Compaction                   *CodexCompactionTurnMetadata   `json:"compaction,omitempty"`
	ToolNamespacesInfo           []FingerprintToolNamespace     `json:"tool_namespaces_info,omitempty"`
	MetadataStatus               *FingerprintMetadataStatus     `json:"metadata_status,omitempty"`
	MetadataBudget               *FingerprintMetadataBudget     `json:"metadata_budget,omitempty"`
	TraceContext                 *FingerprintTraceContext       `json:"trace_context,omitempty"`
	DailyFixedRootEnabled        bool                           `json:"daily_fixed_root_enabled"`
	DailyFixedRootKind           string                         `json:"daily_fixed_root_kind,omitempty"`
	DailyFixedRootBusinessDate   string                         `json:"daily_fixed_root_business_date,omitempty"`
	DailyFixedRootSlotIndex      int                            `json:"daily_fixed_root_slot_index,omitempty"`
	DailyFixedRootSessionID      string                         `json:"daily_fixed_root_session_id,omitempty"`
	DailyFixedRootOSFamily       string                         `json:"daily_fixed_root_os_family,omitempty"`
	UserAgent                    string                         `json:"user_agent"`
	Originator                   string                         `json:"originator"`
	OpenAIBeta                   string                         `json:"openai_beta"`
	Version                      string                         `json:"version"`
	InboundEndpoint              string                         `json:"inbound_endpoint"`
	EventKind                    string                         `json:"event_kind,omitempty"`
	TimezoneTarget               string                         `json:"timezone_target,omitempty"`
	EgressLocation               *OpenAIEgressLocationSnapshot  `json:"egress_location,omitempty"`
	InboundTimezoneObservations  *TimezoneScanResult            `json:"inbound_timezone_observations,omitempty"`
	OutboundTimezoneObservations *TimezoneScanResult            `json:"outbound_timezone_observations,omitempty"`
	TimezoneConversions          []TimezoneConversion           `json:"timezone_conversions,omitempty"`
	TimezoneComparisonStatus     string                         `json:"timezone_comparison_status,omitempty"`
	OutboundCodexResidency       string                         `json:"outbound_codex_residency"`
	OutboundCodexResidencySource string                         `json:"outbound_codex_residency_source,omitempty"`
	RequestIntegrity             *RequestIntegrityObservation   `json:"request_integrity,omitempty"`
	ConversionCheck              *apicompat.ChatConversionCheck `json:"conversion_check,omitempty"`
	ResponseEvidence             *CodexModelEvidence            `json:"response_evidence,omitempty"`
	RuntimeTimingMetrics         *FingerprintTimingMetrics      `json:"runtime_timing_metrics,omitempty"`
	GuardianRequest              *FingerprintGuardianRequest    `json:"guardian_request,omitempty"`
	ServiceTierPolicy            *FingerprintServiceTierPolicy  `json:"service_tier_policy,omitempty"`
	Daybreak                     *OpenAIDaybreakObservation     `json:"daybreak,omitempty"`

	GuardianClassifierSourceThreadID string            `json:"guardian_classifier_source_thread_id,omitempty"`
	ExtraMetadata                    map[string]string `json:"extra_metadata,omitempty"`
}

// OpenAIDailyRootObservation is request-local provenance written only after a
// daily root was successfully resolved and projected onto the outbound turn.
type OpenAIDailyRootObservation struct {
	Enabled      bool
	OSFamily     string
	Kind         string
	BusinessDate string
	SlotIndex    int
	SessionID    string
}

func setOpenAIDailyRootObservation(c *gin.Context, value OpenAIDailyRootObservation) {
	globalDailyFixedRootEnabled.Store(value.Enabled)
	if c != nil {
		c.Set(fingerprintObservationDailyRootContextKey, value)
	}
}

func IsOpenAIOAuthDailyFixedRootEnabled() bool { return globalDailyFixedRootEnabled.Load() }

func openAIDailyRootObservationFromContext(c *gin.Context) (OpenAIDailyRootObservation, bool) {
	if c == nil {
		return OpenAIDailyRootObservation{}, false
	}
	value, ok := c.Get(fingerprintObservationDailyRootContextKey)
	if !ok {
		return OpenAIDailyRootObservation{}, false
	}
	result, ok := value.(OpenAIDailyRootObservation)
	return result, ok && result.Enabled
}

// Routing diagnostics describe a frozen identity selection only when its UA
// actually reached the wire. They never infer an installation from a UA alone.
func populateFingerprintObservationOS(entry *FingerprintObservationEntry, plan *OpenAIOAuthIdentityPlan) {
	entry.RoutingOSFamily, entry.RoutingOSSource = "", ""
	if plan == nil || plan.OSFamily == "" || entry.UserAgent == "" ||
		entry.UserAgent != strings.TrimSpace(plan.ClientIdentity.UserAgent) {
		return
	}
	entry.RoutingOSFamily, entry.RoutingOSSource = plan.OSFamily, plan.OSSource
}

func populateFingerprintObservationDailyRoot(entry *FingerprintObservationEntry, daily OpenAIDailyRootObservation) {
	entry.DailyFixedRootEnabled = false
	entry.DailyFixedRootKind, entry.DailyFixedRootBusinessDate = "", ""
	entry.DailyFixedRootSlotIndex = 0
	entry.DailyFixedRootSessionID, entry.DailyFixedRootOSFamily = "", ""
	if !daily.Enabled || entry.SessionID == "" || entry.SessionID != daily.SessionID {
		return
	}
	entry.DailyFixedRootEnabled = true
	entry.DailyFixedRootKind, entry.DailyFixedRootBusinessDate = daily.Kind, daily.BusinessDate
	entry.DailyFixedRootSlotIndex, entry.DailyFixedRootSessionID = daily.SlotIndex, entry.SessionID
	entry.DailyFixedRootOSFamily = daily.OSFamily
}

// FingerprintObservationThreadNode groups final wire observations for one
// UUIDv7 thread. Observations and child threads are ordered newest first.
type FingerprintObservationThreadNode struct {
	ThreadID           string                        `json:"thread_id"`
	ParentThreadID     string                        `json:"parent_thread_id"`
	ForkedFromThreadID string                        `json:"forked_from_thread_id"`
	Relation           OpenAICodexTurnRelation       `json:"relation"`
	FirstObservedAt    time.Time                     `json:"first_observed_at"`
	LastObservedAt     time.Time                     `json:"last_observed_at"`
	ObservationCount   int                           `json:"observation_count"`
	Observations       []FingerprintObservationEntry `json:"observations"`
}

// FingerprintObservationSessionNode is the pagination unit exposed by the
// admin fingerprint view. Actor fields are snapshots from the newest record in
// the group; the grouping key itself uses only immutable numeric IDs plus the
// outbound session UUID.
type FingerprintObservationSessionNode struct {
	UserID                 int64                               `json:"user_id"`
	Username               string                              `json:"username"`
	Email                  string                              `json:"email"`
	APIKeyID               int64                               `json:"api_key_id"`
	APIKeyName             string                              `json:"api_key_name"`
	SessionID              string                              `json:"session_id"`
	FirstObservedAt        time.Time                           `json:"first_observed_at"`
	LastObservedAt         time.Time                           `json:"last_observed_at"`
	ObservationCount       int                                 `json:"observation_count"`
	RootThread             *FingerprintObservationThreadNode   `json:"root_thread"`
	IndependentThreads     []*FingerprintObservationThreadNode `json:"independent_threads,omitempty"`
	ChildThreads           []*FingerprintObservationThreadNode `json:"child_threads"`
	UnthreadedObservations []FingerprintObservationEntry       `json:"unthreaded_observations"`
}

// FingerprintObservationPage is a stable, sequence-bounded session snapshot.
// SnapshotSeq is returned by page one and can be supplied for later pages so
// newly arriving records cannot move existing groups between pages.
type FingerprintObservationPage struct {
	Items       []FingerprintObservationSessionNode `json:"items"`
	Total       int                                 `json:"total"`
	Page        int                                 `json:"page"`
	PageSize    int                                 `json:"page_size"`
	Pages       int                                 `json:"pages"`
	SnapshotSeq uint64                              `json:"snapshot_seq"`
}

// fingerprintObserver is a process-level ring buffer gated by an atomic
// switch. Record keeps the normal request path to one atomic load when the
// feature is disabled. Turning the switch off also scrubs every slot, not just
// the logical head/size, so sensitive diagnostic values do not remain in heap
// memory after the observation window is closed.
type fingerprintObserver struct {
	enabled atomic.Bool

	mu   sync.Mutex
	ring []FingerprintObservationEntry
	head int
	size int
	seq  uint64
}

var globalFingerprintObserver = &fingerprintObserver{
	ring: make([]FingerprintObservationEntry, fingerprintObservationCapacity),
}
var globalDailyFixedRootEnabled atomic.Bool

// SetFingerprintObservationEnabled publishes the observation toggle. Disabling
// observation synchronously clears and scrubs the ring buffer.
func SetFingerprintObservationEnabled(enabled bool) {
	o := globalFingerprintObserver
	if o == nil {
		syncCodexContextObservationEnabled(enabled)
		if !enabled {
			globalFingerprintObservationSnapshotStore.clear()
		}
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.setEnabledLocked(enabled)
	syncCodexContextObservationEnabled(enabled)
	if !enabled {
		// Keep the observer lock held while clearing snapshots. Snapshot creation
		// takes the locks in the same order, so a concurrent creator cannot copy
		// old ring entries and install them after this scrub has completed.
		globalFingerprintObservationSnapshotStore.clear()
	}
}

// IsFingerprintObservationEnabled reports the current observation state.
func IsFingerprintObservationEnabled() bool {
	return globalFingerprintObserver.enabled.Load()
}

// SnapshotFingerprintObservations returns the newest entries first. A positive
// limit caps the result; a non-positive limit returns all buffered entries.
func SnapshotFingerprintObservations(limit int) []FingerprintObservationEntry {
	return globalFingerprintObserver.snapshot(limit)
}

// SnapshotFingerprintObservationSessions returns a page of root sessions.
// Invalid pagination values are normalized here as well as in the HTTP
// handler so internal callers receive the same bounded behavior.
func SnapshotFingerprintObservationSessions(page, pageSize int, snapshotSeq uint64) FingerprintObservationPage {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	} else if pageSize > 100 {
		pageSize = 100
	}

	entries, highWater := globalFingerprintObserver.snapshotThrough(snapshotSeq)
	sessions := aggregateFingerprintObservationSessions(entries)
	total := len(sessions)
	pages := (total + pageSize - 1) / pageSize
	if pages < 1 {
		pages = 1
	}
	start := total
	if page <= pages {
		start = (page - 1) * pageSize
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	items := make([]FingerprintObservationSessionNode, end-start)
	copy(items, sessions[start:end])
	return FingerprintObservationPage{
		Items:       items,
		Total:       total,
		Page:        page,
		PageSize:    pageSize,
		Pages:       pages,
		SnapshotSeq: highWater,
	}
}

func (o *fingerprintObserver) setEnabled(enabled bool) {
	if o == nil {
		return
	}
	// Serialize state transitions with record/snapshot. The atomic flag keeps
	// the disabled hot path cheap, while the lock gives concurrent enable/
	// disable calls a deterministic order and prevents an older disable from
	// clearing a newer enable's state after it returns.
	o.mu.Lock()
	defer o.mu.Unlock()
	o.setEnabledLocked(enabled)
}

func (o *fingerprintObserver) setEnabledLocked(enabled bool) {
	o.enabled.Store(enabled)
	if !enabled {
		for i := range o.ring {
			scrubFingerprintObservationEntry(&o.ring[i])
		}
		o.head = 0
		o.size = 0
	}
}

func (o *fingerprintObserver) record(entry FingerprintObservationEntry) uint64 {
	if o == nil || !o.enabled.Load() {
		return 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	// A disable may have raced the fast-path load above. Re-check while holding
	// the same lock used by setEnabled so a disabled observer stays empty.
	if !o.enabled.Load() || len(o.ring) == 0 {
		return 0
	}
	o.seq++
	entry.SequenceID = o.seq
	owned := cloneFingerprintObservationEntry(entry)
	scrubFingerprintObservationEntry(&o.ring[o.head])
	o.ring[o.head] = owned
	o.head = (o.head + 1) % len(o.ring)
	if o.size < len(o.ring) {
		o.size++
	}
	return entry.SequenceID
}

func (o *fingerprintObserver) snapshotThrough(snapshotSeq uint64) ([]FingerprintObservationEntry, uint64) {
	if o == nil {
		return []FingerprintObservationEntry{}, 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	highWater := snapshotSeq
	if highWater == 0 || highWater > o.seq {
		highWater = o.seq
	}
	if len(o.ring) == 0 || o.size == 0 {
		return []FingerprintObservationEntry{}, highWater
	}
	out := make([]FingerprintObservationEntry, 0, o.size)
	for i := 0; i < o.size; i++ {
		idx := (o.head - 1 - i + len(o.ring)) % len(o.ring)
		entry := o.ring[idx]
		if entry.SequenceID <= highWater {
			out = append(out, cloneFingerprintObservationEntry(entry))
		}
	}
	return out, highWater
}

type fingerprintObservationSessionGroupKey struct {
	UserID    int64
	APIKeyID  int64
	SessionID string
	UniqueSeq uint64
}

type fingerprintObservationSessionAccumulator struct {
	node     FingerprintObservationSessionNode
	threads  map[string]*FingerprintObservationThreadNode
	root     *FingerprintObservationThreadNode
	nonRoots []*FingerprintObservationThreadNode
}

func (entry FingerprintObservationEntry) threadRelation() OpenAICodexTurnRelation {
	if entry.SessionID != "" && entry.ThreadID == entry.SessionID {
		return OpenAICodexTurnRelationRoot
	}
	if entry.DailyFixedRootEnabled && entry.SessionID != "" && entry.ThreadID != "" &&
		entry.ParentThreadID == "" && entry.ForkedFromThreadID == "" && entry.ParentTurnID == "" &&
		entry.SubagentKind == "" && entry.OpenAISubagent == "" && entry.GuardianClassifierSourceThreadID == "" {
		return OpenAICodexTurnRelationIndependent
	}
	return OpenAICodexTurnRelationDescendant
}

func aggregateFingerprintObservationSessions(entries []FingerprintObservationEntry) []FingerprintObservationSessionNode {
	if len(entries) == 0 {
		return []FingerprintObservationSessionNode{}
	}
	groups := make(map[fingerprintObservationSessionGroupKey]*fingerprintObservationSessionAccumulator, len(entries))
	ordered := make([]*fingerprintObservationSessionAccumulator, 0, len(entries))
	for _, entry := range entries {
		key := fingerprintObservationSessionGroupKey{
			UserID:    entry.UserID,
			APIKeyID:  entry.APIKeyID,
			SessionID: entry.SessionID,
		}
		if entry.SessionID == "" {
			// Legacy/disabled identity rows must remain distinct. Coalescing all
			// empty IDs would create a synthetic shared session that never existed.
			key.UniqueSeq = entry.SequenceID
		}
		group := groups[key]
		if group == nil {
			group = &fingerprintObservationSessionAccumulator{
				node: FingerprintObservationSessionNode{
					UserID:                 entry.UserID,
					Username:               entry.Username,
					Email:                  entry.Email,
					APIKeyID:               entry.APIKeyID,
					APIKeyName:             entry.APIKeyName,
					SessionID:              entry.SessionID,
					FirstObservedAt:        entry.Timestamp,
					LastObservedAt:         entry.Timestamp,
					ChildThreads:           []*FingerprintObservationThreadNode{},
					UnthreadedObservations: []FingerprintObservationEntry{},
				},
				threads: make(map[string]*FingerprintObservationThreadNode),
			}
			groups[key] = group
			ordered = append(ordered, group)
		}
		group.node.ObservationCount++
		if entry.Timestamp.Before(group.node.FirstObservedAt) {
			group.node.FirstObservedAt = entry.Timestamp
		}
		if entry.Timestamp.After(group.node.LastObservedAt) {
			group.node.LastObservedAt = entry.Timestamp
		}
		if entry.ThreadID == "" {
			group.node.UnthreadedObservations = append(group.node.UnthreadedObservations, entry)
			continue
		}
		thread := group.threads[entry.ThreadID]
		if thread == nil {
			relation := entry.threadRelation()
			thread = &FingerprintObservationThreadNode{
				ThreadID:           entry.ThreadID,
				ParentThreadID:     entry.ParentThreadID,
				ForkedFromThreadID: entry.ForkedFromThreadID,
				Relation:           relation,
				FirstObservedAt:    entry.Timestamp,
				LastObservedAt:     entry.Timestamp,
				Observations:       []FingerprintObservationEntry{},
			}
			group.threads[entry.ThreadID] = thread
			if relation == OpenAICodexTurnRelationRoot {
				group.root = thread
			} else {
				group.nonRoots = append(group.nonRoots, thread)
			}
		}
		if thread.Relation == OpenAICodexTurnRelationIndependent && entry.threadRelation() == OpenAICodexTurnRelationDescendant {
			thread.Relation = OpenAICodexTurnRelationDescendant
		}
		thread.ObservationCount++
		thread.Observations = append(thread.Observations, entry)
		if thread.ParentThreadID == "" {
			thread.ParentThreadID = entry.ParentThreadID
		}
		if thread.ForkedFromThreadID == "" {
			thread.ForkedFromThreadID = entry.ForkedFromThreadID
		}
		if entry.Timestamp.Before(thread.FirstObservedAt) {
			thread.FirstObservedAt = entry.Timestamp
		}
		if entry.Timestamp.After(thread.LastObservedAt) {
			thread.LastObservedAt = entry.Timestamp
		}
	}

	out := make([]FingerprintObservationSessionNode, 0, len(ordered))
	for _, group := range ordered {
		group.node.RootThread = group.root
		for _, thread := range group.nonRoots {
			if thread.Relation == OpenAICodexTurnRelationIndependent {
				group.node.IndependentThreads = append(group.node.IndependentThreads, thread)
				continue
			}
			group.node.ChildThreads = append(group.node.ChildThreads, thread)
		}
		out = append(out, group.node)
	}
	return out
}

func (o *fingerprintObserver) snapshot(limit int) []FingerprintObservationEntry {
	if o == nil {
		return []FingerprintObservationEntry{}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.snapshotLocked(limit)
}

func (o *fingerprintObserver) snapshotLocked(limit int) []FingerprintObservationEntry {
	if len(o.ring) == 0 || o.size == 0 {
		return []FingerprintObservationEntry{}
	}
	n := o.size
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]FingerprintObservationEntry, 0, n)
	for i := 0; i < n; i++ {
		idx := (o.head - 1 - i + len(o.ring)) % len(o.ring)
		out = append(out, cloneFingerprintObservationEntry(o.ring[idx]))
	}
	return out
}

// NormalizeFingerprintObservationUUIDv7 returns raw when it is a canonical
// lowercase RFC4122 UUIDv7; malformed, legacy, non-canonical, or empty values
// become "". This is intentionally independent for session and thread IDs.
func NormalizeFingerprintObservationUUIDv7(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed != raw {
		return ""
	}
	id, err := uuid.Parse(trimmed)
	if err != nil || id.Version() != uuid.Version(7) || id.Variant() != uuid.RFC4122 || id.String() != trimmed {
		return ""
	}
	return trimmed
}

// ValidateFingerprintObservationUUIDv7 reports whether raw is a canonical
// lowercase RFC4122 UUIDv7.
func ValidateFingerprintObservationUUIDv7(raw string) bool {
	return NormalizeFingerprintObservationUUIDv7(raw) != ""
}

// normalizeTrustedObservationIdentity accepts canonical UUIDv7 values and
// opaque legacy identities that were already resolved by the server plan. The
// observer still records only a value that is present on the final wire; this
// helper merely avoids dropping a real legacy value because it is not UUIDv7.
func normalizeTrustedObservationIdentity(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed != raw || strings.IndexFunc(trimmed, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	}) >= 0 {
		return ""
	}
	if canonical := NormalizeFingerprintObservationUUIDv7(trimmed); canonical != "" {
		return canonical
	}
	return trimmed
}

// setFingerprintObservationOutboundIdentity marks the hierarchical UUIDs owned
// by the final server-side writer for this request. The observer uses them only as
// provenance: values are still read back from the finalized wire headers/body.
// This prevents a client-supplied UUIDv7 from being retained while legacy mode
// is active or when no server-owned identity was created.
func setFingerprintObservationOutboundIdentity(c *gin.Context, identity OpenAICodexTurnIdentity) {
	if c == nil {
		return
	}
	if ValidateOpenAICodexTurnIdentity(identity) != nil {
		// An invalid replacement must not leave trusted identity from an earlier
		// build on a reused context.
		clearFingerprintObservationOutboundIdentity(c)
		return
	}
	c.Set(fingerprintObservationOutboundIdentityContextKey, identity)
}

func setFingerprintObservationFinalWireIdentity(c *gin.Context) {
	if c != nil {
		c.Set(fingerprintObservationFinalWireIdentityContextKey, true)
	}
}

func fingerprintObservationFinalWireIdentity(c *gin.Context) bool {
	if c == nil {
		return false
	}
	value, ok := c.Get(fingerprintObservationFinalWireIdentityContextKey)
	marked, valid := value.(bool)
	return ok && valid && marked
}

// clearFingerprintObservationOutboundIdentity removes the request-local
// provenance marker before a new outbound build starts. Gin contexts are
// normally request-scoped, but Responses retries, compatibility bridges, and
// WS reconnects can reuse one context for multiple final wire builds. Without
// clearing, a later legacy/fallback build could accidentally use an earlier
// identity for client_metadata observation fallback.
func clearFingerprintObservationOutboundIdentity(c *gin.Context) {
	if c != nil {
		c.Set(fingerprintObservationOutboundIdentityContextKey, nil)
		c.Set(fingerprintObservationFinalWireIdentityContextKey, nil)
	}
}

func fingerprintObservationOutboundIdentityFromContext(c *gin.Context) (OpenAICodexTurnIdentity, bool) {
	if c == nil {
		return OpenAICodexTurnIdentity{}, false
	}
	raw, ok := c.Get(fingerprintObservationOutboundIdentityContextKey)
	if !ok {
		return OpenAICodexTurnIdentity{}, false
	}
	identity, ok := raw.(OpenAICodexTurnIdentity)
	if !ok || ValidateOpenAICodexTurnIdentity(identity) != nil {
		return OpenAICodexTurnIdentity{}, false
	}
	return identity, true
}

// fingerprintObservationTrustedIdentity resolves the final server-owned
// identity for observation. Compatibility bridges may clear the short-lived
// provenance marker while retaining the immutable finalized plan. The plan is
// used only to validate which final-wire values belong to this request; it is
// never copied into the observation when a carrier is absent.
func fingerprintObservationTrustedIdentity(c *gin.Context, account *Account) (OpenAICodexTurnIdentity, bool) {
	if !usesOpenAICodexIdentityProtocol(account) {
		return OpenAICodexTurnIdentity{}, false
	}
	identity, trusted := fingerprintObservationOutboundIdentityFromContext(c)
	// A short-lived marker can survive a reused context on API-key transports;
	// only the immutable finalized plan is authoritative there.
	if trusted && account.IsOpenAIOAuth() {
		return identity, true
	}
	if plan, ok := OpenAIOAuthIdentityPlanFromContext(c); ok && plan.TurnIdentityEnabled && ValidateOpenAICodexTurnIdentity(plan.TurnIdentity) == nil {
		return plan.TurnIdentity, true
	}
	return OpenAICodexTurnIdentity{}, false
}

// Package-local aliases keep the validator convenient for the observer's
// focused tests and match the naming style of the surrounding OpenAI helpers.
func normalizeFingerprintUUIDv7(raw string) string {
	return NormalizeFingerprintObservationUUIDv7(raw)
}

func normalizeFingerprintObservationUUIDv7(raw string) string {
	return NormalizeFingerprintObservationUUIDv7(raw)
}

func validateFingerprintUUIDv7(raw string) bool {
	return ValidateFingerprintObservationUUIDv7(raw)
}

// recordFingerprintObservation writes a finalized per-request entry. Callers
// must invoke it only at the last header-writing boundary for a physical
// OpenAI send.
func (s *OpenAIGatewayService) recordFingerprintObservation(c *gin.Context, account *Account, pin installationIDResolution, outbound http.Header) {
	s.recordFingerprintObservationWithBody(c, account, pin, outbound, nil)
}

// recordFingerprintObservationWithBody is used by the compatibility bridges,
// where the final Responses body is available alongside the finalized headers.
// Headers remain authoritative; client_metadata is only a fallback for a
// schema path that carries server-owned identity in the body but not aliases
// in the wire header set.
func (s *OpenAIGatewayService) recordFingerprintObservationWithBody(c *gin.Context, account *Account, pin installationIDResolution, outbound http.Header, body []byte, daybreakDecision ...string) {
	s.recordFingerprintObservationWithBodyAndTierPolicy(c, account, pin, outbound, body,
		fingerprintServiceTierPolicyFromContext(c, account, len(body) > 0), daybreakDecision...)
}

func (s *OpenAIGatewayService) recordFingerprintObservationWithBodyAndTierPolicy(c *gin.Context, account *Account, pin installationIDResolution, outbound http.Header, body []byte, tierPolicy *FingerprintServiceTierPolicy, daybreakDecision ...string) {
	evidence := beginOpenAIResponseEvidence(c, responseEvidenceModelFromBody(body))
	s.recordOpenAIFinalHTTPObservation(c, account, pin, outbound, body, tierPolicy, evidence, daybreakDecision...)
}

func (s *OpenAIGatewayService) recordOpenAIFinalHTTPObservation(c *gin.Context, account *Account, pin installationIDResolution, outbound http.Header, body []byte, tierPolicy *FingerprintServiceTierPolicy, evidence *openAIResponseEvidenceState, daybreakDecision ...string) {
	state, _ := RequestTimezoneStateFromContext(c)
	integrity := s.observeOpenAIRequestIntegrity(c, account, outbound, body, "http", state)
	if !fingerprintObservationAccountEnabled(account) {
		return
	}
	trustedIdentity, hasTrustedIdentity := fingerprintObservationTrustedIdentity(c, account)
	if !usesOpenAICodexIdentityProtocol(account) {
		hasTrustedIdentity = false
		pin = installationIDResolution{}
	}
	entry := buildFingerprintObservationEntry(c, account, pin, outbound, body, trustedIdentity, hasTrustedIdentity, true, tierPolicy)
	entry.EventKind = FingerprintObservationEventHTTP
	if account.UsesOpenAICodexProtocol() && c != nil && c.GetBool(openAIHTTPTraceContextProjectedKey) {
		entry.TraceContext = fingerprintOpenAITraceContext(c, outbound, FingerprintObservationEventHTTP)
	}
	entry.Daybreak = observeOpenAIDaybreak(body, daybreakDecision...)
	entry.RequestIntegrity = integrity
	entry.ConversionCheck = GetOpenAIChatConversionCheck(c)
	entry.OutboundCodexResidencySource = "request_headers"
	paths := openAIRequestTimezoneFinalObservationPaths(c, state, body)
	populateFingerprintObservationTimezones(&entry, state, body, paths)
	initialEvidence := evidence.snapshot()
	entry.ResponseEvidence = &initialEvidence
	bindOpenAIResponseEvidence(evidence, globalFingerprintObserver.record(entry))
}

func fingerprintObservationAccountEnabled(account *Account) bool {
	return globalFingerprintObserver != nil && globalFingerprintObserver.enabled.Load() && account != nil &&
		(account.Platform == PlatformOpenAI || account.UsesOpenAICodexProtocol())
}

func buildFingerprintObservationEntry(c *gin.Context, account *Account, pin installationIDResolution, outbound http.Header,
	body []byte, trustedIdentity OpenAICodexTurnIdentity, hasTrustedIdentity, identityHeaders bool, tierPolicy ...*FingerprintServiceTierPolicy) FingerprintObservationEntry {
	actor := fingerprintObservationActorFromContext(c)
	var policy *FingerprintServiceTierPolicy
	if len(tierPolicy) > 0 {
		if tierPolicy[0] != nil && len(body) > 0 {
			copy := *tierPolicy[0]
			policy = &copy
		}
	} else {
		policy = fingerprintServiceTierPolicyFromContext(c, account, len(body) > 0)
	}
	entry := FingerprintObservationEntry{
		Timestamp:                    time.Now(),
		UserID:                       actor.UserID,
		Username:                     actor.Username,
		Email:                        actor.Email,
		APIKeyID:                     actor.APIKeyID,
		APIKeyName:                   actor.APIKeyName,
		AccountID:                    account.ID,
		AccountName:                  account.Name,
		Pinned:                       pin.Enabled,
		ClientReportedInstallationID: pin.ClientID,
		OutboundInstallationID:       pin.OutboundID,
		RuntimeTimingMetrics:         observeOpenAITimingMetrics(outbound, FingerprintObservationEventHTTP),
		GuardianRequest:              observeOpenAIGuardianRequest(account, outbound, nil),
		ServiceTierPolicy:            policy,
	}
	bodyView := parseFingerprintObservationBodyView(body)
	carriers := fingerprintFinalMetadataCarriersFromView(outbound, bodyView)
	profile := finalFingerprintCodexWireProfileFromView(outbound, bodyView, carriers)
	populateFingerprintObservationMetadataFromCarriers(&entry, carriers)
	entry.MetadataBudget = observeFingerprintMetadataBudget(outbound, carriers)
	if plan, ok := OpenAIOAuthIdentityPlanFromContext(c); ok && plan.WireProfile.Finalized && entry.MetadataBudget != nil {
		entry.MetadataBudget.RemotesTrimmed = observeCodexMetadataRemotesTrimmed(plan.WireProfile.Workspaces, outbound, carriers)
	}
	populateFingerprintObservationBodyMetadataFromView(&entry, bodyView, profile)
	if !pin.Enabled {
		// Without installation pinning the client-reported value is forwarded
		// unchanged, including body-only client_metadata values. Preserve the old
		// observer semantics; a finalized outbound header still wins below.
		entry.OutboundInstallationID = pin.ClientID
	}
	sessionHeaderPresent := false
	threadHeaderPresent := false
	parentHeaderPresent := false
	forkHeaderPresent := false
	{
		entry.WindowID = profile.WindowID
		entry.WindowNumber = profile.WindowNumber
		entry.ContextWindowID = profile.ContextWindowID
		entry.GuardianClassifierSourceThreadID = profile.GuardianClassifierSourceThreadID
		entry.ExtraMetadata = fingerprintObservationExtraMetadata(profile.ExtraMetadata)
		entry.TurnID = profile.TurnID.Value
		entry.TurnStartedAtUnixMS = profile.TurnStartedAtUnixMS
		entry.ParentTurnID = profile.TurnLineage.ParentTurnID.Value
		entry.RootTurnID = profile.TurnLineage.RootTurnID.Value
		entry.ForkedFromOrdinalExclusive = profile.TurnLineage.ForkedFromOrdinalExclusive
		entry.AgentName = profile.AgentName
		entry.SubagentKind = profile.SubagentKind
		entry.OpenAISubagent = profile.SubagentHeader
		entry.ThreadSource = profile.ThreadSource
		entry.TurnTrigger = profile.TurnTrigger
		entry.Sandbox = profile.Sandbox
		entry.SandboxMode = profile.SandboxMode
		entry.AutoReviewEnabled = profile.AutoReviewEnabled
		entry.NodeREPLAutoReviewRequired = profile.NodeREPLAutoReviewRequired
		entry.NodeREPLDisabled = profile.NodeREPLDisabled
		entry.Workspaces = displayableCodexWorkspaces(profile.Workspaces)
		if !hasTrustedIdentity {
			entry.TurnID, entry.ParentTurnID, entry.RootTurnID = "", "", ""
			entry.TurnStartedAtUnixMS, entry.WindowID, entry.ContextWindowID = 0, "", ""
			entry.WindowNumber, entry.ForkedFromOrdinalExclusive = nil, nil
			entry.GuardianClassifierSourceThreadID = ""
		}
	}
	if outbound != nil {
		if actual := strings.TrimSpace(outbound.Get(codexInstallationIDKey)); actual != "" {
			entry.OutboundInstallationID = actual
		}
		if hasTrustedIdentity && identityHeaders {
			entry.SessionID, sessionHeaderPresent = fingerprintObservationHeaderUUID(outbound, trustedIdentity.SessionID,
				"session-id", "session_id")
			entry.ThreadID, threadHeaderPresent = fingerprintObservationHeaderUUID(outbound, trustedIdentity.ThreadID,
				"thread-id", "thread_id", "conversation_id", "conversation-id", "x-client-request-id")
			entry.ParentThreadID, parentHeaderPresent = fingerprintObservationHeaderUUID(outbound, trustedIdentity.ParentThreadID,
				"x-codex-parent-thread-id", "parent-thread-id", "parent_thread_id")
			entry.ForkedFromThreadID, forkHeaderPresent = fingerprintObservationHeaderUUID(outbound, trustedIdentity.ForkedFromThreadID,
				"x-codex-forked-from-thread-id", "forked-from-thread-id", "forked_from_thread_id")
			if !sessionHeaderPresent {
				entry.SessionID, sessionHeaderPresent = fingerprintObservationTurnMetadataHeaderUUID(outbound, trustedIdentity.SessionID, "session_id")
			}
			if !threadHeaderPresent {
				entry.ThreadID, threadHeaderPresent = fingerprintObservationTurnMetadataHeaderUUID(outbound, trustedIdentity.ThreadID, "thread_id")
			}
			if !parentHeaderPresent {
				entry.ParentThreadID, parentHeaderPresent = fingerprintObservationTurnMetadataHeaderUUID(outbound, trustedIdentity.ParentThreadID, "parent_thread_id")
			}
			if !forkHeaderPresent {
				entry.ForkedFromThreadID, forkHeaderPresent = fingerprintObservationTurnMetadataHeaderUUID(outbound, trustedIdentity.ForkedFromThreadID, "forked_from_thread_id")
			}
		} else if identityHeaders && fingerprintObservationFinalWireIdentity(c) {
			// The finalizer writes canonical hyphenated identity headers after
			// client-header filtering. If a compatibility bridge loses the
			// request-local plan before observation, these are still real final-wire
			// values and may be recorded after strict UUIDv7 validation. No value is
			// synthesized and body-only client metadata is intentionally ignored here.
			entry.SessionID, sessionHeaderPresent = fingerprintObservationObservedHeaderUUID(outbound, "session-id")
			entry.ThreadID, threadHeaderPresent = fingerprintObservationObservedHeaderUUID(outbound, "thread-id")
			entry.ParentThreadID, parentHeaderPresent = fingerprintObservationObservedHeaderUUID(outbound, "x-codex-parent-thread-id")
		}
		entry.UserAgent = strings.TrimSpace(outbound.Get("user-agent"))
		entry.Originator = strings.TrimSpace(outbound.Get("originator"))
		entry.OpenAIBeta = strings.TrimSpace(outbound.Get("openai-beta"))
		entry.Version = strings.TrimSpace(outbound.Get("version"))
		entry.OutboundCodexResidency = fingerprintObservationHeaderValue(outbound, "x-openai-internal-codex-residency")
	}
	if plan, ok := OpenAIOAuthIdentityPlanFromContext(c); ok &&
		plan.ProjectionMode == OpenAIOAuthIdentityProjectionAlphaSearch {
		// Native alpha/search strips every standalone installation header. Its
		// final turn-metadata header is authoritative even when account pinning is
		// disabled and the legacy observer fallback selected the client value.
		entry.OutboundInstallationID = fingerprintObservationTurnMetadataHeaderInstallationID(outbound)
	}
	if hasTrustedIdentity && len(body) > 0 {
		bodyIdentity := parseFingerprintObservationBodyIdentityFromView(bodyView)
		if entry.SessionID == "" && !sessionHeaderPresent {
			entry.SessionID, _ = bodyIdentity.uuid(trustedIdentity.SessionID, "session_id", "session_id")
		}
		if entry.ThreadID == "" && !threadHeaderPresent {
			entry.ThreadID, _ = bodyIdentity.uuid(trustedIdentity.ThreadID, "thread_id", "thread_id")
		}
		if entry.ParentThreadID == "" && !parentHeaderPresent {
			entry.ParentThreadID, _ = bodyIdentity.uuid(trustedIdentity.ParentThreadID, "parent_thread_id",
				"x-codex-parent-thread-id", "parent_thread_id")
		}
		if entry.ForkedFromThreadID == "" && !forkHeaderPresent {
			entry.ForkedFromThreadID, _ = bodyIdentity.uuid(trustedIdentity.ForkedFromThreadID, "forked_from_thread_id",
				"forked_from_thread_id")
		}
	}
	if plan, ok := OpenAIOAuthIdentityPlanFromContext(c); ok {
		populateFingerprintObservationOS(&entry, &plan)
	}
	if daily, ok := openAIDailyRootObservationFromContext(c); ok {
		populateFingerprintObservationDailyRoot(&entry, daily)
	}
	if c != nil && c.Request != nil {
		path := strings.TrimSpace(c.FullPath())
		if path == "" && c.Request.URL != nil {
			path = c.Request.URL.Path
		}
		entry.InboundEndpoint = c.Request.Method + " " + path
	}
	if !usesOpenAICodexIdentityProtocol(account) {
		entry.SessionID, entry.ThreadID, entry.ParentThreadID, entry.ForkedFromThreadID = "", "", "", ""
		entry.TurnID, entry.ParentTurnID, entry.RootTurnID = "", "", ""
		entry.WindowID, entry.ContextWindowID, entry.AgentName, entry.SubagentKind, entry.OpenAISubagent = "", "", "", "", ""
		entry.GuardianClassifierSourceThreadID, entry.ExtraMetadata = "", nil
		entry.DailyFixedRootEnabled, entry.DailyFixedRootSessionID = false, ""
	}
	return entry
}

func finalFingerprintCodexWireProfile(outbound http.Header, body []byte) CodexWireProfile {
	view := parseFingerprintObservationBodyView(body)
	return finalFingerprintCodexWireProfileFromView(outbound, view, fingerprintFinalMetadataCarriersFromView(outbound, view))
}

func finalFingerprintCodexWireProfileFromView(outbound http.Header, view fingerprintObservationBodyView, carriers []fingerprintMetadataCarrier) CodexWireProfile {
	profile := newCodexWireProfile()
	// Final observations use canonical body metadata, compatibility body metadata,
	// then the physical header. Flat aliases can fill only fields absent from all
	// nested wire carriers; request capture retains its own inbound precedence.
	for _, carrier := range carriers {
		if carrier.valid {
			mergeCodexWireProfileMissing(&profile, parseCodexWireMetadataObject(carrier.fields))
		}
	}
	mergeCodexWireProfileMissing(&profile, CodexWireProfile{
		WindowID:       firstValidOpenAIOutboundSessionHeader(outbound, []string{"x-codex-window-id"}),
		SubagentHeader: firstValidOpenAIOutboundSessionHeader(outbound, []string{"x-openai-subagent"}),
	})
	if root := view.root; view.validObject {
		var clientMetadata map[string]json.RawMessage
		if json.Unmarshal(root["client_metadata"], &clientMetadata) == nil {
			mergeCodexWireProfileMissing(&profile, parseCodexWireFlatMetadata(clientMetadata))
		}
		mergeCodexWireProfileMissing(&profile, parseCodexWireFlatMetadata(root))
	}
	return profile
}

func displayableCodexWorkspaces(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var values []string
	if json.Unmarshal(raw, &values) == nil {
		result := make([]string, 0, len(values))
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" && len(value) <= 256 {
				result = append(result, value)
			}
		}
		return result
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return nil
	}
	result := make([]string, 0, len(object))
	for key := range object {
		if key = strings.TrimSpace(key); key != "" && len(key) <= 256 {
			result = append(result, key)
		}
	}
	return result
}

func fingerprintObservationObservedHeaderUUID(headers http.Header, name string) (string, bool) {
	if headers == nil {
		return "", false
	}
	values := headerValuesCaseInsensitive(headers, name)
	if len(values) == 0 {
		return "", false
	}
	resolved := ""
	for _, raw := range values {
		value := NormalizeFingerprintObservationUUIDv7(strings.TrimSpace(raw))
		if value == "" {
			return "", true
		}
		if resolved != "" && resolved != value {
			return "", true
		}
		resolved = value
	}
	return resolved, true
}

type fingerprintObservationActor struct {
	UserID     int64
	Username   string
	Email      string
	APIKeyID   int64
	APIKeyName string
}

func fingerprintObservationActorFromContext(c *gin.Context) fingerprintObservationActor {
	if c == nil {
		return fingerprintObservationActor{}
	}
	apiKey := getAPIKeyFromContext(c)
	if apiKey == nil {
		return fingerprintObservationActor{}
	}
	actor := fingerprintObservationActor{
		UserID:     apiKey.UserID,
		APIKeyID:   apiKey.ID,
		APIKeyName: apiKey.Name,
	}
	if apiKey.User != nil {
		if actor.UserID == 0 {
			actor.UserID = apiKey.User.ID
		}
		actor.Username = apiKey.User.Username
		actor.Email = apiKey.User.Email
	}
	return actor
}

// recordFingerprintObservationFromContext obtains the installation resolver's
// per-request snapshot and is used by final outbound writers that do not retain
// the local pin value returned by the shared installation boundary.
func (s *OpenAIGatewayService) recordFingerprintObservationFromContext(c *gin.Context, account *Account, outbound http.Header) {
	s.recordFingerprintObservationFromContextWithBody(c, account, outbound, nil)
}

func (s *OpenAIGatewayService) recordFingerprintObservationFromContextWithBody(c *gin.Context, account *Account, outbound http.Header, body []byte, daybreakDecision ...string) {
	s.recordFingerprintObservationFromContextWithBodyAndTierPolicy(c, account, outbound, body,
		fingerprintServiceTierPolicyFromContext(c, account, len(body) > 0), daybreakDecision...)
}

func (s *OpenAIGatewayService) recordFingerprintObservationFromContextWithBodyAndTierPolicy(c *gin.Context, account *Account, outbound http.Header, body []byte, tierPolicy *FingerprintServiceTierPolicy, daybreakDecision ...string) {
	if isOpenAICandyTestContext(c) {
		return
	}
	if !shouldRecordFingerprintObservationRequest(c, account) {
		return
	}
	pin := installationIDResolutionFromContext(c, account)
	s.recordFingerprintObservationWithBodyAndTierPolicy(c, account, pin, outbound, body, tierPolicy, daybreakDecision...)
}

func fingerprintObservationTurnMetadataHeaderInstallationID(headers http.Header) string {
	if headers == nil {
		return ""
	}
	resolved := ""
	for key, values := range headers {
		if !strings.EqualFold(key, openAIWSTurnMetadataHeader) {
			continue
		}
		for _, value := range values {
			var metadata map[string]any
			if json.Unmarshal([]byte(value), &metadata) != nil || metadata == nil {
				continue
			}
			raw, exists := metadata[codexTurnMetadataInstallationIDKey]
			if !exists {
				continue
			}
			installationID, ok := raw.(string)
			installationID = strings.TrimSpace(installationID)
			if !ok || installationID == "" {
				continue
			}
			if resolved != "" && resolved != installationID {
				return ""
			}
			resolved = installationID
		}
	}
	return resolved
}

// recordFingerprintObservationAfterOpenAIWSHandshake records only a successful
// physical upstream WebSocket dial. Header construction happens before pool
// acquisition and can be followed by connection reuse, a failed dial, or a
// prewarmed connection; none of those are a new handshake that belongs in the
// request-scoped observation ring. The caller supplies the finalized outbound
// request headers (the pool's HandshakeHeaders are the upstream response
// headers and therefore are not suitable for this purpose).
func (s *OpenAIGatewayService) recordFingerprintObservationAfterOpenAIWSHandshake(
	c *gin.Context,
	account *Account,
	lease *openAIWSConnLease,
	outbound http.Header,
) {
	if lease == nil || lease.Reused() || lease.IsPrewarmed() || lease.HandshakeObserverInstalled() {
		return
	}
	s.recordFingerprintObservationWSHandshake(c, account, outbound)
}

// freezeFingerprintObservationWSHandshake supplies background pool dials with
// request attribution without retaining the Gin context, account credentials,
// inbound body, or the mutable account/API-key objects. It is created even when
// diagnostics are disabled; only an actual successful dial invokes it, and the
// live switch decides whether that physical handshake is recorded.
func freezeFingerprintObservationWSHandshake(c *gin.Context, account *Account) func(http.Header) {
	if account == nil || (account.Platform != PlatformOpenAI && !account.UsesOpenAICodexProtocol()) {
		return nil
	}
	identity, trusted := fingerprintObservationTrustedIdentity(c, account)
	pin := installationIDResolutionFromContext(c, account)
	if !usesOpenAICodexIdentityProtocol(account) {
		identity = OpenAICodexTurnIdentity{}
		trusted = false
		pin = installationIDResolution{}
	}
	base := buildFingerprintObservationEntry(c, account, pin, nil, nil, identity, trusted, true)
	traceContext := fingerprintOpenAITraceContext(c, nil, FingerprintObservationEventWSHandshake)
	daily, _ := openAIDailyRootObservationFromContext(c)
	// Capture only scalar provenance, not the full plan's request metadata.
	var routingPlan OpenAIOAuthIdentityPlan
	if plan, ok := OpenAIOAuthIdentityPlanFromContext(c); ok {
		routingPlan.OSFamily, routingPlan.OSSource = plan.OSFamily, plan.OSSource
		routingPlan.ClientIdentity.UserAgent = plan.ClientIdentity.UserAgent
	}
	// Keep only immutable attribution and protocol classification. Without the
	// latter the background recorder mistakes a Codex account for a different
	// protocol and clears the already validated outbound identity.
	safeAccount := Account{ID: account.ID, Name: account.Name, Platform: account.Platform, Type: account.Type}
	return func(headers http.Header) {
		if globalFingerprintObserver == nil || !globalFingerprintObserver.enabled.Load() {
			return
		}
		entry := buildFingerprintObservationEntry(nil, &safeAccount, pin, headers, nil, identity, trusted, true)
		entry.UserID, entry.Username, entry.Email = base.UserID, base.Username, base.Email
		entry.APIKeyID, entry.APIKeyName = base.APIKeyID, base.APIKeyName
		entry.InboundEndpoint = base.InboundEndpoint
		entry.EventKind = FingerprintObservationEventWSHandshake
		entry.TraceContext = traceContext
		entry.RuntimeTimingMetrics.Source = FingerprintObservationEventWSHandshake
		entry.GuardianRequest.Source = FingerprintObservationEventWSHandshake
		entry.TimezoneComparisonStatus = "not_applicable"
		entry.OutboundCodexResidencySource = "ws_handshake"
		populateFingerprintObservationOS(&entry, &routingPlan)
		populateFingerprintObservationDailyRoot(&entry, daily)
		globalFingerprintObserver.record(entry)
	}
}

// recordFingerprintObservationWSHandshake is called once per successful physical
// dial. A handshake has no model body; absence of timezone data is not a failed
// body scan. Callers that use a pool should use the lease-aware helper above.
func (s *OpenAIGatewayService) recordFingerprintObservationWSHandshake(c *gin.Context, account *Account, outbound http.Header) {
	if !fingerprintObservationAccountEnabled(account) {
		return
	}
	identity, trusted := fingerprintObservationOutboundIdentityFromContext(c)
	pin := installationIDResolutionFromContext(c, account)
	if !usesOpenAICodexIdentityProtocol(account) {
		trusted = false
		pin = installationIDResolution{}
	}
	entry := buildFingerprintObservationEntry(c, account, pin, outbound, nil, identity, trusted, true)
	entry.EventKind = FingerprintObservationEventWSHandshake
	entry.TraceContext = fingerprintOpenAITraceContext(c, outbound, FingerprintObservationEventWSHandshake)
	entry.RuntimeTimingMetrics.Source = FingerprintObservationEventWSHandshake
	entry.GuardianRequest.Source = FingerprintObservationEventWSHandshake
	entry.TimezoneComparisonStatus = "not_applicable"
	entry.OutboundCodexResidencySource = "ws_handshake"
	globalFingerprintObserver.record(entry)
}

// recordFingerprintObservationWSFrame observes an attempt to send the current
// response.create, including on a reused socket. The explicit frame plan is the
// only identity authority; a reused connection's handshake must never supply
// the previous frame's session/thread identity.
func (s *OpenAIGatewayService) recordFingerprintObservationWSFrame(c *gin.Context, account *Account,
	state *RequestTimezoneState, body []byte, handshakeHeaders http.Header, plan *OpenAIOAuthIdentityPlan) {
	s.freezeFingerprintObservationWSFrame(c, account, state, body, handshakeHeaders, plan)()
}

// Freeze the checked wire view before sending, then publish only after Write
// succeeds. The closure retains scalar diagnostics rather than the raw token.
func (s *OpenAIGatewayService) freezeFingerprintObservationWSFrame(c *gin.Context, account *Account,
	state *RequestTimezoneState, body []byte, handshakeHeaders http.Header, plan *OpenAIOAuthIdentityPlan, daybreakDecision ...string) func() {
	return s.freezeFingerprintObservationWSFrameWithTierPolicy(c, account, state, body, handshakeHeaders, plan,
		fingerprintServiceTierPolicyFromContext(c, account, len(body) > 0), daybreakDecision...)
}

func (s *OpenAIGatewayService) freezeFingerprintObservationWSFrameWithTierPolicy(c *gin.Context, account *Account,
	state *RequestTimezoneState, body []byte, handshakeHeaders http.Header, plan *OpenAIOAuthIdentityPlan,
	serviceTierPolicy *FingerprintServiceTierPolicy, daybreakDecision ...string) func() {
	evidence := responseEvidenceFromContext(c)
	if evidence == nil {
		evidence = beginOpenAIResponseEvidence(c, responseEvidenceModelFromBody(body))
	}
	integrity := s.observeOpenAIRequestIntegrity(c, account, handshakeHeaders, body, "ws", state)
	if !fingerprintObservationAccountEnabled(account) {
		return func() {}
	}
	var identity OpenAICodexTurnIdentity
	var pin installationIDResolution
	trusted := false
	if usesOpenAICodexIdentityProtocol(account) && plan != nil {
		identity = plan.TurnIdentity
		trusted = plan.TurnIdentityEnabled && ValidateOpenAICodexTurnIdentity(identity) == nil
		pin = installationIDResolution{Enabled: plan.InstallationEnabled, ClientID: plan.Capture.ClientInstallationID, OutboundID: plan.InstallationID}
	}
	entry := buildFingerprintObservationEntry(c, account, pin, handshakeHeaders, body, identity, trusted, false, serviceTierPolicy)
	populateFingerprintObservationOS(&entry, plan)
	entry.EventKind = FingerprintObservationEventWSFrame
	entry.TraceContext = fingerprintWSHandshakeTraceContext(handshakeHeaders)
	entry.RuntimeTimingMetrics.Source = FingerprintObservationEventWSHandshake
	entry.GuardianRequest.Source = FingerprintObservationEventWSHandshake
	entry.Daybreak = observeOpenAIDaybreak(body, daybreakDecision...)
	entry.RequestIntegrity = integrity
	entry.ConversionCheck = GetOpenAIChatConversionCheck(c)
	entry.OutboundCodexResidencySource = "ws_handshake"
	var paths map[string]string
	if state != nil && body != nil {
		paths = DeriveOpenAIRequestTimezoneProvenance(state.PreparedBody(), body)
	}
	populateFingerprintObservationTimezones(&entry, state, body, paths)
	initialEvidence := evidence.snapshot()
	entry.ResponseEvidence = &initialEvidence
	var once sync.Once
	return func() {
		once.Do(func() {
			bindOpenAIResponseEvidence(evidence, globalFingerprintObserver.record(entry))
		})
	}
}

func installationIDResolutionFromContext(c *gin.Context, account *Account) installationIDResolution {
	if c == nil {
		return installationIDResolution{}
	}
	if cached, ok := c.Get(installationPinContextKey); ok {
		if requestCache, valid := cached.(installationIDRequestCache); valid &&
			(account == nil || requestCache.SourceAccountID == account.ID) {
			return requestCache.Resolution
		}
	}
	// Preserve-client projections deliberately do not invoke the account pin
	// resolver. The immutable plan still carries the captured client value, so
	// observations can report body-only/nested installation IDs without
	// populating the resolver cache or changing later pin decisions.
	if plan, ok := OpenAIOAuthIdentityPlanFromContext(c); ok &&
		plan.InstallationPolicy == OpenAIOAuthInstallationPreserve {
		return installationIDResolution{ClientID: plan.Capture.ClientInstallationID}
	}
	return installationIDResolution{}
}

func fingerprintObservationHeaderUUID(headers http.Header, expected string, names ...string) (string, bool) {
	if headers == nil {
		return "", false
	}
	expected = normalizeTrustedObservationIdentity(expected)
	if expected == "" {
		return "", false
	}
	present := false
	for key, values := range headers {
		acceptedAlias := false
		for _, name := range names {
			if strings.EqualFold(key, name) {
				acceptedAlias = true
				break
			}
		}
		if !acceptedAlias {
			continue
		}
		for _, value := range values {
			if strings.TrimSpace(value) == "" {
				continue
			}
			present = true
			// A conflicting or malformed final alias makes the wire ambiguous.
			// Do not let a different matching alias hide that conflict or allow
			// client_metadata to fill past it.
			if normalizeTrustedObservationIdentity(value) != expected {
				return "", true
			}
		}
	}
	if present {
		return expected, true
	}
	return "", false
}

func fingerprintObservationTurnMetadataHeaderUUID(headers http.Header, expected, field string) (string, bool) {
	expected = normalizeTrustedObservationIdentity(expected)
	if headers == nil || expected == "" {
		return "", false
	}
	fieldPresent := false
	for key, values := range headers {
		if !strings.EqualFold(key, "x-codex-turn-metadata") {
			continue
		}
		for _, value := range values {
			if strings.TrimSpace(value) == "" {
				continue
			}
			var metadata map[string]any
			if json.Unmarshal([]byte(value), &metadata) != nil || metadata == nil {
				return "", true
			}
			raw, exists := metadata[field]
			if !exists {
				continue
			}
			fieldPresent = true
			value, ok := raw.(string)
			if !ok || normalizeTrustedObservationIdentity(value) != expected {
				return "", true
			}
		}
	}
	if fieldPresent {
		return expected, true
	}
	return "", false
}

type fingerprintObservationBodyIdentity struct {
	metadata            map[string]any
	turnMetadata        map[string]any
	turnMetadataPresent bool
	turnMetadataInvalid bool
}

func parseFingerprintObservationBodyIdentity(body []byte) fingerprintObservationBodyIdentity {
	return parseFingerprintObservationBodyIdentityFromView(parseFingerprintObservationBodyView(body))
}

func parseFingerprintObservationBodyIdentityFromView(view fingerprintObservationBodyView) fingerprintObservationBodyIdentity {
	if !view.validObject {
		return fingerprintObservationBodyIdentity{}
	}
	var metadata map[string]any
	if json.Unmarshal(view.root["client_metadata"], &metadata) != nil || metadata == nil {
		return fingerprintObservationBodyIdentity{}
	}
	parsed := fingerprintObservationBodyIdentity{metadata: metadata}
	rawTurnMetadata, exists := metadata["x-codex-turn-metadata"]
	if !exists {
		return parsed
	}
	parsed.turnMetadataPresent = true
	switch value := rawTurnMetadata.(type) {
	case string:
		if strings.TrimSpace(value) == "" || json.Unmarshal([]byte(value), &parsed.turnMetadata) != nil || parsed.turnMetadata == nil {
			parsed.turnMetadataInvalid = true
		}
	case map[string]any:
		parsed.turnMetadata = value
	default:
		parsed.turnMetadataInvalid = true
	}
	return parsed
}

func (b fingerprintObservationBodyIdentity) uuid(expected, turnField string, flatFields ...string) (string, bool) {
	expected = normalizeTrustedObservationIdentity(expected)
	if expected == "" || b.metadata == nil {
		return "", false
	}
	if b.turnMetadataPresent {
		if b.turnMetadataInvalid {
			return "", true
		}
		if raw, exists := b.turnMetadata[turnField]; exists {
			value, ok := raw.(string)
			if !ok || normalizeTrustedObservationIdentity(value) != expected {
				return "", true
			}
			return expected, true
		}
	}
	present := false
	for _, field := range flatFields {
		raw, exists := b.metadata[field]
		if !exists {
			continue
		}
		value, ok := raw.(string)
		if ok && strings.TrimSpace(value) == "" {
			continue
		}
		present = true
		if !ok || normalizeTrustedObservationIdentity(value) != expected {
			return "", true
		}
	}
	if present {
		return expected, true
	}
	return "", false
}

// A captured model-request state is an explicit source marker, including for
// custom routes and ordinary OpenAI API-key accounts. Legacy callers without a
// state retain their known-route compatibility gate; a URL alone never admits a
// non-OpenAI account.
func shouldRecordFingerprintObservationRequest(c *gin.Context, account *Account) bool {
	if c == nil || c.Request == nil || account == nil ||
		(account.Platform != PlatformOpenAI && !account.UsesOpenAICodexProtocol()) {
		return false
	}
	if state, ok := RequestTimezoneStateFromContext(c); ok && state != nil {
		return true
	}
	path := ""
	if c.Request.URL != nil {
		path = strings.ToLower(strings.TrimSpace(c.Request.URL.Path))
	}
	if path == "" {
		path = strings.ToLower(strings.TrimSpace(c.FullPath()))
	}
	path = strings.TrimRight(path, "/")
	if c.Request.Method == http.MethodGet && isFingerprintObservationResponsesRoot(path) {
		return true // OAuth Responses WebSocket handshake.
	}
	if c.Request.Method != http.MethodPost {
		return false
	}
	if path == "/v1/messages" || path == "/openai/v1/messages" ||
		path == "/v1/chat/completions" || path == "/openai/v1/chat/completions" || path == "/chat/completions" {
		return true
	}
	if isFingerprintObservationAlphaSearchPath(path) {
		return true
	}
	if isFingerprintObservationResponsesRoot(path) || isFingerprintObservationCompactPath(path) {
		return true
	}
	return false
}

func isFingerprintObservationAlphaSearchPath(path string) bool {
	switch path {
	case "/alpha/search", "/v1/alpha/search", "/openai/v1/alpha/search", "/backend-api/codex/alpha/search":
		return true
	default:
		return false
	}
}

func isFingerprintObservationResponsesRoot(path string) bool {
	switch path {
	case "/responses", "/v1/responses", "/openai/v1/responses", "/backend-api/codex/responses":
		return true
	default:
		return false
	}
}

func isFingerprintObservationCompactPath(path string) bool {
	for _, root := range [...]string{
		"/responses/compact",
		"/v1/responses/compact",
		"/openai/v1/responses/compact",
		"/backend-api/codex/responses/compact",
	} {
		if path == root || strings.HasPrefix(path, root+"/") {
			return true
		}
	}
	return false
}
