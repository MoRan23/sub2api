//go:build unit

package handler

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestMultimodalMultipartIdentity(t *testing.T) {
	read := func(filename, contents, key string) service.MediaSubmitRequest {
		var data bytes.Buffer
		form := multipart.NewWriter(&data)
		require.NoError(t, form.WriteField("model", "photo"))
		part, err := form.CreateFormFile("image", filename)
		require.NoError(t, err)
		_, err = part.Write([]byte(contents))
		require.NoError(t, err)
		require.NoError(t, form.Close())
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/images/edits", &data)
		c.Request.Header.Set("Content-Type", form.FormDataContentType())
		req := service.MediaSubmitRequest{Operation: "images/edits", ClientKey: key}
		req.Body, err = mediaPayload(c, &req, nil)
		require.NoError(t, err)
		require.NotNil(t, req.AttachFiles)
		require.NoError(t, c.Request.MultipartForm.RemoveAll())
		return req
	}
	first := read("original.png", "pixels-A", "retry")
	second := read("renamed.png", "pixels-A", "retry")
	require.NotEmpty(t, first.FileDigest)
	require.Equal(t, first.Body, second.Body)
	require.Equal(t, first.FileDigest, second.FileDigest)
	require.NotEqual(t, first.FileDigest, read("original.png", "pixels-B", "retry").FileDigest)
	require.Empty(t, read("original.png", "pixels-A", "").FileDigest)
}

type mediaReadFixture struct {
	service.MultimodalRepository
	job *service.MediaTask
}

func (r mediaReadFixture) FindTask(_ context.Context, owner service.MediaOwner, key string, byClientKey bool) (*service.MediaTask, error) {
	if owner != r.job.MediaOwner || key != r.job.ID || byClientKey {
		return nil, service.ErrMediaNotFound
	}
	return r.job, nil
}

func TestMultimodalTaskVisibility(t *testing.T) {
	job := &service.MediaTask{
		MediaOwner: service.MediaOwner{UserID: 32, APIKeyID: 4, GroupID: 91}, ID: "mt_local", UpstreamID: "private-upstream", Status: "succeeded",
		Snapshot:      service.MediaSnapshot{Requested: "public-model", Model: "private-mapping", Offer: mm.Offer{Kind: mm.Video}},
		Result:        service.MediaResult{Files: []service.MediaFile{{ID: "mf_1", Name: "video", UpstreamID: "private-asset", Artifact: "private-query"}}},
		SettledAmount: new(0.2),
	}
	gateway := &service.OpenAIGatewayService{}
	gateway.Multimodal = service.NewMultimodalService(gateway, mediaReadFixture{job: job})
	defer gateway.Multimodal.Stop()
	h := &OpenAIGatewayHandler{gatewayService: gateway}
	for _, tc := range []struct {
		user, key, gid int64
		family         string
		code           int
	}{
		{32, 4, 91, "videos", 200}, {33, 4, 91, "videos", 404}, {32, 5, 91, "videos", 404}, {32, 4, 92, "videos", 404}, {32, 4, 91, "images/tasks", 404},
	} {
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			r := gin.New()
			r.Use(func(c *gin.Context) {
				c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{GroupID: &tc.gid, UserID: tc.user, ID: tc.key, Group: &service.Group{ID: tc.gid, Platform: service.PlatformMultimodal}})
			}, h.MultimodalGateway)
			r.GET("/v1/"+tc.family+"/:request_id", func(c *gin.Context) { t.Fatal("continued through another media handler") })
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest("GET", "/v1/"+tc.family+"/mt_local", nil))
			require.Equal(t, tc.code, w.Code)
			require.NotContains(t, w.Body.String(), "private")
			if tc.code == 200 {
				require.Equal(t, "/v1/videos/mt_local/files/mf_1", gjson.Get(w.Body.String(), "files.0.url").String())
				require.Equal(t, "public-model", gjson.Get(w.Body.String(), "model").String())
			}
		})
	}
}

func TestMultimodalErrorRedaction(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{400, `{"error":{"message":"POST https://custom.example/v1/responses?access=internal failed"}}`},
		{200, `{"type":"response.failed","response":{"error":{"message":"https:\/\/custom.example\/v1\/internal"}}}`},
		{200, `{"type":"error","message":"error in \"https://custom.example/internal\""}`},
	} {
		r := gin.New()
		r.Use(serveMultimodalText)
		r.GET("/", func(c *gin.Context) {
			if tc.status == 200 {
				c.Data(tc.status, "text/event-stream", []byte("data: "+tc.body+"\n\n"))
				return
			}
			c.Data(tc.status, "application/json", []byte(tc.body))
		})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		b := strings.TrimPrefix(w.Body.String(), "data: ")
		require.True(t, gjson.Valid(b))
		require.NotContains(t, b, "custom.example")
		require.NotContains(t, b, "internal")
		require.Contains(t, b, "[endpoint]")
	}
	require.False(t, mediaErrorEvent([]byte(`data: {"type":"response.completed","response":{"error":null,"text":"https://docs.example"}}`)))
}

func TestMultimodalResponseIsolation(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			r := gin.New()
			r.Use(serveMultimodalText)
			raw := `{"response":{"provider_url":"https://relay.test","output":[{"provider_metadata":{"route":"private"},"item_id":"rs_1","arguments":"{\"provider\":\"user\"}"}]},"model":"test","delta":"hello"}`
			r.POST("/v1/responses", func(c *gin.Context) {
				c.Header("X-Relay", "private")
				c.Header("Location", "https://relay.test/private")
				c.Header("X-Request-Id", "site-id")
				if stream {
					c.Header("Content-Type", "text/event-stream")
					_, _ = c.Writer.WriteString("event: response.output_item.done\ndata: " + raw[:18])
					c.Writer.Flush()
					_, _ = c.Writer.WriteString(raw[18:] + "\n\ndata: [DONE]\n\n")
					return
				}
				c.Header("Content-Type", "application/json")
				_, _ = c.Writer.WriteString(raw[:18])
				_, _ = c.Writer.WriteString(raw[18:])
			})
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest("POST", "/v1/responses", nil))
			require.Empty(t, w.Result().Header.Get("X-Relay"))
			require.Empty(t, w.Result().Header.Get("Location"))
			require.Equal(t, "site-id", w.Result().Header.Get("X-Request-Id"))
			b := w.Body.String()
			if stream {
				require.Contains(t, b, "\n\ndata: [DONE]\n\n")
				b = strings.TrimPrefix(strings.Split(b, "\n")[1], "data: ")
			}
			require.JSONEq(t, `{"response":{"output":[{"item_id":"rs_1","arguments":"{\"provider\":\"user\"}"}]},"model":"test","delta":"hello"}`, b)
		})
	}
}
