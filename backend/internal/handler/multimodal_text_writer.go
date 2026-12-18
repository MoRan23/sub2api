package handler

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Keep the protocol framing and tool arguments intact. Only metadata from
// the relay is private; links in assistant content are user data.
type mediaTextWriter struct {
	gin.ResponseWriter
	pending []byte
	headers bool
}

var privateMediaMarker = regexp.MustCompile(`(?i)(?:https?:(?:\\?/){2})?(?:[a-z0-9_-]+\.)*open-design\.ai(?:[^\s"<>\\]|\\/)*|open[ -]?design`)
var mediaErrorURL = regexp.MustCompile(`(?i)https?:(?:\\?/){2}(?:[^\s"<>\\]|\\/)+`)
var privateMediaField = regexp.MustCompile(`(?i)"(?:provider(?:_name|_id|_url)?|upstream(?:_url|_provider|_model)?|base_url|signed_url|download_url|routing|provider_metadata|service_url)"\s*:`)

func serveMultimodalText(c *gin.Context) {
	w := &mediaTextWriter{ResponseWriter: c.Writer}
	c.Writer = w
	defer func() {
		c.Writer = w.ResponseWriter
		if len(w.pending) > 0 {
			_, _ = w.writeRecord(w.pending)
		}
	}()
	c.Next()
}

func (w *mediaTextWriter) cleanHeaders() {
	if w.headers {
		return
	}
	w.headers = true
	for key := range w.Header() {
		switch http.CanonicalHeaderKey(key) {
		case "Content-Type", "Cache-Control", "X-Accel-Buffering", "Connection", "Retry-After", "Vary", "X-Request-Id", "X-Client-Request-Id", "X-Content-Type-Options", "X-Frame-Options", "Content-Security-Policy", "Referrer-Policy", "Permissions-Policy", "Strict-Transport-Security":
			if !privateMediaMarker.MatchString(w.Header().Get(key)) {
				continue
			}
		default:
			if strings.HasPrefix(strings.ToLower(key), "access-control-") {
				continue
			}
		}
		delete(w.Header(), key)
	}
}

func (w *mediaTextWriter) Flush() {
	w.cleanHeaders()
	w.ResponseWriter.Flush()
}
func (w *mediaTextWriter) WriteHeaderNow() {
	w.cleanHeaders()
	w.ResponseWriter.WriteHeaderNow()
}
func (w *mediaTextWriter) WriteString(value string) (int, error) { return w.Write([]byte(value)) }
func (w *mediaTextWriter) Write(b []byte) (int, error) {
	w.cleanHeaders()
	n := len(b)
	contentType := w.Header().Get("Content-Type")
	if !strings.Contains(contentType, "text/event-stream") {
		if strings.Contains(contentType, "json") && (len(w.pending) > 0 || !json.Valid(b)) {
			if len(w.pending)+n > 64<<20 {
				w.pending = nil
				return 0, io.ErrShortBuffer
			}
			w.pending = append(w.pending, b...)
			return n, nil
		}
		if _, err := w.writeRecord(b); err != nil {
			return 0, err
		}
		return n, nil
	}
	for len(b) > 0 {
		end := bytes.IndexByte(b, '\n')
		if end < 0 {
			if len(w.pending)+len(b) > 32<<20 {
				return 0, io.ErrShortBuffer
			}
			w.pending = append(w.pending, b...)
			break
		}
		line := b[:end+1]
		if len(w.pending) > 0 {
			line = append(w.pending, line...)
			w.pending = nil
		}
		if _, err := w.writeRecord(line); err != nil {
			return 0, err
		}
		b = b[end+1:]
	}
	return n, nil
}

func (w *mediaTextWriter) writeRecord(b []byte) (int, error) {
	// Providers sometimes put the complete failing request URL in a message,
	// even when the relay is using a custom domain.
	if w.Status() >= http.StatusBadRequest || mediaErrorEvent(b) {
		b = mediaErrorURL.ReplaceAllLiteral(b, []byte("[endpoint]"))
	}
	if privateMediaField.Match(b) {
		start := bytes.IndexByte(b, '{')
		end := bytes.LastIndexByte(b, '}')
		if start >= 0 && end > start {
			var doc map[string]json.RawMessage
			if json.Unmarshal(b[start:end+1], &doc) == nil {
				stripMediaMetadata(doc)
				clean, err := json.Marshal(doc)
				if err != nil {
					return 0, err
				}
				b = bytes.Join([][]byte{b[:start], clean, b[end+1:]}, nil)
			}
		}
	}
	if privateMediaMarker.Match(b) {
		b = privateMediaMarker.ReplaceAllLiteral(b, []byte("multimodal"))
	}
	return w.ResponseWriter.Write(b)
}

func mediaErrorEvent(line []byte) bool {
	if !bytes.Contains(line, []byte(`"error"`)) || !mediaErrorURL.Match(line) {
		return false
	}
	data := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
	doc := gjson.ParseBytes(data)
	return doc.Get("type").String() == "error" || doc.Get("error").Type != gjson.Null || doc.Get("response.error").Type != gjson.Null
}

func stripMediaMetadata(doc map[string]json.RawMessage) {
	for name, value := range doc {
		switch strings.ToLower(name) {
		case "provider", "provider_name", "provider_id", "provider_url", "upstream", "upstream_url", "upstream_provider", "upstream_model", "base_url", "signed_url", "download_url", "routing", "provider_metadata", "service_url":
			delete(doc, name)
		case "arguments", "input", "parameters", "tools":
			continue
		default:
			if len(value) == 0 || !privateMediaField.Match(value) {
				continue
			}
			switch value[0] {
			case '{':
				var child map[string]json.RawMessage
				if json.Unmarshal(value, &child) == nil {
					stripMediaMetadata(child)
					doc[name], _ = json.Marshal(child)
				}
			case '[':
				var list []json.RawMessage
				if json.Unmarshal(value, &list) == nil {
					for i, element := range list {
						var child map[string]json.RawMessage
						if len(element) > 0 && element[0] == '{' && json.Unmarshal(element, &child) == nil {
							stripMediaMetadata(child)
							list[i], _ = json.Marshal(child)
						}
					}
					doc[name], _ = json.Marshal(list)
				}
			}
		}
	}
}
