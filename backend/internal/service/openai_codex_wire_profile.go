package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/net/http/httpguts"
)

// CodexWireProfileCommit records the original fixture baseline. The typed
// metadata shape is verified against local Codex 0.180.0 responses_metadata.rs;
// this does not claim that the entire local source tree matches a remote commit. These
// constants are plan bookkeeping and are never serialized onto the wire.
const (
	CodexWireProfileRevision             = "responses_metadata"
	CodexWireProfileCommit               = "316795b"
	CodexWireProfileCompatibilityVersion = "0.180.0"
)

type CodexTurnIDKind string

const (
	CodexTurnIDUserUUIDv7     CodexTurnIDKind = "user_uuidv7"
	CodexTurnIDUserUUIDv4     CodexTurnIDKind = "user_uuidv4"
	CodexTurnIDOpaqueInternal CodexTurnIDKind = "opaque_internal"
)

// CodexTurnID keeps the source-compatible string ID separate from its wire
// family. Native regular turns use UUIDv7 for user submissions and UUIDv4 for
// mailbox wakeups. Only explicitly internal request kinds may carry opaque IDs.
type CodexTurnID struct {
	Kind  CodexTurnIDKind
	Value string
}

func (id CodexTurnID) String() string { return id.Value }

func (id CodexTurnID) ValidFor(kind CodexWireRequestKind) bool {
	if id.Value == "" {
		return false
	}
	switch id.Kind {
	case CodexTurnIDUserUUIDv7:
		_, err := canonicalUUIDv7(id.Value)
		return err == nil
	case CodexTurnIDUserUUIDv4:
		return validCodexTurnUUIDv4(id.Value)
	case CodexTurnIDOpaqueInternal:
		return kind.internal() && validCodexOpaqueTurnID(id.Value)
	default:
		return false
	}
}

type CodexWireRequestKind string

const (
	CodexWireRequestTurn       CodexWireRequestKind = "turn"
	CodexWireRequestPrewarm    CodexWireRequestKind = "prewarm"
	CodexWireRequestCompaction CodexWireRequestKind = "compaction"
	CodexWireRequestMemory     CodexWireRequestKind = "memory"
)

func ParseCodexWireRequestKind(value string) (CodexWireRequestKind, bool) {
	kind := CodexWireRequestKind(strings.TrimSpace(value))
	return kind, kind.valid()
}

func (kind CodexWireRequestKind) valid() bool {
	switch kind {
	case CodexWireRequestTurn, CodexWireRequestPrewarm, CodexWireRequestCompaction, CodexWireRequestMemory:
		return true
	default:
		return false
	}
}

func (kind CodexWireRequestKind) internal() bool {
	return kind == CodexWireRequestPrewarm || kind == CodexWireRequestCompaction || kind == CodexWireRequestMemory
}

func (kind CodexWireRequestKind) hasTurnIdentity() bool {
	return kind != CodexWireRequestMemory
}

type CodexTurnLineage struct {
	ForkedFromThreadID         string
	ForkedFromOrdinalExclusive *uint64
	ParentThreadID             string
	ParentTurnID               CodexTurnID
	RootTurnID                 CodexTurnID
}

// CodexHistoryInitialization is reported by the client that initialized the
// history. An empty value means it was not supplied; the gateway never infers
// it from thread lineage or request kind.
type CodexHistoryInitialization string

const (
	CodexHistoryInitializationNew             CodexHistoryInitialization = "new"
	CodexHistoryInitializationCleared         CodexHistoryInitialization = "cleared"
	CodexHistoryInitializationColdResume      CodexHistoryInitialization = "cold_resume"
	CodexHistoryInitializationWarmFork        CodexHistoryInitialization = "warm_fork"
	CodexHistoryInitializationColdFork        CodexHistoryInitialization = "cold_fork"
	CodexHistoryInitializationSuppliedHistory CodexHistoryInitialization = "supplied_history"
)

func (value CodexHistoryInitialization) valid() bool {
	switch value {
	case CodexHistoryInitializationNew, CodexHistoryInitializationCleared,
		CodexHistoryInitializationColdResume, CodexHistoryInitializationWarmFork,
		CodexHistoryInitializationColdFork, CodexHistoryInitializationSuppliedHistory:
		return true
	default:
		return false
	}
}

func codexWireHistoryInitialization(raw json.RawMessage) CodexHistoryInitialization {
	var value CodexHistoryInitialization
	if json.Unmarshal(raw, &value) != nil || !value.valid() {
		return ""
	}
	return value
}

type CodexCompactionTurnMetadata struct {
	Trigger        string `json:"trigger"`
	Reason         string `json:"reason"`
	Implementation string `json:"implementation"`
	Phase          string `json:"phase"`
	Strategy       string `json:"strategy"`
}

// CodexCompactionMode is server-owned plan state. It is deliberately omitted
// from every wire projection: request metadata carries the upstream
// implementation spelling, while this value records how the gateway
// classified the physical request and response lifecycle.
type CodexCompactionMode string

const (
	CodexCompactionModeNone           CodexCompactionMode = ""
	CodexCompactionModeLocalResponses CodexCompactionMode = "local_responses"
	CodexCompactionModeRemoteV2       CodexCompactionMode = "remote_v2"
	CodexCompactionModeLegacy         CodexCompactionMode = "legacy"
)

const (
	CodexCompactionImplementationResponses = "responses"
	CodexCompactionImplementationRemoteV2  = "responses_compaction_v2"
	CodexCompactionImplementationLegacy    = "responses_compact"
	CodexCompactionDefaultTrigger          = "manual"
	CodexCompactionDefaultReason           = "user_requested"
	CodexCompactionDefaultPhase            = "standalone_turn"
	CodexCompactionDefaultStrategy         = "memento"
)

func DefaultCodexCompactionTurnMetadata(implementation string) CodexCompactionTurnMetadata {
	if !validCodexCompactionImplementation(implementation) {
		implementation = CodexCompactionImplementationResponses
	}
	return CodexCompactionTurnMetadata{
		Trigger:        CodexCompactionDefaultTrigger,
		Reason:         CodexCompactionDefaultReason,
		Implementation: implementation,
		Phase:          CodexCompactionDefaultPhase,
		Strategy:       CodexCompactionDefaultStrategy,
	}
}

func (metadata CodexCompactionTurnMetadata) Valid() bool {
	return oneOf(metadata.Trigger, "manual", "auto") &&
		oneOf(metadata.Reason, "user_requested", "context_limit", "model_downshift", "comp_hash_changed") &&
		validCodexCompactionImplementation(metadata.Implementation) &&
		oneOf(metadata.Phase, "standalone_turn", "pre_turn", "mid_turn") &&
		oneOf(metadata.Strategy, "memento", "prefix_compaction")
}

func validCodexCompactionImplementation(value string) bool {
	return oneOf(value,
		CodexCompactionImplementationResponses,
		CodexCompactionImplementationRemoteV2,
		CodexCompactionImplementationLegacy,
	)
}

func (mode CodexCompactionMode) valid() bool {
	switch mode {
	case CodexCompactionModeLocalResponses, CodexCompactionModeRemoteV2, CodexCompactionModeLegacy:
		return true
	default:
		return false
	}
}

func (mode CodexCompactionMode) implementation() string {
	switch mode {
	case CodexCompactionModeLocalResponses:
		return CodexCompactionImplementationResponses
	case CodexCompactionModeRemoteV2:
		return CodexCompactionImplementationRemoteV2
	case CodexCompactionModeLegacy:
		return CodexCompactionImplementationLegacy
	default:
		return ""
	}
}

func oneOf(value string, candidates ...string) bool {
	for _, candidate := range candidates {
		if value == candidate {
			return true
		}
	}
	return false
}

func normalizeCodexCompactionMetadata(raw json.RawMessage) (json.RawMessage, bool) {
	var object map[string]json.RawMessage
	var metadata CodexCompactionTurnMetadata
	if len(raw) == 0 || json.Unmarshal(raw, &object) != nil || len(object) != 5 ||
		json.Unmarshal(raw, &metadata) != nil || !metadata.Valid() {
		return nil, false
	}
	for _, field := range []string{"trigger", "reason", "implementation", "phase", "strategy"} {
		if _, present := object[field]; !present {
			return nil, false
		}
	}
	encoded, err := json.Marshal(metadata)
	return encoded, err == nil
}

func parseCodexCompactionMetadata(raw json.RawMessage) (CodexCompactionTurnMetadata, bool) {
	normalized, valid := normalizeCodexCompactionMetadata(raw)
	if !valid {
		return CodexCompactionTurnMetadata{}, false
	}
	var metadata CodexCompactionTurnMetadata
	if json.Unmarshal(normalized, &metadata) != nil {
		return CodexCompactionTurnMetadata{}, false
	}
	return metadata, true
}

func marshalCodexCompactionMetadata(metadata CodexCompactionTurnMetadata) json.RawMessage {
	if !metadata.Valid() {
		return nil
	}
	encoded, _ := json.Marshal(metadata)
	return encoded
}

// CodexWireProfile is the immutable request metadata snapshot, including the
// typed fields from local Codex 0.165.0 responses_metadata.rs. Structured
// inventories stay as JSON so accepted client snapshots are not lossy-reencoded
// before projection.
type CodexWireProfile struct {
	Revision  string
	Commit    string
	Finalized bool
	// RoutingHint and tool namespace policy freeze final model-routing/config
	// decisions alongside the wire snapshot but are not metadata fields.
	RoutingHint               string
	ToolNamespacesAllowed     bool
	ToolNamespacesInfoAllowed bool

	InstallationID  string
	SessionID       string
	ThreadID        string
	WindowID        string
	WindowNumber    *uint64
	ContextWindowID string
	RequestKind     CodexWireRequestKind
	Compaction      json.RawMessage
	CompactionMode  CodexCompactionMode

	TurnID                           CodexTurnID
	TurnStartedAtUnixMS              int64
	TurnStartedAtSet                 bool
	TurnLineage                      CodexTurnLineage
	GuardianClassifierSourceThreadID string
	guardianSourcePresent            bool
	guardianSourceInvalid            bool

	AgentName                  string
	ThreadSource               string
	TurnTrigger                string
	Sandbox                    string
	SandboxMode                string
	AutoReviewEnabled          *bool
	NodeREPLAutoReviewRequired *bool
	NodeREPLDisabled           *bool
	HistoryIngestRequested     *bool
	HistoryInitialization      CodexHistoryInitialization
	GuardianRecordedItems      *bool
	GuardianRequestKind        string // Frozen explicit request header, never inferred from metadata.
	AnalyticsEnabled           *bool
	analyticsOptOutSeen        bool // Local delivery policy only; keep canonical wire precedence.
	SubagentHeader             string
	SubagentKind               string
	Workspaces                 json.RawMessage
	ToolNamespacesInfo         json.RawMessage
	ExtraMetadata              map[string]string
	InvalidReason              string

	turnIDCandidates       []string
	parentTurnIDCandidates []string
	rootTurnIDCandidates   []string
	turnIDPresent          bool
	parentTurnIDPresent    bool
	rootTurnIDPresent      bool
	turnIDMalformed        bool
	parentTurnIDMalformed  bool
	rootTurnIDMalformed    bool
}

var (
	ErrInvalidOpenAICodexWireProfile  = errors.New("invalid OpenAI Codex wire profile")
	ErrOpenAICodexRequestKindConflict = errors.New("OpenAI Codex request kind conflicts with the physical request shape")
)

func resolveOpenAICodexWireRequestKind(captured, fallback, forced CodexWireRequestKind) (CodexWireRequestKind, error) {
	if captured == CodexWireRequestMemory && forced.valid() && forced != CodexWireRequestMemory {
		return "", fmt.Errorf("%w: request_kind memory cannot be used for %s", ErrOpenAICodexRequestKindConflict, forced)
	}
	if forced.valid() {
		return forced, nil
	}
	if captured.valid() {
		return captured, nil
	}
	if fallback.valid() {
		return fallback, nil
	}
	return CodexWireRequestTurn, nil
}

func (profile CodexWireProfile) Validate() error {
	if profile.InvalidReason == "" {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrInvalidOpenAICodexWireProfile, profile.InvalidReason)
}

func (profile CodexWireProfile) localResponsesCompactionCandidate() (CodexCompactionTurnMetadata, bool) {
	if profile.RequestKind != CodexWireRequestCompaction ||
		profile.CompactionMode != CodexCompactionModeLocalResponses {
		return CodexCompactionTurnMetadata{}, false
	}
	metadata, valid := parseCodexCompactionMetadata(profile.Compaction)
	if !valid || metadata.Implementation != CodexCompactionImplementationResponses {
		return CodexCompactionTurnMetadata{}, false
	}
	return metadata, true
}

// OpenAICodexCompactionModeForFinalizedPlan returns the gateway-owned
// compaction lifecycle only when the finalized metadata agrees with it. Callers
// that can advance a window must use this predicate instead of trusting the
// client-visible request_kind alone.
func OpenAICodexCompactionModeForFinalizedPlan(plan OpenAIOAuthIdentityPlan) (CodexCompactionMode, bool) {
	profile := plan.WireProfile
	if !profile.Finalized || profile.RequestKind != CodexWireRequestCompaction || !profile.CompactionMode.valid() {
		return CodexCompactionModeNone, false
	}
	metadata, valid := parseCodexCompactionMetadata(profile.Compaction)
	if !valid || metadata.Implementation != profile.CompactionMode.implementation() {
		return CodexCompactionModeNone, false
	}
	return profile.CompactionMode, true
}

func newCodexWireProfile() CodexWireProfile {
	return CodexWireProfile{Revision: CodexWireProfileRevision, Commit: CodexWireProfileCommit}
}

func validCodexOpaqueTurnID(value string) bool {
	if len(value) == 0 || len(value) > 128 || !utf8.ValidString(value) {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

func ResolveCodexTurnID(value string, kind CodexWireRequestKind) (CodexTurnID, bool) {
	value = strings.TrimSpace(value)
	if canonical, err := canonicalUUIDv7(value); err == nil {
		return CodexTurnID{Kind: CodexTurnIDUserUUIDv7, Value: canonical}, true
	}
	if validCodexTurnUUIDv4(value) {
		return CodexTurnID{Kind: CodexTurnIDUserUUIDv4, Value: value}, true
	}
	if kind.internal() && validCodexOpaqueTurnID(value) {
		return CodexTurnID{Kind: CodexTurnIDOpaqueInternal, Value: value}, true
	}
	return CodexTurnID{}, false
}

func validCodexTurnUUIDv4(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && value == parsed.String() && parsed.Version() == uuid.Version(4) && parsed.Variant() == uuid.RFC4122
}

func parseCodexTurnID(value string, kind CodexWireRequestKind) (CodexTurnID, bool) {
	return ResolveCodexTurnID(value, kind)
}

var codexWireReservedMetadataKeys = map[string]struct{}{
	"installation_id": {}, "x-codex-installation-id": {}, "session_id": {}, "thread_id": {}, "agent_name": {},
	"turn_id": {}, "window_id": {}, "window_number": {}, "x-codex-window-id": {}, "context_window_id": {}, "context-window-id": {},
	"x-codex-context-window-id": {}, "x-codex-context_window_id": {},
	"x-codex-turn-metadata": {}, "x-codex-parent-thread-id": {},
	"x-openai-subagent": {}, "request_kind": {}, "compaction": {}, "code_mode_tool_names": {}, "tool_namespaces_info": {},
	"turn_started_at_unix_ms": {}, "history_ingest_requested": {}, "forked_from_thread_id": {}, "forked_from_ordinal_exclusive": {},
	"parent_thread_id": {}, "parent_turn_id": {}, "root_turn_id": {},
	"subagent_kind": {}, "thread_source": {}, "turn_trigger": {}, "sandbox": {}, "sandbox_mode": {}, "auto_review_enabled": {},
	"node_repl_auto_review_required": {}, "node_repl_disabled": {}, "workspaces": {},
	"guardian_classifier_source_thread_id": {}, "guardian_recorded_items": {},
	"guardian_credits_requested": {}, "parent_response_id": {},
	"history_initialization": {}, "analytics_enabled": {}, "mcp_attribution": {},
}

func validCodexExtraMetadata(key, value string) bool {
	if len(key) == 0 || len(key) > 64 || len(value) > 128 || !utf8.ValidString(value) {
		return false
	}
	if _, reserved := codexWireReservedMetadataKeys[key]; reserved {
		return false
	}
	for index := 0; index < len(key); index++ {
		char := key[index]
		if index == 0 {
			if !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z')) {
				return false
			}
			continue
		}
		if !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '_' || char == '.' || char == '-') {
			return false
		}
	}
	return true
}

func rawJSONObject(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || !json.Valid(raw) {
		return nil
	}
	var value map[string]json.RawMessage
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

func codexWireString(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	value = strings.TrimSpace(value)
	if value == "" || strings.ContainsAny(value, "\x00\r\n") {
		return ""
	}
	return value
}

func codexWireBool(raw json.RawMessage) *bool {
	switch strings.TrimSpace(string(raw)) {
	case "true":
		return boolPointer(true)
	case "false":
		return boolPointer(false)
	default:
		return nil
	}
}

func codexWireInt64(raw json.RawMessage) (int64, bool) {
	var value int64
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" || json.Unmarshal(raw, &value) != nil {
		return 0, false
	}
	return value, true
}

func codexWireUint64(raw json.RawMessage) *uint64 {
	var value uint64
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" || json.Unmarshal(raw, &value) != nil {
		return nil
	}
	return uint64Pointer(value)
}

func boolPointer(value bool) *bool {
	copy := value
	return &copy
}

func uint64Pointer(value uint64) *uint64 {
	copy := value
	return &copy
}

func appendCodexTurnIDCandidate(candidates []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" || !utf8.ValidString(value) {
		return candidates
	}
	for _, existing := range candidates {
		if existing == value {
			return candidates
		}
	}
	return append(candidates, value)
}

func firstResolvedCodexTurnID(candidates []string, kind CodexWireRequestKind) CodexTurnID {
	for _, value := range candidates {
		if id, ok := ResolveCodexTurnID(value, kind); ok {
			return id
		}
	}
	return CodexTurnID{}
}

func (profile *CodexWireProfile) resolveTurnIDs(kind CodexWireRequestKind) {
	if profile == nil {
		return
	}
	profile.InvalidReason = ""
	profile.TurnID = firstResolvedCodexTurnID(profile.turnIDCandidates, kind)
	profile.TurnLineage.ParentTurnID = firstResolvedCodexTurnID(profile.parentTurnIDCandidates, kind)
	profile.TurnLineage.RootTurnID = firstResolvedCodexTurnID(profile.rootTurnIDCandidates, kind)
	if !kind.valid() {
		return
	}
	for _, candidate := range []struct {
		present   bool
		malformed bool
		valid     bool
		field     string
	}{
		{profile.turnIDPresent, profile.turnIDMalformed, profile.TurnID.ValidFor(kind), "turn_id"},
		{profile.parentTurnIDPresent, profile.parentTurnIDMalformed, profile.TurnLineage.ParentTurnID.ValidFor(kind), "parent_turn_id"},
		{profile.rootTurnIDPresent, profile.rootTurnIDMalformed, profile.TurnLineage.RootTurnID.ValidFor(kind), "root_turn_id"},
	} {
		if candidate.present && (candidate.malformed || !candidate.valid) {
			profile.InvalidReason = candidate.field + " is invalid for request_kind " + string(kind)
			return
		}
	}
}

func readCodexTurnIDCandidate(metadata map[string]json.RawMessage, key string) (string, bool, bool) {
	raw, present := metadata[key]
	if !present {
		return "", false, false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", true, true
	}
	value = strings.TrimSpace(value)
	if value == "" || !utf8.ValidString(value) || strings.ContainsAny(value, "\x00\r\n") {
		return "", true, true
	}
	return value, true, false
}

// ParseCodexWireProfile parses one canonical nested turn-metadata object. It
// never fills generated defaults; those are applied only after the final model
// and request kind are known.
func ParseCodexWireProfile(raw string) CodexWireProfile {
	var metadata map[string]json.RawMessage
	if json.Unmarshal([]byte(strings.TrimSpace(raw)), &metadata) != nil || metadata == nil {
		return newCodexWireProfile()
	}
	return parseCodexWireMetadataObject(metadata)
}

func parseCodexWireMetadataObject(metadata map[string]json.RawMessage) CodexWireProfile {
	profile := newCodexWireProfile()
	if kind, ok := ParseCodexWireRequestKind(codexWireString(metadata["request_kind"])); ok {
		profile.RequestKind = kind
	}
	profile.InstallationID = codexWireString(metadata["installation_id"])
	profile.SessionID = codexWireString(metadata["session_id"])
	profile.ThreadID = codexWireString(metadata["thread_id"])
	profile.AgentName = codexWireString(metadata["agent_name"])
	profile.WindowID = codexWireString(metadata["window_id"])
	profile.WindowNumber = codexWireUint64(metadata["window_number"])
	profile.ContextWindowID = codexWireString(metadata["context_window_id"])
	profile.ThreadSource = codexWireString(metadata["thread_source"])
	profile.TurnTrigger = codexWireString(metadata["turn_trigger"])
	profile.Sandbox = codexWireString(metadata["sandbox"])
	profile.SandboxMode = codexWireString(metadata["sandbox_mode"])
	profile.SubagentKind = codexWireString(metadata["subagent_kind"])
	profile.TurnStartedAtUnixMS, profile.TurnStartedAtSet = codexWireInt64(metadata["turn_started_at_unix_ms"])
	profile.AutoReviewEnabled = codexWireBool(metadata["auto_review_enabled"])
	profile.NodeREPLAutoReviewRequired = codexWireBool(metadata["node_repl_auto_review_required"])
	profile.NodeREPLDisabled = codexWireBool(metadata["node_repl_disabled"])
	profile.HistoryIngestRequested = codexWireBool(metadata["history_ingest_requested"])
	profile.HistoryInitialization = codexWireHistoryInitialization(metadata["history_initialization"])
	profile.GuardianRecordedItems = codexWireBool(metadata["guardian_recorded_items"])
	profile.AnalyticsEnabled = codexWireBool(metadata["analytics_enabled"])
	profile.Compaction = rawJSONObject(metadata["compaction"])
	profile.Workspaces = rawJSONObject(metadata["workspaces"])
	profile.ToolNamespacesInfo = rawJSONObject(metadata["tool_namespaces_info"])
	profile.TurnLineage.ForkedFromThreadID = codexWireString(metadata["forked_from_thread_id"])
	profile.TurnLineage.ForkedFromOrdinalExclusive = codexWireUint64(metadata["forked_from_ordinal_exclusive"])
	profile.TurnLineage.ParentThreadID = codexWireString(metadata["parent_thread_id"])
	profile.captureGuardianClassifierSource(metadata)
	if value, present, malformed := readCodexTurnIDCandidate(metadata, "turn_id"); present {
		profile.turnIDPresent, profile.turnIDMalformed = true, malformed
		profile.turnIDCandidates = appendCodexTurnIDCandidate(profile.turnIDCandidates, value)
	}
	if value, present, malformed := readCodexTurnIDCandidate(metadata, "parent_turn_id"); present {
		profile.parentTurnIDPresent, profile.parentTurnIDMalformed = true, malformed
		profile.parentTurnIDCandidates = appendCodexTurnIDCandidate(profile.parentTurnIDCandidates, value)
	}
	if value, present, malformed := readCodexTurnIDCandidate(metadata, "root_turn_id"); present {
		profile.rootTurnIDPresent, profile.rootTurnIDMalformed = true, malformed
		profile.rootTurnIDCandidates = appendCodexTurnIDCandidate(profile.rootTurnIDCandidates, value)
	}
	profile.resolveTurnIDs(profile.RequestKind)

	keys := make([]string, 0, len(metadata))
	for key := range metadata {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if len(profile.ExtraMetadata) >= 16 {
			break
		}
		if _, reserved := codexWireReservedMetadataKeys[key]; reserved {
			continue
		}
		var value string
		if json.Unmarshal(metadata[key], &value) != nil || !validCodexExtraMetadata(key, value) {
			continue
		}
		if profile.ExtraMetadata == nil {
			profile.ExtraMetadata = make(map[string]string)
		}
		profile.ExtraMetadata[key] = value
	}
	return profile
}

func cloneCodexWireProfile(profile CodexWireProfile) CodexWireProfile {
	profile.Compaction = append(json.RawMessage(nil), profile.Compaction...)
	profile.Workspaces = append(json.RawMessage(nil), profile.Workspaces...)
	profile.ToolNamespacesInfo = append(json.RawMessage(nil), profile.ToolNamespacesInfo...)
	profile.turnIDCandidates = append([]string(nil), profile.turnIDCandidates...)
	profile.parentTurnIDCandidates = append([]string(nil), profile.parentTurnIDCandidates...)
	profile.rootTurnIDCandidates = append([]string(nil), profile.rootTurnIDCandidates...)
	if profile.WindowNumber != nil {
		profile.WindowNumber = uint64Pointer(*profile.WindowNumber)
	}
	if profile.TurnLineage.ForkedFromOrdinalExclusive != nil {
		profile.TurnLineage.ForkedFromOrdinalExclusive = uint64Pointer(*profile.TurnLineage.ForkedFromOrdinalExclusive)
	}
	if profile.AutoReviewEnabled != nil {
		profile.AutoReviewEnabled = boolPointer(*profile.AutoReviewEnabled)
	}
	if profile.NodeREPLAutoReviewRequired != nil {
		profile.NodeREPLAutoReviewRequired = boolPointer(*profile.NodeREPLAutoReviewRequired)
	}
	if profile.NodeREPLDisabled != nil {
		profile.NodeREPLDisabled = boolPointer(*profile.NodeREPLDisabled)
	}
	if profile.HistoryIngestRequested != nil {
		profile.HistoryIngestRequested = boolPointer(*profile.HistoryIngestRequested)
	}
	if profile.GuardianRecordedItems != nil {
		profile.GuardianRecordedItems = boolPointer(*profile.GuardianRecordedItems)
	}
	if profile.AnalyticsEnabled != nil {
		profile.AnalyticsEnabled = boolPointer(*profile.AnalyticsEnabled)
	}
	if profile.ExtraMetadata != nil {
		profile.ExtraMetadata = cloneCodexWireStringMap(profile.ExtraMetadata)
	}
	return profile
}

func codexWireProfilesEqual(left, right CodexWireProfile) bool {
	return reflect.DeepEqual(left, right)
}

func cloneCodexWireStringMap(source map[string]string) map[string]string {
	if source == nil {
		return nil
	}
	clone := make(map[string]string, len(source))
	for key, value := range source {
		clone[key] = value
	}
	return clone
}

func appendUniqueCodexTurnCandidates(target []string, source []string) []string {
	for _, value := range source {
		target = appendCodexTurnIDCandidate(target, value)
	}
	return target
}

func (profile *CodexWireProfile) analyticsDisabledForHTTP() bool {
	return profile.analyticsOptOutSeen || (profile.AnalyticsEnabled != nil && !*profile.AnalyticsEnabled)
}

// mergeCodexWireProfileMissing applies a lower-priority carrier without
// replacing fields already captured from a canonical carrier.
func mergeCodexWireProfileMissing(target *CodexWireProfile, source CodexWireProfile) {
	if target == nil {
		return
	}
	target.mergeGuardianClassifierSource(source)
	if !target.RequestKind.valid() && source.RequestKind.valid() {
		target.RequestKind = source.RequestKind
	}
	for destination, candidate := range map[*string]string{
		&target.InstallationID:                 source.InstallationID,
		&target.SessionID:                      source.SessionID,
		&target.ThreadID:                       source.ThreadID,
		&target.WindowID:                       source.WindowID,
		&target.ContextWindowID:                source.ContextWindowID,
		&target.AgentName:                      source.AgentName,
		&target.ThreadSource:                   source.ThreadSource,
		&target.TurnTrigger:                    source.TurnTrigger,
		&target.Sandbox:                        source.Sandbox,
		&target.SandboxMode:                    source.SandboxMode,
		&target.SubagentHeader:                 source.SubagentHeader,
		&target.SubagentKind:                   source.SubagentKind,
		&target.TurnLineage.ForkedFromThreadID: source.TurnLineage.ForkedFromThreadID,
		&target.TurnLineage.ParentThreadID:     source.TurnLineage.ParentThreadID,
	} {
		if *destination == "" && candidate != "" {
			*destination = candidate
		}
	}
	if !target.TurnStartedAtSet && source.TurnStartedAtSet {
		target.TurnStartedAtUnixMS, target.TurnStartedAtSet = source.TurnStartedAtUnixMS, true
	}
	if target.WindowNumber == nil && source.WindowNumber != nil {
		target.WindowNumber = uint64Pointer(*source.WindowNumber)
	}
	if target.AutoReviewEnabled == nil && source.AutoReviewEnabled != nil {
		target.AutoReviewEnabled = boolPointer(*source.AutoReviewEnabled)
	}
	if target.NodeREPLAutoReviewRequired == nil && source.NodeREPLAutoReviewRequired != nil {
		target.NodeREPLAutoReviewRequired = boolPointer(*source.NodeREPLAutoReviewRequired)
	}
	if target.NodeREPLDisabled == nil && source.NodeREPLDisabled != nil {
		target.NodeREPLDisabled = boolPointer(*source.NodeREPLDisabled)
	}
	if target.HistoryIngestRequested == nil && source.HistoryIngestRequested != nil {
		target.HistoryIngestRequested = boolPointer(*source.HistoryIngestRequested)
	}
	if !target.HistoryInitialization.valid() && source.HistoryInitialization.valid() {
		target.HistoryInitialization = source.HistoryInitialization
	}
	if target.GuardianRecordedItems == nil && source.GuardianRecordedItems != nil {
		target.GuardianRecordedItems = boolPointer(*source.GuardianRecordedItems)
	}
	if source.analyticsOptOutSeen || (source.AnalyticsEnabled != nil && !*source.AnalyticsEnabled && target.AnalyticsEnabled != nil && *target.AnalyticsEnabled) {
		target.analyticsOptOutSeen = true
	}
	if target.AnalyticsEnabled == nil && source.AnalyticsEnabled != nil {
		target.AnalyticsEnabled = boolPointer(*source.AnalyticsEnabled)
	}
	if target.TurnLineage.ForkedFromOrdinalExclusive == nil && source.TurnLineage.ForkedFromOrdinalExclusive != nil {
		target.TurnLineage.ForkedFromOrdinalExclusive = uint64Pointer(*source.TurnLineage.ForkedFromOrdinalExclusive)
	}
	if len(target.Compaction) == 0 && len(source.Compaction) > 0 {
		target.Compaction = append(json.RawMessage(nil), source.Compaction...)
	}
	if len(target.Workspaces) == 0 && len(source.Workspaces) > 0 {
		target.Workspaces = append(json.RawMessage(nil), source.Workspaces...)
	}
	if len(target.ToolNamespacesInfo) == 0 && len(source.ToolNamespacesInfo) > 0 {
		target.ToolNamespacesInfo = append(json.RawMessage(nil), source.ToolNamespacesInfo...)
	}
	if !target.turnIDPresent && source.turnIDPresent {
		target.turnIDPresent, target.turnIDMalformed = true, source.turnIDMalformed
		target.turnIDCandidates = append([]string(nil), source.turnIDCandidates...)
	}
	if !target.parentTurnIDPresent && source.parentTurnIDPresent {
		target.parentTurnIDPresent, target.parentTurnIDMalformed = true, source.parentTurnIDMalformed
		target.parentTurnIDCandidates = append([]string(nil), source.parentTurnIDCandidates...)
	}
	if !target.rootTurnIDPresent && source.rootTurnIDPresent {
		target.rootTurnIDPresent, target.rootTurnIDMalformed = true, source.rootTurnIDMalformed
		target.rootTurnIDCandidates = append([]string(nil), source.rootTurnIDCandidates...)
	}
	mergeCodexWireExtras(target, source.ExtraMetadata, false)
	target.resolveTurnIDs(target.RequestKind)
}

func mergeCodexWireExtras(profile *CodexWireProfile, source map[string]string, overwrite bool) {
	if profile == nil || len(source) == 0 {
		return
	}
	keys := make([]string, 0, len(source))
	for key := range source {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := source[key]
		if !validCodexExtraMetadata(key, value) {
			continue
		}
		if profile.ExtraMetadata == nil {
			profile.ExtraMetadata = make(map[string]string)
		}
		if _, exists := profile.ExtraMetadata[key]; exists && !overwrite {
			continue
		}
		if _, exists := profile.ExtraMetadata[key]; !exists && len(profile.ExtraMetadata) >= 16 {
			continue
		}
		profile.ExtraMetadata[key] = value
	}
}

func decodeCodexWireNestedCarrier(raw json.RawMessage, requireJSONString bool) (string, map[string]json.RawMessage, bool) {
	if len(raw) == 0 || !utf8.Valid(raw) {
		return "", nil, false
	}
	value := strings.TrimSpace(string(raw))
	if requireJSONString || strings.HasPrefix(value, `"`) {
		var encoded string
		if json.Unmarshal(raw, &encoded) != nil {
			return "", nil, false
		}
		value = strings.TrimSpace(encoded)
	}
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(value), &object) != nil || object == nil {
		return "", nil, false
	}
	return value, object, true
}

func parseCodexWireNestedCarrier(raw json.RawMessage, requireJSONString bool) (CodexWireProfile, bool) {
	value, _, valid := decodeCodexWireNestedCarrier(raw, requireJSONString)
	if !valid {
		return CodexWireProfile{}, false
	}
	return ParseCodexWireProfile(value), true
}

func codexWireCarrierMentionsCompaction(object map[string]json.RawMessage) bool {
	if object == nil {
		return false
	}
	_, hasKind := object["request_kind"]
	_, hasCompaction := object["compaction"]
	return hasKind || hasCompaction
}

func codexWireFlatCompactionMatches(metadata map[string]json.RawMessage, canonical CodexCompactionTurnMetadata) bool {
	if !codexWireCarrierMentionsCompaction(metadata) {
		return true
	}
	rawKind, hasKind := metadata["request_kind"]
	rawCompaction, hasCompaction := metadata["compaction"]
	if !hasKind || !hasCompaction {
		return false
	}
	var kind string
	if json.Unmarshal(rawKind, &kind) != nil || kind != string(CodexWireRequestCompaction) {
		return false
	}
	compaction, valid := parseCodexCompactionMetadata(rawCompaction)
	return valid && compaction.Implementation == CodexCompactionImplementationResponses && compaction == canonical
}

func parseCodexWireFlatMetadata(metadata map[string]json.RawMessage) CodexWireProfile {
	profile := newCodexWireProfile()
	profile.captureGuardianClassifierSource(metadata)
	if metadata == nil {
		return profile
	}
	profile.InstallationID = firstValidOpenAICodexJSONField(metadata, "x-codex-installation-id", "installation_id")
	profile.SessionID = firstValidOpenAICodexJSONField(metadata, "session_id", "session-id")
	profile.ThreadID = firstValidOpenAICodexJSONField(metadata, "thread_id", "thread-id")
	profile.WindowID = firstValidOpenAICodexJSONField(metadata, "x-codex-window-id", "window_id")
	profile.WindowNumber = codexWireUint64(metadata["window_number"])
	profile.ContextWindowID = firstValidOpenAICodexJSONField(metadata, "context_window_id", "context-window-id", "x-codex-context-window-id", "x-codex-context_window_id")
	profile.SubagentHeader = firstValidOpenAICodexJSONField(metadata, "x-openai-subagent")
	profile.TurnLineage.ParentThreadID = firstValidOpenAICodexJSONField(metadata, "x-codex-parent-thread-id", "parent_thread_id")
	if raw, present := firstPresentOpenAICodexJSONField(metadata, "turn_id", "turn-id"); present {
		value, _, malformed := readCodexTurnIDCandidate(map[string]json.RawMessage{"value": raw}, "value")
		profile.turnIDPresent, profile.turnIDMalformed = true, malformed
		profile.turnIDCandidates = appendCodexTurnIDCandidate(profile.turnIDCandidates, value)
	}
	if raw, present := firstPresentOpenAICodexJSONField(metadata, "parent_turn_id"); present {
		value, _, malformed := readCodexTurnIDCandidate(map[string]json.RawMessage{"value": raw}, "value")
		profile.parentTurnIDPresent, profile.parentTurnIDMalformed = true, malformed
		profile.parentTurnIDCandidates = appendCodexTurnIDCandidate(profile.parentTurnIDCandidates, value)
	}
	if raw, present := firstPresentOpenAICodexJSONField(metadata, "root_turn_id"); present {
		value, _, malformed := readCodexTurnIDCandidate(map[string]json.RawMessage{"value": raw}, "value")
		profile.rootTurnIDPresent, profile.rootTurnIDMalformed = true, malformed
		profile.rootTurnIDCandidates = appendCodexTurnIDCandidate(profile.rootTurnIDCandidates, value)
	}
	if value, present := codexWireInt64(metadata["turn_started_at_unix_ms"]); present {
		profile.TurnStartedAtUnixMS, profile.TurnStartedAtSet = value, true
	}
	profile.resolveTurnIDs(profile.RequestKind)
	return profile
}

func firstPresentOpenAICodexJSONField(metadata map[string]json.RawMessage, fields ...string) (json.RawMessage, bool) {
	for _, field := range fields {
		if raw, present := metadata[field]; present {
			return raw, true
		}
	}
	return nil, false
}

func parseCodexWireHeaderProfile(c *gin.Context) CodexWireProfile {
	profile := newCodexWireProfile()
	if c == nil || c.Request == nil {
		return profile
	}
	headers := c.Request.Header
	profile.InstallationID = firstValidOpenAIOutboundSessionHeader(headers, []string{codexInstallationIDKey})
	profile.SessionID = firstValidOpenAIOutboundSessionHeader(headers, []string{"session-id", "session_id"})
	profile.ThreadID = firstValidOpenAIOutboundSessionHeader(headers, []string{"thread-id", "thread_id"})
	profile.WindowID = firstValidOpenAIOutboundSessionHeader(headers, []string{"x-codex-window-id"})
	profile.SubagentHeader = firstValidOpenAIOutboundSessionHeader(headers, []string{"x-openai-subagent"})
	profile.TurnLineage.ParentThreadID = firstValidOpenAIOutboundSessionHeader(headers, []string{"x-codex-parent-thread-id"})
	return profile
}

func captureCodexWireProfile(c *gin.Context, body []byte, explicitTurnMetadata string) CodexWireProfile {
	return captureCodexWireProfileFromBody(c, newOpenAIIdentityCaptureBody(body), explicitTurnMetadata)
}

func captureCodexWireProfileFromBody(c *gin.Context, bodyView openAIIdentityCaptureBody, explicitTurnMetadata string) CodexWireProfile {
	profile := newCodexWireProfile()
	root, clientMetadata := bodyView.root, bodyView.clientMetadata
	var canonicalLocalMetadata CodexCompactionTurnMetadata
	canonicalLocal := false
	if raw, present := clientMetadata[openAIWSTurnMetadataHeader]; present {
		if value, _, valid := decodeCodexWireNestedCarrier(raw, true); valid {
			candidate := ParseCodexWireProfile(value)
			mergeCodexWireProfileMissing(&profile, candidate)
			if metadata, valid := parseCodexCompactionMetadata(candidate.Compaction); valid &&
				candidate.RequestKind == CodexWireRequestCompaction &&
				metadata.Implementation == CodexCompactionImplementationResponses {
				canonicalLocalMetadata = metadata
				canonicalLocal = true
				profile.CompactionMode = CodexCompactionModeLocalResponses
			}
		}
	}
	mergeCompatibilityCarrier := func(raw json.RawMessage, requireJSONString bool) {
		value, object, valid := decodeCodexWireNestedCarrier(raw, requireJSONString)
		if !valid {
			if canonicalLocal {
				profile.CompactionMode = CodexCompactionModeNone
			}
			return
		}
		candidate := ParseCodexWireProfile(value)
		if canonicalLocal && codexWireCarrierMentionsCompaction(object) {
			metadata, matching := parseCodexCompactionMetadata(candidate.Compaction)
			if !matching || candidate.RequestKind != CodexWireRequestCompaction ||
				metadata.Implementation != CodexCompactionImplementationResponses || metadata != canonicalLocalMetadata {
				profile.CompactionMode = CodexCompactionModeNone
			}
		}
		mergeCodexWireProfileMissing(&profile, candidate)
	}
	if c != nil && c.Request != nil {
		for _, raw := range headerValuesCaseInsensitive(c.Request.Header, openAIWSTurnMetadataHeader) {
			mergeCompatibilityCarrier(json.RawMessage(raw), false)
		}
	}
	if raw := strings.TrimSpace(explicitTurnMetadata); raw != "" {
		mergeCompatibilityCarrier(json.RawMessage(raw), false)
	}
	if raw, present := root[openAIWSTurnMetadataHeader]; present {
		mergeCompatibilityCarrier(raw, false)
	}
	if canonicalLocal &&
		(!codexWireFlatCompactionMatches(clientMetadata, canonicalLocalMetadata) ||
			!codexWireFlatCompactionMatches(root, canonicalLocalMetadata)) {
		profile.CompactionMode = CodexCompactionModeNone
	}
	mergeCodexWireProfileMissing(&profile, parseCodexWireHeaderProfile(c))
	mergeCodexWireProfileMissing(&profile, parseCodexWireFlatMetadata(clientMetadata))
	mergeCodexWireProfileMissing(&profile, parseCodexWireFlatMetadata(root))
	validationKind := profile.RequestKind
	if !validationKind.valid() {
		// Missing request_kind is the compatibility spelling of a normal turn.
		// Validate against that eventual default without mutating the parsed
		// snapshot or teaching the parser to synthesize values.
		validationKind = CodexWireRequestTurn
	}
	profile.resolveTurnIDs(validationKind)
	return profile
}

func (profile CodexWireProfile) withDefaults(metadataProfile CodexMetadataProfile) CodexWireProfile {
	profile = cloneCodexWireProfile(profile)
	metadataProfile = metadataProfile.normalized()
	if profile.Revision == "" {
		profile.Revision = CodexWireProfileRevision
	}
	if profile.Commit == "" {
		profile.Commit = CodexWireProfileCommit
	}
	if !profile.RequestKind.valid() {
		profile.RequestKind = CodexWireRequestTurn
	}
	profile.resolveTurnIDs(profile.RequestKind)
	if profile.RequestKind != CodexWireRequestMemory && profile.AgentName == "" {
		profile.AgentName = metadataProfile.AgentName
	}
	if profile.Sandbox == "" {
		profile.Sandbox = metadataProfile.Sandbox
	}
	if profile.SandboxMode == "" {
		profile.SandboxMode = metadataProfile.SandboxMode
	}
	if profile.RequestKind != CodexWireRequestMemory && profile.AutoReviewEnabled == nil {
		profile.AutoReviewEnabled = boolPointer(metadataProfile.AutoReviewEnabled)
	}
	if profile.RequestKind != CodexWireRequestMemory && profile.NodeREPLAutoReviewRequired == nil {
		profile.NodeREPLAutoReviewRequired = boolPointer(false)
	}
	if profile.RequestKind != CodexWireRequestMemory && profile.NodeREPLDisabled == nil {
		profile.NodeREPLDisabled = boolPointer(false)
	}
	if profile.RequestKind != CodexWireRequestCompaction {
		profile.Compaction = nil
		profile.CompactionMode = CodexCompactionModeNone
	}
	profile.Finalized = true
	return profile
}

func (profile CodexWireProfile) nestedObject(includeToolNamespaces bool) map[string]any {
	metadata := make(map[string]any, 24+len(profile.ExtraMetadata))
	if profile.GuardianRecordedItems != nil {
		metadata["guardian_recorded_items"] = *profile.GuardianRecordedItems
	}
	kindKnown := profile.RequestKind.valid()
	hasTurnIdentity := !kindKnown || profile.RequestKind.hasTurnIdentity()
	hasRequestIdentity := kindKnown && profile.RequestKind.hasTurnIdentity()
	compatRequestIdentity := !profile.Finalized && !kindKnown
	if hasRequestIdentity || compatRequestIdentity {
		putNonEmptyString(metadata, "installation_id", profile.InstallationID)
		putNonEmptyString(metadata, "window_id", profile.WindowID)
		if profile.WindowNumber != nil {
			metadata["window_number"] = *profile.WindowNumber
		}
		if canonical, err := canonicalUUIDv7(profile.ContextWindowID); err == nil {
			metadata["context_window_id"] = canonical
		}
	}
	if hasTurnIdentity {
		putNonEmptyString(metadata, "session_id", profile.SessionID)
		putNonEmptyString(metadata, "thread_id", profile.ThreadID)
		putNonEmptyString(metadata, "agent_name", profile.AgentName)
		if profile.TurnID.ValidFor(profile.RequestKind) || (!kindKnown && profile.TurnID.Kind == CodexTurnIDUserUUIDv7) {
			metadata["turn_id"] = profile.TurnID.Value
		}
	}
	if kindKnown {
		metadata["request_kind"] = string(profile.RequestKind)
	}
	if profile.HistoryInitialization.valid() {
		metadata["history_initialization"] = string(profile.HistoryInitialization)
	}
	putNonEmptyString(metadata, "forked_from_thread_id", profile.TurnLineage.ForkedFromThreadID)
	if strings.TrimSpace(profile.TurnLineage.ForkedFromThreadID) != "" && profile.TurnLineage.ForkedFromOrdinalExclusive != nil {
		metadata["forked_from_ordinal_exclusive"] = *profile.TurnLineage.ForkedFromOrdinalExclusive
	}
	putNonEmptyString(metadata, "parent_thread_id", profile.TurnLineage.ParentThreadID)
	putNonEmptyString(metadata, "guardian_classifier_source_thread_id", profile.GuardianClassifierSourceThreadID)
	if profile.TurnLineage.ParentTurnID.ValidFor(profile.RequestKind) {
		metadata["parent_turn_id"] = profile.TurnLineage.ParentTurnID.Value
	}
	if profile.TurnLineage.RootTurnID.ValidFor(profile.RequestKind) {
		metadata["root_turn_id"] = profile.TurnLineage.RootTurnID.Value
	}
	putNonEmptyString(metadata, "subagent_kind", profile.SubagentKind)
	putNonEmptyString(metadata, "thread_source", profile.ThreadSource)
	putNonEmptyString(metadata, "turn_trigger", profile.TurnTrigger)
	putNonEmptyString(metadata, "sandbox", profile.Sandbox)
	putNonEmptyString(metadata, "sandbox_mode", profile.SandboxMode)
	if profile.AutoReviewEnabled != nil {
		metadata["auto_review_enabled"] = *profile.AutoReviewEnabled
	}
	if profile.NodeREPLAutoReviewRequired != nil {
		metadata["node_repl_auto_review_required"] = *profile.NodeREPLAutoReviewRequired
	}
	if profile.NodeREPLDisabled != nil {
		metadata["node_repl_disabled"] = *profile.NodeREPLDisabled
	}
	if object := rawJSONObject(profile.Workspaces); len(object) > 0 && string(object) != "{}" {
		metadata["workspaces"] = object
	}
	if includeToolNamespaces && profile.ToolNamespacesInfoAllowed {
		if object := rawJSONObject(profile.ToolNamespacesInfo); len(object) > 0 && string(object) != "{}" {
			metadata["tool_namespaces_info"] = object
		}
	}
	if profile.TurnStartedAtSet {
		metadata["turn_started_at_unix_ms"] = profile.TurnStartedAtUnixMS
	}
	if profile.HistoryIngestRequested != nil {
		metadata["history_ingest_requested"] = *profile.HistoryIngestRequested
	}
	if profile.AnalyticsEnabled != nil {
		metadata["analytics_enabled"] = *profile.AnalyticsEnabled
	}
	if profile.RequestKind == CodexWireRequestCompaction {
		if object := rawJSONObject(profile.Compaction); len(object) > 0 {
			metadata["compaction"] = object
		}
	}
	keys := make([]string, 0, len(profile.ExtraMetadata))
	for key := range profile.ExtraMetadata {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := profile.ExtraMetadata[key]
		if validCodexExtraMetadata(key, value) {
			metadata[key] = value
		}
	}
	return metadata
}

func putNonEmptyString(target map[string]any, key, value string) {
	if value = strings.TrimSpace(value); value != "" {
		target[key] = value
	}
}

// MarshalNestedJSON emits the canonical ASCII-safe metadata string. The body
// form may include tool_namespaces_info; compatibility headers must not.
func (profile CodexWireProfile) MarshalNestedJSON(includeToolNamespaces bool) (string, error) {
	encoded, err := profile.marshalNestedJSON(includeToolNamespaces)
	if err != nil {
		return "", err
	}
	return boundCodexTurnMetadata(encoded)
}

func (profile CodexWireProfile) marshalNestedJSON(includeToolNamespaces bool) (string, error) {
	metadata := profile.nestedObject(includeToolNamespaces)
	orderedKeys := []string{
		"guardian_recorded_items",
		"installation_id",
		"session_id",
		"thread_id",
		"agent_name",
		"turn_id",
		"window_id",
		"window_number",
		"context_window_id",
		"request_kind",
		"history_initialization",
		"forked_from_thread_id",
		"forked_from_ordinal_exclusive",
		"parent_thread_id",
		"guardian_classifier_source_thread_id",
		"parent_turn_id",
		"root_turn_id",
		"subagent_kind",
		"thread_source",
		"turn_trigger",
		"sandbox",
		"sandbox_mode",
		"auto_review_enabled",
		"node_repl_auto_review_required",
		"node_repl_disabled",
		"workspaces",
		"tool_namespaces_info",
		"turn_started_at_unix_ms",
		"history_ingest_requested",
		"analytics_enabled",
		"compaction",
	}
	extraKeys := make([]string, 0, len(profile.ExtraMetadata))
	for key := range profile.ExtraMetadata {
		if _, present := metadata[key]; present {
			extraKeys = append(extraKeys, key)
		}
	}
	sort.Strings(extraKeys)
	orderedKeys = append(orderedKeys, extraKeys...)

	var encoded strings.Builder
	encoded.WriteByte('{')
	written := 0
	for _, key := range orderedKeys {
		value, present := metadata[key]
		if !present {
			continue
		}
		keyJSON, err := marshalJSONWithoutHTMLEscape(key)
		if err != nil {
			return "", err
		}
		valueJSON, err := marshalJSONWithoutHTMLEscape(value)
		if err != nil {
			return "", err
		}
		if written > 0 {
			encoded.WriteByte(',')
		}
		encoded.Write(keyJSON)
		encoded.WriteByte(':')
		encoded.Write(valueJSON)
		written++
	}
	encoded.WriteByte('}')
	return escapeNonASCIIJSON([]byte(encoded.String())), nil
}

func codexUUIDv7Time(value string) int64 {
	parsed, err := uuid.Parse(value)
	if err != nil {
		return 0
	}
	return openAICodexRequestTurnUUIDUnixMilli(parsed)
}

// BindOpenAICodexWindowToPlan returns a copied plan with a validated,
// server-owned window snapshot. The mapping key is retained for the response
// finalizer's compaction commit and is never projected upstream.
func BindOpenAICodexWindowToPlan(plan OpenAIOAuthIdentityPlan, snapshot OpenAICodexWindowSnapshot, mappingKey string) (OpenAIOAuthIdentityPlan, error) {
	plan = cloneOpenAIOAuthIdentityPlan(plan)
	if !plan.TurnIdentityEnabled {
		return plan, errors.New("bind OpenAI Codex window: turn identity is not enabled")
	}
	if err := ValidateOpenAICodexWindowSnapshot(snapshot); err != nil {
		return plan, fmt.Errorf("bind OpenAI Codex window: %w", err)
	}
	if snapshot.ThreadID != plan.TurnIdentity.ThreadID {
		return plan, errors.New("bind OpenAI Codex window: snapshot thread does not match plan")
	}
	if !validOpenAICodexWindowMappingKey(mappingKey) {
		return plan, errors.New("bind OpenAI Codex window: mapping key is invalid")
	}
	plan.Window = snapshot
	plan.WindowMappingKey = mappingKey
	plan.WindowResolveOutcome = OpenAICodexWindowResolveResolved
	plan.WireProfile.WindowID = snapshot.WindowID()
	plan.WireProfile.WindowNumber = uint64Pointer(snapshot.Number)
	plan.WireProfile.ContextWindowID = snapshot.ContextWindowID
	return plan, nil
}

type FinalizeOpenAICodexWirePlanOptions struct {
	RequestKind       string
	ModelCapabilities CodexModelCapabilities
	MetadataProfile   CodexMetadataProfile
	Compaction        *CodexCompactionTurnMetadata
	CompactionMode    CodexCompactionMode
	FinalModel        string
	FinalServiceTier  string
}

// BuildOpenAICodexRoutingHint derives the gateway-owned routing value from the
// final upstream model and effective service tier. It performs no account or
// request lookup, so callers can freeze the result in an immutable plan.
func BuildOpenAICodexRoutingHint(model, serviceTier string) string {
	model = strings.TrimSpace(model)
	if model == "" || strings.ContainsAny(model, ";=\x00\r\n") {
		return ""
	}
	tier := normalizedOpenAIServiceTierValue(serviceTier)
	switch tier {
	case OpenAIFastTierPriority, OpenAIFastTierFlex, OpenAIFastTierUltrafast:
	default:
		tier = ""
	}
	hint := "model=" + model
	if tier != "" {
		hint += ";tier=" + tier
	}
	if !httpguts.ValidHeaderFieldValue(hint) {
		return ""
	}
	return hint
}

func defaultCodexCompactionMode(mode OpenAIOAuthIdentityProjectionMode) CodexCompactionMode {
	if mode == OpenAIOAuthIdentityProjectionCompact {
		return CodexCompactionModeLegacy
	}
	return CodexCompactionModeRemoteV2
}

func codexCompactionMetadataForMode(
	inbound CodexCompactionTurnMetadata,
	inboundValid bool,
	mode CodexCompactionMode,
) CodexCompactionTurnMetadata {
	implementation := mode.implementation()
	if !inboundValid {
		return DefaultCodexCompactionTurnMetadata(implementation)
	}
	inbound.Implementation = implementation
	return inbound
}

// FinalizeOpenAICodexWirePlan freezes values that are known only after model
// mapping and request-kind selection. It is pure: it reads no account, setting,
// context, clock, or store and returns a deep-copied plan.
func FinalizeOpenAICodexWirePlan(plan OpenAIOAuthIdentityPlan, requestKind string, modelCapabilities CodexModelCapabilities) (OpenAIOAuthIdentityPlan, error) {
	return FinalizeOpenAICodexWirePlanWithOptions(plan, FinalizeOpenAICodexWirePlanOptions{
		RequestKind: requestKind, ModelCapabilities: modelCapabilities,
	})
}

func FinalizeOpenAICodexWirePlanWithOptions(plan OpenAIOAuthIdentityPlan, options FinalizeOpenAICodexWirePlanOptions) (OpenAIOAuthIdentityPlan, error) {
	plan = cloneOpenAIOAuthIdentityPlan(plan)
	if plan.WireProfile.GuardianRequestKind != "" {
		options.FinalServiceTier = ""
	}
	if plan.WireProfile.GuardianRequestKind != "" || strings.TrimSpace(options.FinalModel) != "" || strings.TrimSpace(options.FinalServiceTier) != "" {
		plan.WireProfile.RoutingHint = BuildOpenAICodexRoutingHint(options.FinalModel, options.FinalServiceTier)
	}
	if plan.WireProfile.GuardianRequestKind == "reviewer" {
		plan.WireProfile.RoutingHint = ""
	}
	if !plan.TurnIdentityRequested {
		return plan, nil
	}

	profile := cloneCodexWireProfile(plan.WireProfile)
	kind, suppliedKindValid := ParseCodexWireRequestKind(options.RequestKind)
	if strings.TrimSpace(options.RequestKind) != "" && !suppliedKindValid {
		return plan, fmt.Errorf("%w: request_kind is unsupported", ErrInvalidOpenAICodexWireProfile)
	}
	if !suppliedKindValid {
		kind = profile.RequestKind
	}
	if !kind.valid() {
		kind = CodexWireRequestTurn
	}
	profile.RequestKind = kind
	profile.resolveTurnIDs(kind)
	if kind == CodexWireRequestMemory {
		clearOpenAICodexMemoryTurnIdentity(&plan, &profile)
	}
	if err := profile.Validate(); err != nil {
		return plan, err
	}

	if profile.TurnID.ValidFor(kind) {
		if profile.TurnID.Value != plan.RequestTurn.ID {
			plan.RequestTurn.ID = profile.TurnID.Value
			plan.RequestTurn.TypedID = profile.TurnID
			plan.RequestTurn.Explicit = true
			plan.RequestTurn.Generated = false
			if profile.TurnStartedAtSet {
				plan.RequestTurn.StartedAtUnixMS = profile.TurnStartedAtUnixMS
			} else if profile.TurnID.Kind == CodexTurnIDUserUUIDv7 {
				plan.RequestTurn.StartedAtUnixMS = codexUUIDv7Time(profile.TurnID.Value)
			} else {
				plan.RequestTurn.StartedAtUnixMS = 0
			}
		}
	} else if turnID, valid := plan.RequestTurn.codexTurnID(kind); valid {
		profile.TurnID = turnID
		profile.turnIDPresent = true
		profile.turnIDCandidates = appendCodexTurnIDCandidate(profile.turnIDCandidates, turnID.Value)
	}
	if !profile.TurnStartedAtSet && plan.RequestTurn.StartedAtUnixMS > 0 {
		profile.TurnStartedAtUnixMS = plan.RequestTurn.StartedAtUnixMS
		profile.TurnStartedAtSet = true
	}
	if kind == CodexWireRequestPrewarm {
		// Prewarm establishes transport affinity but is not a dispatched turn.
		// Keep RequestTurn on the compatible plan lifecycle while omitting its
		// request-instance and turn-lineage fields from the wire snapshot.
		profile.TurnID = CodexTurnID{}
		profile.TurnLineage.ParentTurnID = CodexTurnID{}
		profile.TurnLineage.RootTurnID = CodexTurnID{}
		profile.TurnStartedAtUnixMS = 0
		profile.TurnStartedAtSet = false
		profile.turnIDCandidates = nil
		profile.parentTurnIDCandidates = nil
		profile.rootTurnIDCandidates = nil
		profile.turnIDPresent = false
		profile.parentTurnIDPresent = false
		profile.rootTurnIDPresent = false
		profile.turnIDMalformed = false
		profile.parentTurnIDMalformed = false
		profile.rootTurnIDMalformed = false
	}

	if plan.InstallationPolicy == OpenAIOAuthInstallationAccountPin && plan.InstallationEnabled {
		profile.InstallationID = strings.TrimSpace(plan.InstallationID)
	}
	if plan.TurnIdentityEnabled {
		profile.SessionID = plan.TurnIdentity.SessionID
		profile.ThreadID = plan.TurnIdentity.ThreadID
		if kind != CodexWireRequestMemory {
			profile.TurnLineage.ParentThreadID = plan.TurnIdentity.ParentThreadID
			profile.TurnLineage.ForkedFromThreadID = plan.TurnIdentity.ForkedFromThreadID
			profile.GuardianClassifierSourceThreadID = plan.TurnIdentity.GuardianClassifierSourceThreadID
		}
	}
	profile.WindowID = ""
	profile.WindowNumber = nil
	profile.ContextWindowID = ""
	if ValidateOpenAICodexWindowSnapshot(plan.Window) == nil && plan.Window.ThreadID == plan.TurnIdentity.ThreadID {
		profile.WindowID = plan.Window.WindowID()
		if kind.hasTurnIdentity() {
			profile.WindowNumber = uint64Pointer(plan.Window.Number)
			profile.ContextWindowID = plan.Window.ContextWindowID
		}
	}
	if strings.TrimSpace(profile.TurnLineage.ForkedFromThreadID) == "" {
		profile.TurnLineage.ForkedFromOrdinalExclusive = nil
	}

	if kind == CodexWireRequestCompaction {
		mode := options.CompactionMode
		if !mode.valid() {
			// RequestKind is client-visible compatibility metadata, not proof of a
			// physical compaction lifecycle. Only the transport classifier may arm
			// a mode. Keep the historical wire default below while leaving the
			// server-owned mode empty so delivery cannot advance a window.
			mode = CodexCompactionModeNone
		}
		inbound, inboundValid := parseCodexCompactionMetadata(profile.Compaction)
		if options.Compaction != nil && options.Compaction.Valid() {
			inbound, inboundValid = *options.Compaction, true
		}
		wireMode := mode
		if !wireMode.valid() {
			wireMode = defaultCodexCompactionMode(plan.ProjectionMode)
		}
		profile.Compaction = marshalCodexCompactionMetadata(codexCompactionMetadataForMode(inbound, inboundValid, wireMode))
		profile.CompactionMode = mode
	} else {
		profile.Compaction = nil
		profile.CompactionMode = CodexCompactionModeNone
	}
	modelCapabilities := options.ModelCapabilities
	profile.ToolNamespacesAllowed = modelCapabilities.UseResponsesLite
	metadataProfile := options.MetadataProfile.normalized()
	profile.ToolNamespacesInfoAllowed = modelCapabilities.UseResponsesLite && metadataProfile.TurnMetadataIncludesToolInfo
	if modelCapabilities.Known && kind != CodexWireRequestMemory {
		profile.NodeREPLAutoReviewRequired = boolPointer(modelCapabilities.NodeREPLAutoReviewRequired)
		profile.NodeREPLDisabled = boolPointer(modelCapabilities.NodeREPLDisabled)
	}
	if !profile.ToolNamespacesInfoAllowed {
		profile.ToolNamespacesInfo = nil
	}
	if profile.GuardianRequestKind != "" || strings.TrimSpace(options.FinalModel) != "" || strings.TrimSpace(options.FinalServiceTier) != "" {
		profile.RoutingHint = BuildOpenAICodexRoutingHint(options.FinalModel, options.FinalServiceTier)
	}
	if profile.GuardianRequestKind == "reviewer" {
		profile.RoutingHint = ""
	}
	profile = profile.withDefaults(metadataProfile)
	relation := normalizedOpenAICodexTurnRelation(plan.TurnIdentity)
	rootTurn := relation == OpenAICodexTurnRelationRoot && plan.TurnIdentity.SessionID == plan.TurnIdentity.ThreadID
	independentTurn := relation == OpenAICodexTurnRelationIndependent && kind == CodexWireRequestTurn &&
		profile.GuardianRequestKind == "" && profile.TurnLineage.ParentTurnID.Value == ""
	if !profile.rootTurnIDPresent && plan.TurnIdentityEnabled &&
		(rootTurn || independentTurn) &&
		plan.TurnIdentity.ParentThreadID == "" && plan.TurnIdentity.ForkedFromThreadID == "" &&
		profile.SubagentHeader == "" && profile.SubagentKind == "" &&
		profile.TurnID.ValidFor(kind) {
		profile.TurnLineage.RootTurnID = profile.TurnID
		profile.rootTurnIDPresent = true
		profile.rootTurnIDCandidates = appendCodexTurnIDCandidate(profile.rootTurnIDCandidates, profile.TurnID.Value)
	}
	if err := profile.Validate(); err != nil {
		return plan, err
	}
	plan.WireProfile = profile
	return plan, nil
}

func clearOpenAICodexMemoryTurnIdentity(plan *OpenAIOAuthIdentityPlan, profile *CodexWireProfile) {
	if plan != nil {
		plan.RequestTurn = OpenAICodexRequestTurnSnapshot{}
	}
	if profile == nil {
		return
	}
	profile.AgentName = ""
	profile.TurnID = CodexTurnID{}
	profile.TurnLineage = CodexTurnLineage{}
	profile.GuardianClassifierSourceThreadID = ""
	profile.TurnStartedAtUnixMS = 0
	profile.TurnStartedAtSet = false
	profile.Compaction = nil
	profile.CompactionMode = CodexCompactionModeNone
	profile.turnIDCandidates = nil
	profile.parentTurnIDCandidates = nil
	profile.rootTurnIDCandidates = nil
	profile.turnIDPresent = false
	profile.parentTurnIDPresent = false
	profile.rootTurnIDPresent = false
	profile.turnIDMalformed = false
	profile.parentTurnIDMalformed = false
	profile.rootTurnIDMalformed = false
	profile.InvalidReason = ""
}
