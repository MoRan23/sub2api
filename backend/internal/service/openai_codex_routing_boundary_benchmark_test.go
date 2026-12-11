package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
)

// This file uses only pre-existing gateway APIs so it can be copied unchanged
// into the baseline checkout for alternating before/after boundary measurements.
func BenchmarkCodexResponsesRoutingSendBoundary(b *testing.B) {
	for _, size := range []int{64 << 10, 1 << 20, 8 << 20} {
		input := `"input":[{"type":"message","role":"user","content":"` + strings.Repeat("x", size) + `"}]`
		for _, tc := range []struct{ name, body string }{
			{"ordered", `{"model":"gpt-6.2-sol","stream":true,"service_tier":"ultrafast",` + input + `}`},
			{"ordered_no_service_tier", `{"model":"gpt-6.2-sol","stream":true,` + input + `}`},
			{"reordered", `{` + input + `,"service_tier":"ultrafast","stream":true,"model":"gpt-6.2-sol"}`},
		} {
			b.Run(fmt.Sprintf("%dKiB/%s", size>>10, tc.name), func(b *testing.B) {
				body := []byte(tc.body)
				template, err := http.NewRequestWithContext(context.Background(), http.MethodPost, chatgptCodexURL, bytes.NewReader(body))
				if err != nil {
					b.Fatal(err)
				}
				setOpenAIRequestBodySnapshot(template, body)
				account := &Account{ID: 41, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{"codex_request_compression": false}}
				upstream := &codexRoutingBoundaryUpstream{response: http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}}
				service := &OpenAIGatewayService{httpUpstream: upstream}
				b.ReportAllocs()
				b.SetBytes(int64(len(body)))
				b.ResetTimer()
				for b.Loop() {
					request := template.Clone(template.Context())
					request.Body, err = template.GetBody()
					if err != nil {
						b.Fatal(err)
					}
					response, err := service.doOpenAIUpstream(request, "", account)
					if err != nil {
						b.Fatal(err)
					}
					_ = response.Body.Close()
				}
			})
		}
	}
}

type codexRoutingBoundaryUpstream struct {
	response http.Response
}

func (u *codexRoutingBoundaryUpstream) Do(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	// Traverse the actual wire reader without storing a second body copy.
	if _, err := io.Copy(io.Discard, request.Body); err != nil {
		return nil, err
	}
	return &u.response, nil
}

func (u *codexRoutingBoundaryUpstream) DoWithTLS(request *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(request, proxyURL, accountID, concurrency)
}
