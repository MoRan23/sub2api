package service

import (
	"net/http"
	"sort"
	"strings"
)

const (
	openAICodexExcludeHeader                      = "x-codex-exclude"
	openAICodexExcludeStreamFieldsHeader          = "x-codex-exclude-stream-fields"
	openAICodexExcludeCanonicalHeader             = "X-Codex-Exclude"
	openAICodexExcludeStreamFieldsCanonicalHeader = "X-Codex-Exclude-Stream-Fields"
)

// These response-shape defaults are independent of identity normalization.
// Explicit client values, including an empty value, preserve host policies such
// as retaining usage attribution. API-key providers only receive explicit values.
func applyOpenAICodexResponseExclusionDefaults(headers http.Header, account *Account) {
	if !account.UsesOpenAICodexProtocol() {
		return
	}
	for _, field := range [...]struct{ name, value string }{
		{openAICodexExcludeCanonicalHeader, "tools,usage.attribution"},
		{openAICodexExcludeStreamFieldsCanonicalHeader, "delta.sequence_number,reasoning.added.encrypted_content"},
	} {
		if _, present := headers[field.name]; present {
			continue
		}
		present := false
		for name := range headers {
			if strings.EqualFold(name, field.name) {
				present = true
				break
			}
		}
		if !present {
			headers.Set(field.name, field.value)
		}
	}
}

type openAIWSResponseExclusionKey struct {
	present bool
	values  string
}

// Handshake options cannot change on an existing socket. Include presence so
// an explicitly empty policy never reuses a socket with provider defaults.
func openAIWSResponseExclusionCompatibility(headers http.Header, field string) openAIWSResponseExclusionKey {
	canonicalField := field
	switch field {
	case openAICodexExcludeHeader:
		canonicalField = openAICodexExcludeCanonicalHeader
	case openAICodexExcludeStreamFieldsHeader:
		canonicalField = openAICodexExcludeStreamFieldsCanonicalHeader
	}
	if entries, present := headers[canonicalField]; present && len(entries) <= 1 {
		return openAIWSResponseExclusionKey{present: true, values: strings.Join(entries, "\x00")}
	}
	var key openAIWSResponseExclusionKey
	var values []string
	for name, entries := range headers {
		if !strings.EqualFold(name, field) {
			continue
		}
		key.present = true
		values = append(values, entries...)
	}
	sort.Strings(values)
	key.values = strings.Join(values, "\x00")
	return key
}
