package service

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

const openAIGroupOfficialCatalogMaxSources = 4

type officialCatalogDeadlineContextKey struct{}

// BuildOpenAIGroupModelsCatalog separates public routing names from ModelInfo
// metadata. Official descriptions never grant account access: all names are
// projected through the group's existing routes before the final allowlist.
// Composite and other platforms deliberately retain their existing builders.
func (s *OpenAIGatewayService) BuildOpenAIGroupModelsCatalog(ctx context.Context, group *Group, clientVersion, ifNoneMatch string, codex bool, maxAccountSwitches ...int) (*OpenAIModelsResponse, *Account, error) {
	if s == nil || s.accountRepo == nil || group == nil || group.Platform != PlatformOpenAI {
		return nil, nil, fmt.Errorf("OpenAI group model catalog requires an OpenAI group and account repository")
	}
	ctx = context.WithValue(ctx, catalogSourceReadOnlyContextKey{}, true)
	visible, accounts, err := s.loadCatalogAccounts(ctx, group.ID)
	if err != nil {
		return nil, nil, err
	}
	projectionVersion := "empty"
	if len(accounts) > 0 {
		projectionVersion = accounts[0].catalogProjectionVersion
	}
	var fixed []pinnedOpenAIModelsResult
	var selected *Account
	if group.CodexModelsManifestConfig.Enabled {
		fetch := func(fetchCtx context.Context, account *Account) (*OpenAIModelsResponse, error) {
			// The existing Codex source accepts both models[] and data[]. Preserve
			// that raw membership before its compatibility metadata is rebuilt.
			response, fetchErr := s.fetchCodexModelsManifest(fetchCtx, account, clientVersion, "", true)
			if fetchErr != nil {
				return nil, fetchErr
			}
			return s.cachedPinnedOpenAIGroupSource(fetchCtx, group, account, response)
		}
		fixed, err = s.fetchPinnedOpenAIModels(ctx, group, fetch, accounts)
		if err != nil && ctx.Err() == nil && group.CodexModelsManifestConfig.FallbackToScheduler {
			maxSwitches := 3
			if len(maxAccountSwitches) != 0 && maxAccountSwitches[0] > 0 {
				maxSwitches = maxAccountSwitches[0]
			}
			fixed, err = s.fetchScheduledOpenAIModels(ctx, group, maxSwitches, fetch)
		}
		if err != nil {
			return nil, nil, err
		}
		selected = fixed[0].account
		accounts = make([]Account, 0, len(fixed))
		for _, result := range fixed {
			accounts = append(accounts, *result.account)
		}
	}

	// A public official file supplies metadata only. Its data never enters the
	// OAuth authorization capability observer, including when the live source
	// is unavailable or a whitelist adds a model absent from that authorization.
	official, officialAccount := s.fetchGroupOfficialCodexModels(ctx, group, visible, clientVersion)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	public, err := s.getPublicOfficialCodexModels(ctx)
	if err != nil {
		return nil, nil, err
	}
	if selected == nil {
		selected = officialAccount
	}
	var automatic []pinnedOpenAIModelsResult
	if official == nil {
		if !group.CodexModelsManifestConfig.Enabled {
			automatic, err = s.fetchGroupAPIKeyCodexModels(ctx, group, visible, clientVersion, projectionVersion)
			if err != nil {
				return nil, nil, err
			}
			if len(automatic) > 0 {
				selected = automatic[0].account
			}
		}
		official = public
	}
	return s.cachedOpenAIGroupModelsCatalog(ctx, group, visible, accounts, fixed, official, public, ifNoneMatch, clientVersion, projectionVersion, codex, selected, automatic...)
}

// fetchGroupOfficialCodexModels tries only distinct, currently authorized OAuth
// sources from this group. An API-key-only group does no per-account probing.
// Every attempt and detached cache refresh shares the same overall deadline.
func (s *OpenAIGatewayService) fetchGroupOfficialCodexModels(ctx context.Context, group *Group, accounts []Account, clientVersion string) (*OpenAIModelsResponse, *Account) {
	ctx, cancel := context.WithTimeout(ctx, codexModelsManifestRequestTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	ctx = context.WithValue(ctx, officialCatalogDeadlineContextKey{}, deadline)
	candidates := make([]Account, 0, len(accounts))
	for _, account := range accounts {
		if account.IsOpenAIOAuth() && account.IsSchedulable() {
			candidates = append(candidates, account)
		}
	}
	// Pinned OAuth sources retain the administrator's ordering; other sources
	// follow the same priority/LRU policy used by ordinary catalog discovery.
	pinnedOrder := make(map[int64]int)
	if group.CodexModelsManifestConfig.Enabled {
		for i, id := range group.CodexModelsManifestConfig.AccountIDs {
			pinnedOrder[id] = i + 1
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		left, right := pinnedOrder[candidates[i].ID], pinnedOrder[candidates[j].ID]
		if left != right && (left != 0 || right != 0) {
			return left != 0 && (right == 0 || left < right)
		}
		if candidates[i].Priority != candidates[j].Priority {
			return candidates[i].Priority < candidates[j].Priority
		}
		if candidates[i].LastUsedAt == nil || candidates[j].LastUsedAt == nil {
			return candidates[i].LastUsedAt == nil && candidates[j].LastUsedAt != nil
		}
		return candidates[i].LastUsedAt.Before(*candidates[j].LastUsedAt)
	})
	seenOwners := make(map[int64]bool)
	attempts := 0
	for i := range candidates {
		if ctx.Err() != nil || attempts == openAIGroupOfficialCatalogMaxSources {
			break
		}
		account := &candidates[i]
		ownerID := account.ID
		if account.IsShadow() {
			ownerID = *account.ParentAccountID
		}
		// All candidates in this request use the same captured OS. Deduplicating
		// the owner before credential resolution also bounds shared-parent reads.
		if seenOwners[ownerID] {
			continue
		}
		seenOwners[ownerID] = true
		attempts++
		if _, projected := s.accountRepo.(CatalogAccountProjectionReader); projected {
			full, loadErr := s.accountRepo.GetByID(ctx, account.ID)
			if loadErr != nil || full == nil || !full.IsSchedulable() || !containsInt64(full.GroupIDs, group.ID) {
				continue
			}
			currentOwner := full.ID
			if full.IsShadow() {
				currentOwner = *full.ParentAccountID
			}
			if currentOwner != ownerID {
				continue
			}
			account = full
		}
		scoped, err := ResolveOpenAIOAuthCredentialAccount(ctx, s.accountRepo, account, OpenAIRequestOSFromContext(ctx).Family)
		if err != nil {
			continue
		}
		manifest, err := s.fetchCodexModelsManifest(ctx, scoped, clientVersion, "", true)
		if err == nil {
			// A pinned catalog can supply membership while another OAuth
			// account supplies the official descriptor. Keep their scopes apart.
			result := *manifest
			result.catalogAccountID = account.ID
			return &result, scoped
		}
	}
	return nil, nil
}

func officialCatalogRefreshDeadline(ctx context.Context) time.Time {
	deadline, _ := ctx.Value(officialCatalogDeadlineContextKey{}).(time.Time)
	return deadline
}

func buildFilteredOpenAIGroupModelsCatalog(filter ChannelModelFilter, group *Group, visible, accounts []Account, fixed []pinnedOpenAIModelsResult, official, public *OpenAIModelsResponse, ifNoneMatch string, codex bool, selected *Account, automatic ...pinnedOpenAIModelsResult) (*OpenAIModelsResponse, *Account, error) {
	envelope, officialEntries, err := modelCatalogEntries(official.Body, "models")
	if err != nil {
		return nil, nil, err
	}
	_, publicEntries, err := modelCatalogEntries(public.Body, "models")
	if err != nil {
		return nil, nil, err
	}
	officialByID := indexCodexCatalogModels(officialEntries)
	publicByID := indexCodexCatalogModels(publicEntries)
	// Keep complete fixed-source descriptors before their standard-list projection
	// discards Codex fields. These are metadata only; membership is filtered below.
	fixedByID := make(map[string]json.RawMessage)
	fixedMetadata := make(map[string]map[string]json.RawMessage)
	live := make(groupModelDeclarations, len(fixed)+len(automatic))
	for _, result := range fixed {
		entriesByID := live[result.account.ID]
		if entriesByID == nil {
			entriesByID = make(map[string]json.RawMessage)
			live[result.account.ID] = entriesByID
		}
		if _, entries, sourceErr := modelCatalogEntries(result.response.upstreamSourceBody, "models"); sourceErr == nil {
			for id, raw := range indexCodexCatalogModels(entries) {
				if entriesByID[id] == nil {
					entriesByID[id] = raw
				}
				if fixedByID[id] == nil && fixedMetadata[id] == nil {
					fixedByID[id] = raw
				}
			}
		} else if _, entries, listErr := modelCatalogEntries(result.response.upstreamSourceBody, "data"); listErr == nil {
			for _, raw := range entries {
				var fields map[string]json.RawMessage
				if json.Unmarshal(raw, &fields) != nil {
					continue
				}
				var id string
				if json.Unmarshal(fields["id"], &id) != nil || strings.TrimSpace(id) == "" {
					continue
				}
				// A standard ID-only entry provides membership, not a descriptor.
				for _, key := range []string{"id", "object", "created", "owned_by", "slug"} {
					delete(fields, key)
				}
				id = strings.TrimSpace(id)
				if entriesByID[id] == nil {
					entriesByID[id] = raw
				}
				if len(fields) != 0 && fixedMetadata[id] == nil && fixedByID[id] == nil {
					fixedMetadata[id] = fields
				}
			}
		}
	}
	officialID := official.catalogAccountID
	if officialID == 0 && fixed == nil && selected != nil && selected.IsOpenAIOAuthLike() {
		officialID = selected.ID
	}
	if officialID != 0 && official != public && live[officialID] == nil {
		live[officialID] = officialByID
	}
	automaticIDs, automaticDescriptors, automaticStandard, err := indexAutomaticOpenAIGroupSources(group, automatic, live)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, 0, len(officialEntries)+len(automaticIDs))
	standardEntries := make(map[string]json.RawMessage)
	if fixed != nil {
		for _, result := range fixed {
			_, entries, decodeErr := modelCatalogEntries(result.response.Body, "data")
			if decodeErr != nil {
				return nil, nil, decodeErr
			}
			for _, raw := range entries {
				var entry struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(raw, &entry) != nil || strings.TrimSpace(entry.ID) == "" {
					continue
				}
				if _, exists := standardEntries[entry.ID]; !exists {
					ids = append(ids, entry.ID)
					standardEntries[entry.ID] = raw
				}
			}
		}
	} else {
		ids = append(ids, automaticIDs...)
		maps.Copy(standardEntries, automaticStandard)
		for _, raw := range officialEntries {
			var entry struct {
				Slug string `json:"slug"`
			}
			if json.Unmarshal(raw, &entry) == nil {
				ids = append(ids, entry.Slug)
			}
		}
		ids = append(ids, collectConfiguredCodexModelIDs(visible, openAIGroupCatalogIgnoresModelMapping)...)
		// Preserve standard Images discovery without adding stale LLM defaults
		// back into the official catalog. Codex pickers continue to omit media.
		if !codex {
			for _, id := range openai.DefaultModelIDs() {
				if isCodexDedicatedMediaModel(id) {
					ids = append(ids, id)
				}
			}
		}
		if group.ModelAllowlistEnabled() {
			for _, id := range group.ModelAllowlist.Models {
				if !strings.Contains(id, "*") {
					ids = append(ids, id)
				}
			}
		}
		filtered := ids[:0]
		for _, id := range ids {
			if openAIGroupCatalogCanRoute(group, visible, id) {
				filtered = append(filtered, id)
			}
		}
		ids = filtered
	}
	// Hidden automatic modes come only from authorized live source catalogs.
	// Preserve their capabilities while the group and account filters control
	// membership; retained entries use the same visible picker policy as others.
	hiddenAuto := make(map[string]json.RawMessage)
	if codex && group.CodexModelsManifestConfig.KeepHiddenAutoModes {
		liveEntries := make(map[string]json.RawMessage)
		if official != public {
			maps.Copy(liveEntries, officialByID)
		}
		maps.Copy(liveEntries, fixedByID)
		for id, descriptor := range automaticDescriptors {
			if descriptor.raw != nil {
				liveEntries[id] = descriptor.raw
			}
		}
		hiddenIDs := make([]string, 0)
		for id, raw := range liveEntries {
			if strings.HasPrefix(id, codexAutoModelPrefix) && codexModelHidden(raw) && openAIGroupCatalogCanRoute(group, accounts, id) {
				hiddenAuto[id] = raw
				hiddenIDs = append(hiddenIDs, id)
			}
		}
		sort.Strings(hiddenIDs)
		ids = append(ids, hiddenIDs...)
	}
	ids = uniqueOpenAIGroupCatalogIDs(ids)
	if group.ModelAllowlistEnabled() {
		ids = group.ModelAllowlist.FilterForListing(ids)
	}
	ids = filterRetiredOpenAIModelIDs(accounts, ids)
	ids = filter.FilterIDs(ids)
	// Hidden auto modes are retained only for the opted-in Codex representation.
	// Other auto modes still require an explicit model selection.
	filteredIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if hiddenAuto[id] != nil {
			filteredIDs = append(filteredIDs, id)
			continue
		}
		if !codex && isCodexDedicatedMediaModel(id) {
			filteredIDs = append(filteredIDs, id)
		} else if len(FilterCodexModelIDsForGroup([]string{id}, group)) != 0 {
			filteredIDs = append(filteredIDs, id)
		}
	}
	ids = filteredIDs

	models := make([]json.RawMessage, 0, len(ids))
	unknownIDs := make([]string, 0)
	descriptors := make(map[string]json.RawMessage, len(ids))
	routes := visible
	if fixed != nil {
		routes = accounts
	}
	var declarations groupModelDeclarations
	var overrides map[string]codexModelMetadataOverride
	if codex {
		declarations = live
		overrides = make(map[string]codexModelMetadataOverride, len(ids))
	}
	for _, id := range ids {
		if raw := hiddenAuto[id]; raw != nil && !(group.ModelAllowlistEnabled() && stringSliceContains(group.ModelAllowlist.Models, id)) {
			descriptors[id], _, err = listedCodexModel(raw, id)
			if err != nil {
				return nil, nil, err
			}
			continue
		}
		target, metadata := declarations.forModel(group, visible, id)
		if fixed != nil {
			target = openAIGroupCatalogMetadataTarget(group, routes, id)
		}
		if codex {
			if metadata.nonChat() {
				continue
			}
			overrides[id] = metadata
		}
		sourceIndex := fixedByID
		upstreamFields := fixedMetadata[id]
		if upstreamFields != nil {
			target = id
		}
		if descriptor, exists := automaticDescriptors[id]; exists {
			// Public descriptions take precedence over an alias's mapped target.
			own, _ := selectOpenAIGroupCodexDescriptorWithDeepSeekOverride(id, id, fixedByID, officialByID, publicByID, group.DeepSeekCyberCatalogOverride)
			if descriptor.modelID != id && own != nil {
				target = id
			}
			if descriptor.modelID == id || own == nil {
				target = descriptor.modelID
				sourceIndex = map[string]json.RawMessage{target: descriptor.raw}
				upstreamFields = descriptor.fields
			}
		}
		raw, metadataID := selectOpenAIGroupCodexDescriptorWithDeepSeekOverride(id, target, sourceIndex, officialByID, publicByID, group.DeepSeekCyberCatalogOverride)
		if raw == nil && upstreamFields != nil {
			// A native partial descriptor must not inherit mapped-target defaults
			// even when both official catalogs are missing its public model.
			raw, err = json.Marshal(newConfiguredCodexModelDescriptor(target))
			if err != nil {
				return nil, nil, err
			}
			metadataID = target
		}
		if raw == nil {
			unknownIDs = append(unknownIDs, id)
			continue
		}
		descriptors[id], err = projectOpenAIGroupCodexDescriptor(raw, id, metadataID, upstreamFields, overrides[id], group.DeepSeekCyberCatalogOverride)
		if err != nil {
			return nil, nil, err
		}
	}
	if len(unknownIDs) > 0 {
		fallback, buildErr := buildCodexModelsManifestForAccounts(PlatformOpenAI, unknownIDs, openAIGroupCatalogSynthesisAccounts(routes), group, nil, true)
		if buildErr != nil {
			return nil, nil, buildErr
		}
		_, entries, decodeErr := modelCatalogEntries(fallback, "models")
		if decodeErr != nil {
			return nil, nil, decodeErr
		}
		for id, raw := range indexCodexCatalogModels(entries) {
			metadataID := openAIGroupCatalogMetadataTarget(group, routes, id)
			if fixedMetadata[id] != nil {
				metadataID = id
			}
			descriptors[id], err = projectOpenAIGroupCodexDescriptor(raw, id, metadataID, fixedMetadata[id], overrides[id], group.DeepSeekCyberCatalogOverride)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	for _, id := range ids {
		if raw := descriptors[id]; raw != nil {
			models = append(models, raw)
			continue
		}
		// The ordinary /models list also exposes non-chat IDs omitted by
		// the Codex fallback builder. Membership was authorized above.
		if !codex {
			raw, _ := json.Marshal(map[string]string{"slug": id, "display_name": id})
			models = append(models, raw)
		}
	}
	envelope["models"], err = json.Marshal(models)
	if err != nil {
		return nil, nil, err
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return nil, nil, err
	}
	if !codex {
		body, err = standardOpenAIModelsBody(body, true)
		if err != nil {
			return nil, nil, err
		}
		// Standard fixed-source catalogs keep provider extension fields. Their
		// names and order are the same as the final manifest's public projection.
		if len(standardEntries) > 0 {
			body, err = preserveFixedStandardModelEntries(body, standardEntries, descriptors)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	response := &OpenAIModelsResponse{Body: body, ETag: codexModelsManifestBodyETag(body)}
	response.sourceETags = append(response.sourceETags, official.upstreamCatalogETags()...)
	response.sourceScopes = append(response.sourceScopes, official.sourceScopes...)
	for _, result := range fixed {
		response.sourceETags = append(response.sourceETags, result.response.upstreamCatalogETags()...)
		response.sourceScopes = append(response.sourceScopes, result.response.sourceScopes...)
	}
	for _, result := range automatic {
		response.sourceETags = append(response.sourceETags, result.response.upstreamCatalogETags()...)
		response.sourceScopes = append(response.sourceScopes, result.response.sourceScopes...)
	}
	if codexModelsManifestETagMatches(ifNoneMatch, response.ETag) {
		response.Body = nil
		response.NotModified = true
	}
	return response, selected, nil
}

func indexCodexCatalogModels(entries []json.RawMessage) map[string]json.RawMessage {
	indexed := make(map[string]json.RawMessage, len(entries))
	for _, raw := range entries {
		var entry struct {
			Slug string `json:"slug"`
		}
		if json.Unmarshal(raw, &entry) == nil && strings.TrimSpace(entry.Slug) != "" {
			if _, exists := indexed[entry.Slug]; !exists {
				indexed[entry.Slug] = raw
			}
		}
	}
	return indexed
}

func lookupOfficialCodexCatalogModel(index map[string]json.RawMessage, modelID string) json.RawMessage {
	if raw := index[modelID]; raw != nil {
		return raw
	}
	canonical := canonicalizeOpenAIModelAliasSpelling(modelID)
	if raw := index[canonical]; raw != nil {
		return raw
	}
	// Only established suffixes inherit a descriptor; unknown names never use
	// the broad forwarding normalizer's heuristic family fallback.
	var match string
	for id := range index {
		if len(id) > len(match) && openai.IsKnownCodexModelVariant(canonical, id) {
			match = id
		}
	}
	return index[match]
}

func canonicalCyberDescriptorID(modelID string) string {
	canonical := canonicalizeOpenAIModelAliasSpelling(modelID)
	for _, family := range []string{"gpt-5.6-cyber", "gpt-6-cyber"} {
		if openai.IsKnownCodexModelVariant(canonical, family) {
			return family
		}
	}
	return canonical
}

func selectOpenAIGroupCodexDescriptorWithDeepSeekOverride(publicID, targetID string, fixed, official, public map[string]json.RawMessage, enabled bool) (json.RawMessage, string) {
	if !enabled || (publicID != deepSeekFlashCyberCatalogModel && targetID != deepSeekFlashCyberCatalogModel) {
		return selectOpenAIGroupCodexDescriptor(publicID, targetID, fixed, official, public)
	}
	if publicID == deepSeekFlashCyberCatalogModel {
		return deepSeekFlashCyberDescriptorJSON, publicID
	}
	if raw, ok := codexUserModelDescriptorOverride(canonicalCyberDescriptorID(publicID)); ok {
		return raw, publicID
	}
	for _, catalog := range []map[string]json.RawMessage{fixed, official, public, bundledOfficialCodexDescriptors} {
		if raw := lookupOfficialCodexCatalogModel(catalog, publicID); raw != nil {
			return raw, publicID
		}
	}
	return deepSeekFlashCyberDescriptorJSON, targetID
}

func selectOpenAIGroupCodexDescriptor(publicID, targetID string, fixed, official, public map[string]json.RawMessage) (json.RawMessage, string) {
	// A routing mapping does not replace a known public model's description.
	// Only aliases absent from the upstream catalog inherit their target's fields.
	ids := [2]string{publicID, targetID}
	for i, id := range ids {
		if i != 0 && id == publicID {
			continue
		}
		if raw, ok := codexUserModelDescriptorOverride(canonicalCyberDescriptorID(id)); ok {
			return raw, id
		}
		if raw := lookupOfficialCodexCatalogModel(fixed, id); raw != nil {
			return raw, id
		}
		if raw := lookupOfficialCodexCatalogModel(official, id); raw != nil {
			return raw, id
		}
	}
	for i, id := range ids {
		if i != 0 && id == publicID {
			continue
		}
		if raw := lookupOfficialCodexCatalogModel(public, id); raw != nil {
			return raw, id
		}
	}
	for i, id := range ids {
		if i != 0 && id == publicID {
			continue
		}
		if raw := lookupOfficialCodexCatalogModel(bundledOfficialCodexDescriptors, id); raw != nil {
			return raw, id
		}
	}
	return nil, targetID
}

func projectOpenAIGroupCodexDescriptor(raw json.RawMessage, publicID, metadataID string, upstreamFields map[string]json.RawMessage, metadata codexModelMetadataOverride, deepSeekCyberOverride bool) (json.RawMessage, error) {
	if deepSeekCyberOverride && (publicID == deepSeekFlashCyberCatalogModel || (metadataID == deepSeekFlashCyberCatalogModel && len(upstreamFields) == 0)) {
		return projectDeepSeekFlashCyberDescriptor(publicID)
	}
	return projectOfficialCodexDescriptor(raw, publicID, metadataID, upstreamFields, metadata)
}

func projectOfficialCodexDescriptor(raw json.RawMessage, publicID, metadataID string, upstreamFields map[string]json.RawMessage, metadata codexModelMetadataOverride) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	var sourceID string
	_ = json.Unmarshal(fields["slug"], &sourceID)
	fields["slug"], _ = json.Marshal(publicID)
	if sourceID != publicID {
		fields["display_name"], _ = json.Marshal(publicID)
	}
	// Cyber attachments remain authoritative for their own public descriptors.
	if _, overridden := codexUserModelDescriptorOverride(canonicalCyberDescriptorID(publicID)); !overridden && len(upstreamFields) > 0 {
		if _, hasBase := upstreamFields["base_instructions"]; hasBase {
			if _, hasMessages := upstreamFields["model_messages"]; !hasMessages {
				delete(fields, "model_messages")
			}
		}
		for key, value := range upstreamFields {
			fields[key] = value
		}
		if metadataID != publicID {
			fields["display_name"], _ = json.Marshal(publicID)
		}
	}
	if _, err := completeCodexTruncationPolicy(fields); err != nil {
		return nil, err
	}
	fields["shell_type"] = json.RawMessage(`"unified_exec"`)
	fields["visibility"] = json.RawMessage(`"list"`)
	if _, overridden := codexUserModelDescriptorOverride(canonicalCyberDescriptorID(metadataID)); !overridden {
		applyGroupModelDeclarations(fields, metadata, metadataID)
	}
	if usesDeepSeekCodexProfile(publicID) || usesDeepSeekCodexProfile(metadataID) {
		if _, err := applyDeepSeekCodexProfile(fields); err != nil {
			return nil, err
		}
	}
	if !metadata.audioInput {
		var modalities []string
		if json.Unmarshal(fields["input_modalities"], &modalities) == nil && stringSliceContains(modalities, "audio") {
			fields["input_modalities"], _ = json.Marshal(codexAudioInputModalities(modalities, false))
		}
	}
	// Add Fast to Blue, including aliases using Blue metadata.
	if sourceID == "gpt-daybreak-blue-latest" || publicID == "gpt-daybreak-blue-latest" || metadataID == "gpt-daybreak-blue-latest" {
		fields["additional_speed_tiers"] = json.RawMessage(`["fast"]`)
		fields["service_tiers"] = json.RawMessage(`[{"id":"priority","name":"Fast","description":"1.5x speed, increased usage"}]`)
	}
	return json.Marshal(fields)
}

func uniqueOpenAIGroupCatalogIDs(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" && !strings.Contains(id, "*") && !seen[id] {
			seen[id] = true
			result = append(result, id)
		}
	}
	return result
}

func openAIGroupCatalogCanRoute(group *Group, accounts []Account, modelID string) bool {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" || strings.Contains(modelID, "*") {
		return false
	}
	routed := group.GetRoutingAccountIDs(modelID)
	for i := range accounts {
		account := &accounts[i]
		if account.IsOpenAI() && (len(routed) == 0 || containsInt64(routed, account.ID)) && account.IsModelSupported(modelID) {
			return true
		}
	}
	return false
}

func openAIGroupCatalogMetadataTarget(group *Group, accounts []Account, modelID string) string {
	target, _ := groupModelDeclarations(nil).forModel(group, accounts, modelID)
	return target
}

func openAIGroupCatalogIgnoresModelMapping(account *Account) bool {
	return openAIGroupCatalogUsesPassthroughNames(account) && !account.IsOpenAIPassthroughModelFilterEnabled()
}

func openAIGroupCatalogUsesPassthroughNames(account *Account) bool {
	return account.IsOpenAIPassthroughEnabled() && !account.IsCodexEngine() &&
		(account.IsOpenAIPassthroughModelFilterEnabled() || !shouldForwardOpenAIResponsesViaRawChatCompletions(account))
}

func openAIGroupCatalogSynthesisAccounts(accounts []Account) []Account {
	// Legacy synthesis consults mappings in several capability helpers. Supply
	// independent projections so stale passthrough mappings cannot hide unknown
	// models or borrow unrelated model capabilities, without changing Composite.
	projected := append([]Account(nil), accounts...)
	for i := range projected {
		if openAIGroupCatalogUsesPassthroughNames(&projected[i]) {
			projected[i].Credentials = maps.Clone(projected[i].Credentials)
			if projected[i].IsOpenAIPassthroughModelFilterEnabled() {
				if projected[i].Credentials == nil {
					projected[i].Credentials = make(map[string]any)
				}
				mapping := projected[i].GetModelMapping()
				sources := make(map[string]any, len(mapping))
				for id := range mapping {
					sources[id] = id
				}
				projected[i].Credentials["model_mapping"] = sources
			} else {
				delete(projected[i].Credentials, "model_mapping")
			}
		}
	}
	return projected
}

func preserveFixedStandardModelEntries(body []byte, source, descriptors map[string]json.RawMessage) ([]byte, error) {
	envelope, entries, err := modelCatalogEntries(body, "data")
	if err != nil {
		return nil, err
	}
	for i, raw := range entries {
		var entry struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &entry) == nil && source[entry.ID] != nil {
			var fields, descriptor, projected map[string]json.RawMessage
			if err := json.Unmarshal(source[entry.ID], &fields); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(raw, &projected); err != nil {
				return nil, err
			}
			if len(descriptors[entry.ID]) > 0 {
				if err := json.Unmarshal(descriptors[entry.ID], &descriptor); err != nil {
					return nil, err
				}
				// Provider-specific standard fields survive, but fields shared with
				// the official ModelInfo cannot override the selected description.
				for key := range fields {
					if key == "id" || key == "object" || key == "created" || key == "owned_by" {
						continue
					}
					if value, exists := descriptor[key]; exists {
						fields[key] = value
					}
				}
			}
			fields["id"] = projected["id"]
			fields["object"] = projected["object"]
			if displayName := projected["display_name"]; displayName != nil {
				fields["display_name"] = displayName
			}
			entries[i], err = json.Marshal(fields)
			if err != nil {
				return nil, err
			}
		}
	}
	envelope["data"], err = json.Marshal(entries)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope)
}
