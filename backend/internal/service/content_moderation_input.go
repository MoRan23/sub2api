package service

import (
	"crypto/rand"
	"math/big"
	"strings"

	"github.com/tidwall/gjson"
)

func ExtractContentModerationText(protocol string, body []byte) string {
	return ExtractContentModerationInput(protocol, body).Text
}

func ExtractContentModerationInput(protocol string, body []byte) ContentModerationInput {
	return extractContentModerationInput(protocol, body, true)
}

// Keyword checks share semantic moderation's current-user boundaries, but must
// inspect client-supplied reminder blocks as ordinary user text.
func extractContentModerationKeywordText(protocol string, body []byte) string {
	return extractContentModerationInput(protocol, body, false).Text
}

type moderationTextCollector struct {
	filterReminders bool
	keywordParts    *[]string
	skipImages      bool
}

func extractContentModerationInput(protocol string, body []byte, filterReminders bool) ContentModerationInput {
	collector := moderationTextCollector{filterReminders: filterReminders}
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return ContentModerationInput{}
	}
	return collector.extract(protocol, parseRawJSONView(body))
}

// Both policies use the same latest-user boundary. Collect their different text
// views in one pass: keywords include reminder text, semantic moderation does
// not. Only the owned result may leave this synchronous borrowed-body reader.
func extractContentModerationInputs(protocol string, body []byte) (ContentModerationInput, string) {
	return extractContentModerationInputFast(protocol, body, true, true)
}

func extractContentModerationInputFast(protocol string, body []byte, includeKeywords, includeImages bool) (ContentModerationInput, string) {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return ContentModerationInput{}, ""
	}
	var keywords []string
	collector := moderationTextCollector{filterReminders: true, skipImages: !includeImages}
	if includeKeywords {
		collector.keywordParts = &keywords
	}
	content := collector.extract(protocol, parseRawJSONView(body))
	return content, strings.Clone(normalizeContentModerationText(strings.Join(keywords, "\n")))
}

func (collector moderationTextCollector) extract(protocol string, root gjson.Result) ContentModerationInput {
	var parts []string
	var images []string
	switch protocol {
	case ContentModerationProtocolAnthropicMessages:
		collector.collectLastAnthropicUserMessage(root.Get("messages"), &parts, &images)
	case ContentModerationProtocolOpenAIChat:
		collector.collectLastRoleMessage(root.Get("messages"), "user", &parts, &images)
	case ContentModerationProtocolOpenAIResponses:
		collector.collectLastResponsesInput(root.Get("input"), &parts, &images)
	case ContentModerationProtocolGemini:
		collector.collectLastGeminiContent(root.Get("contents"), &parts, &images)
		collector.collectGeminiInteractionInput(root.Get("input"), &parts, &images)
		collector.addModerationText(&parts, root.Get("prompt").String())
	case ContentModerationProtocolOpenAIImages:
		collector.addModerationText(&parts, root.Get("prompt").String())
		collector.collectContentValue(root.Get("images"), &parts, &images)
	case ContentModerationProtocolTypeSafeSystemOne:
		// System One carries no client-harness reminder blocks, so a literal
		// <system-reminder> is ordinary user text and must never be skipped.
		moderationTextCollector{keywordParts: collector.keywordParts}.collectSystemOneRoot(root, &parts)
	default:
		collector.collectLastResponsesInput(root.Get("input"), &parts, &images)
		collector.collectLastRoleMessage(root.Get("messages"), "user", &parts, &images)
		collector.collectLastGeminiContent(root.Get("contents"), &parts, &images)
	}
	out := ContentModerationInput{
		Text:   strings.Join(parts, "\n"),
		Images: normalizeModerationImages(images),
	}
	if collector.filterReminders {
		out.Normalize()
	} else {
		out.Text = normalizeContentModerationText(out.Text)
	}
	// gjson strings may alias the request. Even a single short text/image must
	// not retain the complete history after an asynchronous task is enqueued.
	out.Text = strings.Clone(out.Text)
	return out
}

// collectSystemOneInput moderates every client-controlled text of a System One
// request: question IDs, every question field except the validated type,
// unknown top-level extension fields, and the evaluated state. Object keys are
// sent to Jev as part of the JSON, so they are moderated like values.
func (collector moderationTextCollector) collectSystemOneInput(body []byte, parts *[]string) {
	collector.collectSystemOneRoot(parseRawJSONView(body), parts)
}

func (collector moderationTextCollector) collectSystemOneRoot(root gjson.Result, parts *[]string) {
	questions := root.Get("questions")
	if !questions.IsObject() {
		collector.collectSystemOneText(questions, parts)
	}
	questions.ForEach(func(id, question gjson.Result) bool {
		collector.addModerationText(parts, id.String())
		if !question.IsObject() {
			collector.collectSystemOneText(question, parts)
			return true
		}
		question.ForEach(func(field, value gjson.Result) bool {
			switch field.String() {
			case "type":
				return true
			case "instructions", "criteria":
			default:
				collector.addModerationText(parts, field.String())
			}
			collector.collectSystemOneText(value, parts)
			return true
		})
		return true
	})
	root.ForEach(func(field, value gjson.Result) bool {
		switch field.String() {
		case "model", "stream", "state", "questions":
			return true
		}
		collector.addModerationText(parts, field.String())
		collector.collectSystemOneText(value, parts)
		return true
	})
	collector.collectSystemOneText(root.Get("state"), parts)
}

func (collector moderationTextCollector) collectSystemOneText(value gjson.Result, parts *[]string) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		collector.addModerationText(parts, value.String())
	case value.IsArray():
		value.ForEach(func(_, child gjson.Result) bool {
			collector.collectSystemOneText(child, parts)
			return true
		})
	case value.IsObject():
		value.ForEach(func(key, child gjson.Result) bool {
			collector.addModerationText(parts, key.String())
			collector.collectSystemOneText(child, parts)
			return true
		})
	}
}

func (collector moderationTextCollector) collectLastRoleMessage(messages gjson.Result, role string, parts *[]string, images *[]string) {
	if !messages.IsArray() {
		return
	}
	last := lastModerationArrayItem(messages)
	if !last.Exists() {
		return
	}
	if strings.ToLower(strings.TrimSpace(last.Get("role").String())) != role {
		return
	}
	var candidate []string
	var candidateImages []string
	collector.collectContentValue(last.Get("content"), &candidate, &candidateImages)
	if !hasModerationText(candidate) && len(candidateImages) == 0 {
		return
	}
	*parts = append(*parts, candidate...)
	*images = append(*images, candidateImages...)
}

func (collector moderationTextCollector) collectLastAnthropicUserMessage(messages gjson.Result, parts *[]string, images *[]string) {
	if !messages.IsArray() {
		return
	}
	// Anthropic requests may append a system message after the user turn. It
	// does not represent a new model/tool turn, so retain the latest user
	// content while continuing to reject assistant/tool-ended loops.
	var last gjson.Result
	messages.ForEach(func(_, item gjson.Result) bool {
		if strings.ToLower(strings.TrimSpace(item.Get("role").String())) != "system" {
			last = item
		}
		return true
	})
	if strings.ToLower(strings.TrimSpace(last.Get("role").String())) != "user" {
		return
	}
	var candidate []string
	var candidateImages []string
	collector.collectAnthropicUserContentValue(last.Get("content"), &candidate, &candidateImages)
	if !hasModerationText(candidate) && len(candidateImages) == 0 {
		return
	}
	*parts = append(*parts, candidate...)
	*images = append(*images, candidateImages...)
}

func (collector moderationTextCollector) collectAnthropicUserContentValue(value gjson.Result, parts *[]string, images *[]string) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		if collector.keywordParts != nil || !collector.filterReminders || !isAnthropicSystemReminderText(value.String()) {
			collector.addModerationText(parts, value.String())
		}
	case value.IsArray():
		value.ForEach(func(_, item gjson.Result) bool {
			collector.collectAnthropicUserContentValue(item, parts, images)
			return true
		})
	case value.IsObject():
		fields := moderationObjectFields(value)
		typ := strings.ToLower(strings.TrimSpace(fields["type"].String()))
		switch typ {
		case "", "text", "input_text", "message":
			if text := fields["text"]; text.Exists() && (collector.keywordParts != nil || !collector.filterReminders || !isAnthropicSystemReminderText(text.String())) {
				collector.addModerationText(parts, text.String())
			}
			if content := fields["content"]; content.Exists() {
				collector.collectAnthropicUserContentValue(content, parts, images)
			}
		case "image_url", "input_image", "image":
			collector.collectContentObject(fields, parts, images)
		}
	}
}

func isAnthropicSystemReminderText(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), "<system-reminder>")
}

func (collector moderationTextCollector) collectLastResponsesInput(input gjson.Result, parts *[]string, images *[]string) {
	switch {
	case !input.Exists():
		return
	case input.Type == gjson.String:
		collector.addModerationText(parts, input.String())
	case input.IsArray():
		last, ok := lastResponsesTurnItem(input)
		if !ok {
			return
		}
		collector.collectResponsesUserItem(last, parts, images)
	case input.IsObject():
		collector.collectResponsesUserItem(input, parts, images)
	}
}

// lastResponsesTurnItem returns the last input item that belongs to the
// conversation turn. Codex appends a configuration_update item after the user
// message, and clients may append system/developer messages; neither starts a
// new model/tool turn, so they must not hide the latest user input. Requests
// that end with assistant output or tool items are still returned as-is.
func lastResponsesTurnItem(input gjson.Result) (gjson.Result, bool) {
	var last gjson.Result
	var found bool
	input.ForEach(func(_, item gjson.Result) bool {
		if isResponsesNonTurnItem(item) {
			return true
		}
		last = item
		found = true
		return true
	})
	return last, found
}

func isResponsesNonTurnItem(item gjson.Result) bool {
	if strings.ToLower(strings.TrimSpace(item.Get("type").String())) == "configuration_update" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(item.Get("role").String())) {
	case "system", "developer":
		return true
	}
	return false
}

func lastModerationArrayItem(array gjson.Result) (last gjson.Result) {
	array.ForEach(func(_, value gjson.Result) bool {
		last = value
		return true
	})
	return last
}

func (collector moderationTextCollector) collectResponsesUserItem(item gjson.Result, parts *[]string, images *[]string) {
	fields := moderationObjectFields(item)
	role := strings.ToLower(strings.TrimSpace(fields["role"].String()))
	if role != "" && role != "user" {
		return
	}
	// The old predicate collected all content to test emptiness, then collected
	// it a second time. Keep the identical sequence once, including the legacy
	// content duplication for an item that also carries a top-level text field.
	var candidate, candidateImages []string
	collector.collectContentValue(fields["content"], &candidate, &candidateImages)
	if fields["type"].String() == "input_text" || fields["text"].Exists() {
		collector.collectContentObject(fields, &candidate, &candidateImages)
	}
	if !hasModerationText(candidate) && len(candidateImages) == 0 {
		return
	}
	*parts = append(*parts, candidate...)
	*images = append(*images, candidateImages...)
}

func (collector moderationTextCollector) isResponsesUserTextItem(item gjson.Result) bool {
	role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
	if role == "user" {
		return collector.responseItemHasModerationText(item)
	}
	if role != "" {
		return false
	}
	return collector.responseItemHasModerationText(item)
}

func (collector moderationTextCollector) responseItemHasModerationText(item gjson.Result) bool {
	var parts []string
	var images []string
	collector.collectContentValue(item.Get("content"), &parts, &images)
	if item.Get("type").String() == "input_text" || item.Get("text").Exists() {
		collector.collectContentValue(item, &parts, &images)
	}
	return normalizeContentModerationText(strings.Join(parts, "\n")) != "" || len(images) > 0
}

func (collector moderationTextCollector) collectLastGeminiContent(contents gjson.Result, parts *[]string, images *[]string) {
	if !contents.IsArray() {
		return
	}
	last := lastModerationArrayItem(contents)
	if !last.Exists() {
		return
	}
	role := strings.ToLower(strings.TrimSpace(last.Get("role").String()))
	if role != "" && role != "user" {
		return
	}
	var candidate []string
	var candidateImages []string
	if arr := last.Get("parts"); arr.IsArray() {
		arr.ForEach(func(_, part gjson.Result) bool {
			collector.addModerationText(&candidate, part.Get("text").String())
			if !collector.skipImages {
				addGeminiModerationImage(&candidateImages, part)
			}
			return true
		})
	}
	if !hasModerationText(candidate) && len(candidateImages) == 0 {
		return
	}
	*parts = append(*parts, candidate...)
	*images = append(*images, candidateImages...)
}

func (collector moderationTextCollector) collectGeminiInteractionInput(input gjson.Result, parts *[]string, images *[]string) {
	switch {
	case !input.Exists():
		return
	case input.Type == gjson.String:
		collector.addModerationText(parts, input.String())
	case input.IsObject():
		role := strings.ToLower(strings.TrimSpace(input.Get("role").String()))
		if role != "" && role != "user" {
			return
		}
		if input.Get("parts").IsArray() {
			collector.collectGeminiInteractionParts(input.Get("parts"), parts, images)
			return
		}
		collector.collectContentValue(input, parts, images)
	case input.IsArray():
		hasRoleTurn := false
		input.ForEach(func(_, item gjson.Result) bool {
			if item.IsObject() && strings.TrimSpace(item.Get("role").String()) != "" {
				hasRoleTurn = true
				return false
			}
			return true
		})
		if hasRoleTurn {
			last := lastModerationArrayItem(input)
			role := strings.ToLower(strings.TrimSpace(last.Get("role").String()))
			if role != "" && role != "user" {
				return
			}
			if last.Get("parts").IsArray() {
				collector.collectGeminiInteractionParts(last.Get("parts"), parts, images)
				return
			}
			collector.collectContentValue(last.Get("content"), parts, images)
			if last.Get("text").Exists() {
				collector.addModerationText(parts, last.Get("text").String())
			}
			return
		}
		input.ForEach(func(_, item gjson.Result) bool {
			if item.IsObject() && (item.Get("inline_data").IsObject() || item.Get("inlineData").IsObject() || item.Get("file_data").IsObject() || item.Get("fileData").IsObject()) {
				collector.addModerationText(parts, item.Get("text").String())
				if !collector.skipImages {
					addGeminiModerationImage(images, item)
				}
				return true
			}
			collector.collectContentValue(item, parts, images)
			return true
		})
	}
}

func (collector moderationTextCollector) collectGeminiInteractionParts(arr gjson.Result, parts *[]string, images *[]string) {
	arr.ForEach(func(_, part gjson.Result) bool {
		collector.addModerationText(parts, part.Get("text").String())
		if !collector.skipImages {
			addGeminiModerationImage(images, part)
		}
		return true
	})
}

func (collector moderationTextCollector) collectContentValue(value gjson.Result, parts *[]string, images *[]string) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		collector.addModerationText(parts, value.String())
	case value.IsArray():
		value.ForEach(func(_, item gjson.Result) bool {
			collector.collectContentValue(item, parts, images)
			return true
		})
	case value.IsObject():
		collector.collectContentObject(moderationObjectFields(value), parts, images)
	}
}

// Get() rescans the object for each absent property, repeatedly walking a large
// inline image. Project the relevant fields in one pass. First duplicate wins,
// matching the previous GJSON lookups (including explicit null).
func moderationObjectFields(object gjson.Result) map[string]gjson.Result {
	if !object.IsObject() {
		return nil
	}
	fields := make(map[string]gjson.Result)
	object.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "type", "role", "text", "content", "image_url", "url", "uri", "source",
			"media_type", "mediaType", "mime_type", "mimeType", "data", "base64",
			"inline_data", "inlineData", "file_data", "fileData", "file_uri", "fileUri":
			if _, present := fields[key.Str]; !present {
				fields[key.Str] = value
			} else {
				switch key.Str {
				case "source", "image_url", "file_data", "fileData":
					// A GJSON nested path can continue at a later duplicate parent
					// when the first parent lacks its child. Keep that rare fallback.
					fields["$duplicate:"+key.Str] = object
				}
			}
		}
		return true
	})
	return fields
}

func (collector moderationTextCollector) collectContentObject(fields map[string]gjson.Result, parts *[]string, images *[]string) {
	typ := strings.ToLower(strings.TrimSpace(fields["type"].String()))
	if !collector.skipImages {
		imageURL := fields["image_url"]
		imageURLChild := imageURL.Get("url").String()
		if duplicate := fields["$duplicate:image_url"]; duplicate.Exists() {
			imageURLChild = duplicate.Get("image_url.url").String()
		}
		addModerationImage(images, imageURLChild)
		addModerationImage(images, imageURL.String())
		addModerationImage(images, fields["url"].String())
		addModerationImage(images, fields["uri"].String())
		addModerationImage(images, fields["file_uri"].String())
		addModerationImage(images, fields["fileUri"].String())
		source := moderationObjectFields(fields["source"])
		sourceURL := source["url"].String()
		sourceData, data := source["data"].String(), fields["data"].String()
		sourceMediaType, sourceMediaTypeCamel := source["media_type"].String(), source["mediaType"].String()
		if duplicate := fields["$duplicate:source"]; duplicate.Exists() {
			sourceURL = duplicate.Get("source.url").String()
			sourceData = duplicate.Get("source.data").String()
			sourceMediaType = duplicate.Get("source.media_type").String()
			sourceMediaTypeCamel = duplicate.Get("source.mediaType").String()
		}
		addModerationImage(images, sourceURL)
		addModerationImageData(images, sourceMediaType, sourceData)
		addModerationImageData(images, sourceMediaTypeCamel, sourceData)
		addModerationImageData(images, fields["media_type"].String(), data)
		addModerationImageData(images, fields["mime_type"].String(), data)
		addModerationImageData(images, fields["mimeType"].String(), data)
		addModerationImage(images, sourceData)
		addModerationImage(images, data)
		addModerationImage(images, fields["base64"].String())
	}
	switch typ {
	case "", "text", "input_text", "message":
		if text := fields["text"]; text.Exists() {
			collector.addModerationText(parts, text.String())
		}
		if content := fields["content"]; content.Exists() {
			collector.collectContentValue(content, parts, images)
		}
	}
}

func addGeminiModerationImage(images *[]string, part gjson.Result) {
	fields := moderationObjectFields(part)
	if inlineData := fields["inline_data"]; inlineData.IsObject() {
		dataFields := moderationObjectFields(inlineData)
		mimeType := strings.TrimSpace(dataFields["mime_type"].String())
		data := strings.TrimSpace(dataFields["data"].String())
		if mimeType != "" && data != "" {
			addModerationImageData(images, mimeType, data)
		}
	}
	if inlineData := fields["inlineData"]; inlineData.IsObject() {
		dataFields := moderationObjectFields(inlineData)
		mimeType := strings.TrimSpace(dataFields["mimeType"].String())
		data := strings.TrimSpace(dataFields["data"].String())
		if mimeType != "" && data != "" {
			addModerationImageData(images, mimeType, data)
		}
	}
	fileURI, fileURICamel := fields["file_data"].Get("file_uri").String(), fields["fileData"].Get("fileUri").String()
	if duplicate := fields["$duplicate:file_data"]; duplicate.Exists() {
		fileURI = duplicate.Get("file_data.file_uri").String()
	}
	if duplicate := fields["$duplicate:fileData"]; duplicate.Exists() {
		fileURICamel = duplicate.Get("fileData.fileUri").String()
	}
	addModerationImage(images, fileURI)
	addModerationImage(images, fileURICamel)
}

func addModerationImageData(images *[]string, mimeType string, data string) {
	mimeType = strings.TrimSpace(mimeType)
	data = strings.TrimSpace(data)
	if mimeType == "" || data == "" {
		return
	}
	// Concatenation creates exactly one owned result; do not clone it again.
	*images = append(*images, "data:"+mimeType+";base64,"+data)
}

func addModerationImage(images *[]string, image string) {
	image = strings.TrimSpace(image)
	if image == "" {
		return
	}
	if strings.HasPrefix(image, "data:") || strings.HasPrefix(image, "http://") || strings.HasPrefix(image, "https://") {
		*images = append(*images, strings.Clone(image))
	}
}

func normalizeModerationImages(images []string) []string {
	out := make([]string, 0, len(images))
	seen := make(map[string]struct{}, len(images))
	for _, image := range images {
		image = strings.TrimSpace(image)
		if image == "" {
			continue
		}
		if _, ok := seen[image]; ok {
			continue
		}
		seen[image] = struct{}{}
		out = append(out, image)
	}
	return out
}

func limitContentModerationImages(images []string) []string {
	if len(images) <= maxContentModerationInputImages {
		return images
	}
	idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(images))))
	if err != nil {
		return images[:maxContentModerationInputImages]
	}
	return []string{images[int(idx.Int64())]}
}

func (collector moderationTextCollector) addModerationText(parts *[]string, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if collector.keywordParts != nil {
		*collector.keywordParts = append(*collector.keywordParts, text)
	}
	if collector.filterReminders && strings.Contains(text, "<system-reminder>") {
		return
	}
	*parts = append(*parts, text)
}

func normalizeContentModerationText(text string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
}

func hasModerationText(parts []string) bool {
	for _, part := range parts {
		if strings.TrimSpace(part) != "" {
			return true
		}
	}
	return false
}

// InferContentModerationProtocol maps an inbound gateway endpoint (and optional
// request body fallback) to the corresponding content moderation protocol.
func InferContentModerationProtocol(inboundEndpoint string, body []byte) string {
	ep := strings.ToLower(strings.TrimSpace(inboundEndpoint))
	switch {
	case strings.Contains(ep, "/messages"):
		return ContentModerationProtocolAnthropicMessages
	case strings.Contains(ep, "/chat/completions"):
		return ContentModerationProtocolOpenAIChat
	case strings.Contains(ep, "/images"):
		return ContentModerationProtocolOpenAIImages
	case strings.Contains(ep, "/responses"):
		return ContentModerationProtocolOpenAIResponses
	case strings.Contains(ep, ":generatecontent"), strings.Contains(ep, ":streamgeneratecontent"):
		return ContentModerationProtocolGemini
	}
	root := openAIRequestPayloadView(body)
	if root.Exists() && root.IsObject() {
		if root.Get("input").Exists() {
			return ContentModerationProtocolOpenAIResponses
		}
		if root.Get("messages").Exists() {
			if root.Get("system").Exists() || root.Get("metadata.user_id").Exists() {
				return ContentModerationProtocolAnthropicMessages
			}
			return ContentModerationProtocolOpenAIChat
		}
		if root.Get("contents").Exists() {
			return ContentModerationProtocolGemini
		}
		if root.Get("prompt").Exists() {
			return ContentModerationProtocolOpenAIImages
		}
	}
	return ContentModerationProtocolOpenAIResponses
}

// ExtractPostModerationAuditText extracts human-readable audit evidence from a
// request body AFTER an upstream safety/cyber/safeguard hit.
//
// Unlike pre-request ExtractContentModerationText (which intentionally inspects
// only the final item when it is a direct user message to avoid re-moderating
// every tool-loop turn), post-upstream audit walks backwards to recover the
// latest user prompt even when the blocked turn ended on a tool output, and
// attaches a concise trailing [Tool Output] excerpt when present. It also
// unwraps Responses WebSocket response.create envelopes.
func ExtractPostModerationAuditText(protocol string, body []byte) string {
	if len(body) == 0 {
		return ""
	}
	root := openAIRequestPayloadView(body)
	if !root.Exists() || !root.IsObject() {
		return ""
	}
	if strings.TrimSpace(protocol) == "" {
		protocol = InferContentModerationProtocol("", body)
	}

	var latestUserText string
	var trailingToolText string

	switch protocol {
	case ContentModerationProtocolAnthropicMessages:
		latestUserText, trailingToolText = extractPostAuditAnthropicMessages(root.Get("messages"))
	case ContentModerationProtocolOpenAIChat:
		latestUserText, trailingToolText = extractPostAuditOpenAIChat(root.Get("messages"))
	case ContentModerationProtocolOpenAIResponses:
		latestUserText, trailingToolText = extractPostAuditOpenAIResponses(root.Get("input"))
		if latestUserText == "" && trailingToolText == "" && root.Get("messages").Exists() {
			latestUserText, trailingToolText = extractPostAuditOpenAIChat(root.Get("messages"))
		}
	case ContentModerationProtocolOpenAIImages:
		latestUserText = cleanPostAuditMultilineText(root.Get("prompt").String())
	case ContentModerationProtocolGemini:
		latestUserText = extractPostAuditGemini(root.Get("contents"))
	default:
		latestUserText, trailingToolText = extractPostAuditOpenAIResponses(root.Get("input"))
		if latestUserText == "" && trailingToolText == "" {
			latestUserText, trailingToolText = extractPostAuditOpenAIChat(root.Get("messages"))
		}
		if latestUserText == "" && trailingToolText == "" {
			latestUserText = extractPostAuditGemini(root.Get("contents"))
		}
	}

	latestUserText = cleanPostAuditMultilineText(latestUserText)
	trailingToolText = cleanPostAuditMultilineText(trailingToolText)

	switch {
	case latestUserText != "" && trailingToolText != "":
		const userBudget = 2600
		const toolBudget = 1200
		return trimRunes(latestUserText, userBudget) + "\n\n[Tool Output]\n" + trimRunes(trailingToolText, toolBudget)
	case latestUserText != "":
		return latestUserText
	case trailingToolText != "":
		return "[Tool Output]\n" + trailingToolText
	default:
		return ""
	}
}

func extractPostAuditAnthropicMessages(messages gjson.Result) (string, string) {
	if !messages.IsArray() {
		return "", ""
	}
	arr := messages.Array()
	var latestUser, trailingTool string
	for i := len(arr) - 1; i >= 0; i-- {
		msg := arr[i]
		role := strings.ToLower(strings.TrimSpace(msg.Get("role").String()))
		if role != "user" {
			continue
		}
		content := msg.Get("content")
		var userParts []string
		var rawUserParts []string
		var toolParts []string
		collectPostAuditAnthropicContent(content, &userParts, &rawUserParts, &toolParts)

		if trailingTool == "" && latestUser == "" && len(toolParts) > 0 {
			trailingTool = strings.Join(toolParts, "\n")
		}
		userText := cleanPostAuditMultilineText(strings.Join(userParts, "\n"))
		if userText == "" && len(toolParts) == 0 {
			userText = cleanPostAuditMultilineText(strings.Join(rawUserParts, "\n"))
		}
		if userText != "" {
			latestUser = userText
			break
		}
	}
	return latestUser, trailingTool
}

func collectPostAuditAnthropicContent(value gjson.Result, userParts, rawUserParts, toolParts *[]string) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		raw := strings.TrimSpace(value.String())
		if raw == "" {
			return
		}
		*rawUserParts = append(*rawUserParts, raw)
		if !isAnthropicSystemReminderText(raw) && !strings.Contains(raw, "<system-reminder>") {
			*userParts = append(*userParts, raw)
		}
	case value.IsArray():
		value.ForEach(func(_, item gjson.Result) bool {
			collectPostAuditAnthropicContent(item, userParts, rawUserParts, toolParts)
			return true
		})
	case value.IsObject():
		typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
		switch typ {
		case "tool_result":
			collectPostAuditFlexibleText(value.Get("content"), toolParts, false)
		case "", "text", "input_text", "message":
			if value.Get("text").Exists() {
				raw := strings.TrimSpace(value.Get("text").String())
				if raw != "" {
					*rawUserParts = append(*rawUserParts, raw)
					if !isAnthropicSystemReminderText(raw) && !strings.Contains(raw, "<system-reminder>") {
						*userParts = append(*userParts, raw)
					}
				}
			}
			if value.Get("content").Exists() {
				collectPostAuditAnthropicContent(value.Get("content"), userParts, rawUserParts, toolParts)
			}
		}
	}
}

func extractPostAuditOpenAIChat(messages gjson.Result) (string, string) {
	if !messages.IsArray() {
		return "", ""
	}
	arr := messages.Array()
	var latestUser, trailingTool string
	for i := len(arr) - 1; i >= 0; i-- {
		msg := arr[i]
		role := strings.ToLower(strings.TrimSpace(msg.Get("role").String()))
		switch role {
		case "tool", "function":
			if trailingTool == "" && latestUser == "" {
				var toolParts []string
				collectPostAuditFlexibleText(msg.Get("content"), &toolParts, false)
				trailingTool = cleanPostAuditMultilineText(strings.Join(toolParts, "\n"))
			}
		case "user":
			var filteredParts, rawParts []string
			collectPostAuditFlexibleText(msg.Get("content"), &filteredParts, true)
			userText := cleanPostAuditMultilineText(strings.Join(filteredParts, "\n"))
			if userText == "" {
				collectPostAuditFlexibleText(msg.Get("content"), &rawParts, false)
				userText = cleanPostAuditMultilineText(strings.Join(rawParts, "\n"))
			}
			if userText != "" {
				latestUser = userText
				return latestUser, trailingTool
			}
		}
	}
	return latestUser, trailingTool
}

func extractPostAuditOpenAIResponses(input gjson.Result) (string, string) {
	switch {
	case !input.Exists():
		return "", ""
	case input.Type == gjson.String:
		return cleanPostAuditMultilineText(input.String()), ""
	case input.IsObject():
		return extractPostAuditSingleResponsesItem(input)
	case input.IsArray():
		arr := input.Array()
		var latestUser, trailingTool string
		for i := len(arr) - 1; i >= 0; i-- {
			userText, toolText := extractPostAuditSingleResponsesItem(arr[i])
			if trailingTool == "" && latestUser == "" && toolText != "" {
				trailingTool = toolText
			}
			if userText != "" {
				latestUser = userText
				break
			}
		}
		return latestUser, trailingTool
	default:
		return "", ""
	}
}

func extractPostAuditSingleResponsesItem(item gjson.Result) (string, string) {
	if item.Type == gjson.String {
		return cleanPostAuditMultilineText(item.String()), ""
	}
	if !item.IsObject() {
		return "", ""
	}
	typ := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
	role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))

	switch typ {
	case "function_call_output", "custom_tool_call_output", "computer_call_output":
		var toolParts []string
		collectPostAuditFlexibleText(item.Get("output"), &toolParts, false)
		return "", cleanPostAuditMultilineText(strings.Join(toolParts, "\n"))
	case "function_call", "tool_call", "custom_tool_call", "computer_call", "reasoning", "output_text", "item_reference":
		return "", ""
	}
	if role == "tool" || role == "function" {
		var toolParts []string
		collectPostAuditFlexibleText(item.Get("content"), &toolParts, false)
		if len(toolParts) == 0 {
			collectPostAuditFlexibleText(item.Get("output"), &toolParts, false)
		}
		return "", cleanPostAuditMultilineText(strings.Join(toolParts, "\n"))
	}
	if role != "" && role != "user" {
		return "", ""
	}

	var filteredParts, rawParts []string
	collectPostAuditFlexibleText(item.Get("content"), &filteredParts, true)
	if typ == "input_text" || item.Get("text").Exists() {
		collectPostAuditFlexibleText(item.Get("text"), &filteredParts, true)
	}
	userText := cleanPostAuditMultilineText(strings.Join(filteredParts, "\n"))
	if userText == "" {
		collectPostAuditFlexibleText(item.Get("content"), &rawParts, false)
		if typ == "input_text" || item.Get("text").Exists() {
			collectPostAuditFlexibleText(item.Get("text"), &rawParts, false)
		}
		userText = cleanPostAuditMultilineText(strings.Join(rawParts, "\n"))
	}
	return userText, ""
}

func extractPostAuditGemini(contents gjson.Result) string {
	if !contents.IsArray() {
		return ""
	}
	arr := contents.Array()
	for i := len(arr) - 1; i >= 0; i-- {
		item := arr[i]
		role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
		if role != "" && role != "user" {
			continue
		}
		var parts []string
		if p := item.Get("parts"); p.IsArray() {
			p.ForEach(func(_, part gjson.Result) bool {
				if t := strings.TrimSpace(part.Get("text").String()); t != "" {
					parts = append(parts, t)
				}
				return true
			})
		}
		if text := cleanPostAuditMultilineText(strings.Join(parts, "\n")); text != "" {
			return text
		}
	}
	return ""
}

func collectPostAuditFlexibleText(value gjson.Result, parts *[]string, filterReminders bool) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		raw := strings.TrimSpace(value.String())
		if raw == "" {
			return
		}
		if filterReminders && strings.Contains(raw, "<system-reminder>") {
			return
		}
		*parts = append(*parts, raw)
	case value.IsArray():
		value.ForEach(func(_, item gjson.Result) bool {
			collectPostAuditFlexibleText(item, parts, filterReminders)
			return true
		})
	case value.IsObject():
		typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
		switch typ {
		case "image_url", "input_image", "image":
			return
		case "tool_result":
			collectPostAuditFlexibleText(value.Get("content"), parts, filterReminders)
		default:
			if value.Get("text").Exists() {
				collectPostAuditFlexibleText(value.Get("text"), parts, filterReminders)
			}
			if value.Get("content").Exists() {
				collectPostAuditFlexibleText(value.Get("content"), parts, filterReminders)
			}
			if value.Get("output").Exists() {
				collectPostAuditFlexibleText(value.Get("output"), parts, filterReminders)
			}
		}
	}
}

func cleanPostAuditMultilineText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	emptyRun := 0
	for _, line := range lines {
		trimmedRight := strings.TrimRight(line, " \t")
		if strings.TrimSpace(trimmedRight) == "" {
			emptyRun++
			if emptyRun <= 1 && len(out) > 0 {
				out = append(out, "")
			}
			continue
		}
		emptyRun = 0
		out = append(out, trimmedRight)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
