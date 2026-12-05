package service

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

type openAIModelsSourceURLContextKey struct{}

const apiKeyCodexModelsProbeTimeout = 2 * time.Second

// Derive the sibling Codex resource without dropping a provider's tenant prefix
// or query. Official OpenAI accounts keep their standard models endpoint.
func nativeAPIKeyCodexModelsURL(standard *url.URL) string {
	base := strings.TrimSuffix(strings.TrimRight(standard.Path, "/"), "/models")
	if openAIBaseURLHasVersionSuffix(base) {
		base = base[:strings.LastIndexByte(base, '/')]
	}
	if !strings.HasSuffix(base, "/codex") {
		base += "/codex"
	}
	native := *standard
	native.Path = base + "/models"
	native.RawPath = ""
	if native.String() == standard.String() {
		return ""
	}
	return native.String()
}

// Discovery runs inside the existing singleflight cache refresh, so repeated
// client requests do not probe an unsupported endpoint or consume extra slots.
func (s *OpenAIGatewayService) fetchAPIKeyCodexModelsUpstream(ctx context.Context, request openAIModelsRequest, ifNoneMatch string) (*OpenAIModelsResponse, error) {
	sourceURL, _ := ctx.Value(openAIModelsSourceURLContextKey{}).(string)
	nativeRequest := request
	nativeRequest.url = request.nativeCodexURL
	nativeETag := ""
	if sourceURL == nativeRequest.url {
		nativeETag = ifNoneMatch
	}
	probeBudget := apiKeyCodexModelsProbeTimeout
	if sourceURL == nativeRequest.url {
		probeBudget = codexModelsManifestRequestTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeBudget)
	response, err := s.fetchCodexModelsManifestUpstream(probeCtx, nativeRequest, nativeETag)
	cancel()
	if err == nil && response.NotModified && nativeETag == "" {
		err = infraerrors.New(http.StatusBadGateway, "OPENAI_CODEX_MODELS_UPSTREAM_INVALID_MANIFEST", "native Codex catalog returned 304 without a matching cached source")
	}
	if err == nil {
		return response, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var upstreamErr *codexModelsManifestUpstreamError
	unavailable := errors.As(err, &upstreamErr) &&
		(upstreamErr.statusCode == http.StatusNotFound || upstreamErr.statusCode == http.StatusMethodNotAllowed)
	if sourceURL == nativeRequest.url && !unavailable {
		// A transient failure after a successful native fetch must not replace
		// the cached provider instructions with a generated standard-list template.
		return nil, err
	}
	standardETag := ""
	if sourceURL == request.url {
		standardETag = ifNoneMatch
	}
	standard, err := s.fetchCodexModelsManifestUpstream(ctx, request, standardETag)
	if err != nil {
		return nil, err
	}
	if standard.NotModified && standardETag == "" {
		return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_CODEX_MODELS_UPSTREAM_INVALID_MANIFEST", "standard models catalog returned 304 without a matching cached source")
	}
	return standard, nil
}
