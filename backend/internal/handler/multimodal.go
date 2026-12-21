package handler

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func mediaError(c *gin.Context, err error) {
	code, kind, message := http.StatusBadGateway, "api_error", "Media service unavailable"
	switch {
	case errors.Is(err, mm.ErrSpec):
		code, kind, message = 400, "invalid_request_error", "Invalid model or specification"
	case errors.Is(err, service.ErrMediaNotFound), errors.Is(err, service.ErrMediaDisabled):
		code, kind, message = 404, "not_found_error", "Resource unavailable for this group"
	case errors.Is(err, service.ErrMediaConflict):
		code, kind, message = 409, "conflict_error", "Conflicting request or task state"
	case errors.Is(err, service.ErrMediaBusy):
		code, kind, message = 429, "rate_limit_error", "Media capacity reached"
	case errors.Is(err, mm.ErrPrice), errors.Is(err, mm.ErrMeter):
		code, kind, message = 503, "pricing_unavailable", "This specification cannot be priced at present"
	case errors.Is(err, service.ErrBatchImageInsufficientBalance), errors.Is(err, service.ErrTotalLimitExceeded):
		code, kind, message = 402, "insufficient_quota", "Insufficient available quota"
	}
	c.AbortWithStatusJSON(code, gin.H{"error": gin.H{"type": kind, "message": message}})
}

func mediaPath(c *gin.Context) string {
	path := strings.TrimPrefix(c.FullPath(), "/v1/")
	path = strings.TrimPrefix(path, "/backend-api/codex/")
	return strings.TrimPrefix(path, "/")
}

// MultimodalGateway runs after authentication and group/model restrictions.
// Only native text requests continue through the existing protocol handlers.
func (h *OpenAIGatewayHandler) MultimodalGateway(c *gin.Context) {
	key, ok := middleware.GetAPIKeyFromContext(c)
	if !ok || key.Group == nil || key.Group.Platform != service.PlatformMultimodal {
		return
	}
	if key.GroupID == nil || h == nil || h.gatewayService == nil || h.gatewayService.Multimodal == nil {
		mediaError(c, service.ErrMediaDisabled)
		return
	}
	path := mediaPath(c)
	if c.Request.Method == http.MethodPost && (path == "messages" || path == "chat/completions" || path == "responses") {
		serveMultimodalText(c)
		return
	}
	if path == "usage" {
		return
	}
	c.Abort()
	svc := h.gatewayService.Multimodal
	ctx := c.Request.Context()
	if path == "models" || path == "models/:model" {
		models, err := svc.PublicModels(ctx, key.Group)
		if err != nil {
			mediaError(c, err)
			return
		}

		if path == "models" {
			c.JSON(http.StatusOK, gin.H{"object": "list", "data": models})
			return
		}
		for _, m := range models {
			if m.ID == c.Param("model") {
				c.JSON(200, m)
				return
			}
		}
		mediaError(c, service.ErrMediaNotFound)
		return
	}
	if c.Param("request_id") != "" || c.Param("task_id") != "" {
		h.mediaTask(c, key, path)
		return
	}
	op := strings.TrimSuffix(path, "/async")
	if path == "videos" || path == "videos/generations" {
		op = "videos/tasks"
	}
	if c.Request.Method != http.MethodPost || mm.Kind(op) == "" && path != "media/uploads" {
		mediaError(c, service.ErrMediaDisabled)
		return
	}
	h.mediaSubmit(c, key, path, op)
}

func (h *OpenAIGatewayHandler) mediaSubmit(c *gin.Context, key *service.APIKey, path, op string) {
	ctx := c.Request.Context()
	subject, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok {
		mediaError(c, service.ErrMediaDisabled)
		return
	}
	release, ok := h.acquireResponsesUserSlot(c, subject.UserID, subject.Concurrency, false, new(bool), requestLogger(c, "handler.multimodal"))
	if !ok {
		return
	}
	if release != nil {
		defer release()
	}
	sub, _ := middleware.GetSubscriptionFromContext(c)
	if err := h.billingCacheService.CheckBillingEligibility(ctx, key.User, key, key.Group, sub, service.QuotaPlatform(ctx, key)); err != nil {
		status, code, message, retryAfter := billingErrorDetails(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.errorResponse(c, status, code, message)
		return
	}
	svc := h.gatewayService.Multimodal
	if path == "media/uploads" {
		file, err := c.FormFile("file")
		if err != nil {
			mediaError(c, mm.ErrSpec)
			return
		}
		asset, err := uploadMediaFile(c, key, svc, file, c.PostForm("model"), c.PostForm("previous_asset_id"))
		if err != nil {
			mediaError(c, err)
			return
		}
		c.JSON(http.StatusCreated, gin.H{"id": asset.ID, "asset_id": asset.ID, "mime_type": asset.MimeType, "size_bytes": asset.SizeBytes})
		return
	}
	req := service.MediaSubmitRequest{Key: key, Subscription: sub, Operation: op, Endpoint: "/v1/" + path, ClientKey: c.GetHeader("Idempotency-Key")}
	body, err := mediaPayload(c, &req, svc)
	if err != nil {
		mediaError(c, err)
		return
	}
	model := gjson.GetBytes(body, "model").String()
	if key.Group.ModelAllowlistEnabled() && !key.Group.ModelAllowlist.Allows(model) {
		mediaError(c, service.ErrMediaDisabled)
		return
	}
	setOpsRequestContext(c, model, false)
	async := strings.HasSuffix(path, "/async") || c.Query("async") == "true" || gjson.GetBytes(body, "async").Bool()
	if gjson.GetBytes(body, "async").Exists() {
		body, _ = sjson.DeleteBytes(body, "async")
	}
	req.Body = body
	job, err := svc.Submit(ctx, req)
	if err != nil {
		mediaError(c, err)
		return
	}
	if job.Result.RateLimited {
		mediaError(c, service.ErrMediaBusy)
		return
	}
	if job.Status == "failed" {
		mediaError(c, service.ErrMediaUpstream)
		return
	}
	if !async && (mm.Kind(op) == mm.Image || op == "audio/speech") {
		job, err = awaitMedia(ctx, svc, job)
		if err != nil {
			mediaError(c, err)
			return
		}
		if job.Status == "succeeded" {
			if op == "audio/speech" {
				h.downloadMedia(c, job, "")
				return
			}
			h.imageResult(c, job, gjson.GetBytes(body, "response_format").String() == "url")
			return
		}
		if job.Terminal() {
			mediaError(c, service.ErrMediaUpstream)
			return
		}
	}
	c.Header("Location", mediaJobURL(job))
	c.JSON(http.StatusAccepted, publicMediaJob(job))
}

func uploadMediaFile(c *gin.Context, key *service.APIKey, svc *service.MultimodalService, part *multipart.FileHeader, model, previous string) (service.MediaAsset, error) {
	if key.Group.ModelAllowlistEnabled() && (model == "" || !key.Group.ModelAllowlist.Allows(model)) {
		return service.MediaAsset{}, service.ErrMediaDisabled
	}
	f, err := part.Open()
	if err != nil {
		return service.MediaAsset{}, mm.ErrSpec
	}
	defer f.Close()
	return svc.Upload(c.Request.Context(), service.MediaOwnerOf(key), model, previous, part.Header.Get("Content-Type"), part.Size, f)
}

var mediaFileFields = []string{"image", "image[]", "input_reference", "mask", "markup"}

func mediaPayload(c *gin.Context, req *service.MediaSubmitRequest, svc *service.MultimodalService) ([]byte, error) {
	if !isMultipartImagesContentType(c.GetHeader("Content-Type")) {
		b, err := httputil.ReadRequestBodyWithPrealloc(c.Request)
		if err != nil || !gjson.ValidBytes(b) || !gjson.ParseBytes(b).IsObject() {
			return nil, mm.ErrSpec
		}
		return b, nil
	}
	form, err := c.MultipartForm()
	if err != nil {
		return nil, mm.ErrSpec
	}
	body := map[string]interface{}{}
	for k, values := range form.Value {
		if len(values) != 1 {
			return nil, mm.ErrSpec
		}
		value := values[0]
		switch k {
		case "duration", "n", "frame_count", "frame_duration_ms", "generate_audio", "async", "output", "parameters", "images", "videos", "audios":
			if !json.Valid([]byte(value)) {
				return nil, mm.ErrSpec
			}
			body[k] = json.RawMessage(value)
		default:
			body[k] = value
		}
	}
	if len(form.File) == 0 {
		return json.Marshal(body)
	}
	for field := range form.File {
		if !slices.Contains(mediaFileFields, field) || body[field] != nil {
			return nil, mm.ErrSpec
		}
		if field == "mask" || field == "markup" {
			if len(form.File[field]) != 1 || body[field+"_asset_id"] != nil {
				return nil, mm.ErrSpec
			}
			continue
		}
		if body["images"] != nil {
			return nil, mm.ErrSpec
		}
	}
	if strings.TrimSpace(req.ClientKey) != "" {
		hash := sha256.New()
		for _, field := range mediaFileFields {
			for _, part := range form.File[field] {
				f, e := part.Open()
				if e != nil {
					return nil, mm.ErrSpec
				}
				fmt.Fprintf(hash, "%q:%q:%d:", field, part.Header.Get("Content-Type"), part.Size)
				n, e := io.Copy(hash, f)
				f.Close()
				if e != nil || n != part.Size {
					return nil, mm.ErrSpec
				}
			}
		}
		req.FileDigest = hash.Sum(nil)
	}
	model, _ := body["model"].(string)
	req.AttachFiles = func(payload []byte) ([]byte, error) {
		return attachMediaFiles(c, req.Key, svc, req.Operation, model, form, payload)
	}
	return json.Marshal(body)
}

func attachMediaFiles(c *gin.Context, key *service.APIKey, svc *service.MultimodalService, op, model string, form *multipart.Form, body []byte) ([]byte, error) {
	var prev string
	var images []interface{}
	for _, field := range mediaFileFields {
		for _, part := range form.File[field] {
			asset, e := uploadMediaFile(c, key, svc, part, model, prev)
			if e != nil {
				return nil, e
			}
			prev = asset.ID
			if field == "mask" || field == "markup" {
				body, e = sjson.SetBytes(body, field+"_asset_id", asset.ID)
				if e != nil {
					return nil, e
				}
				continue
			}
			if mm.Kind(op) == mm.Video {
				images = append(images, gin.H{"asset_id": asset.ID, "role": "first_frame"})
				continue
			}
			images = append(images, asset.ID)
		}
	}
	if len(images) > 0 {
		return sjson.SetBytes(body, "images", images)
	}
	return body, nil
}

func awaitMedia(ctx context.Context, svc *service.MultimodalService, j *service.MediaTask) (*service.MediaTask, error) {
	timeout := time.NewTimer(4 * time.Minute)
	defer timeout.Stop()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for !j.Terminal() && j.Status != "reconciling" {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout.C:
			return j, nil
		case <-tick.C:
			next, err := svc.Task(ctx, j.MediaOwner, j.ID)
			if err != nil {
				return nil, err
			}
			j = next
		}
	}
	return j, nil
}

func mediaJobURL(j *service.MediaTask) string {
	path := mm.TaskPath(j.Snapshot.Offer.Kind)
	if j.Snapshot.Offer.Kind == mm.Video {
		path = "videos"
	}
	return "/v1/" + path + "/" + j.ID
}

func publicMediaJob(j *service.MediaTask) gin.H {
	base := mediaJobURL(j)
	files := make([]gin.H, 0, len(j.Result.Files))
	if j.Status == "succeeded" && j.Terminal() {
		for _, f := range j.Result.Files {
			files = append(files, gin.H{"id": f.ID, "name": f.Name, "url": base + "/files/" + f.ID})
		}
	}
	job := gin.H{"id": j.ID, "task_id": j.ID, "object": "media.task", "model": j.Snapshot.Requested, "created_at": j.CreatedAt.Unix(),
		"status": j.Status, "url": base, "files": files, "usage": j.Detail(), "cost": j.SettledAmount}
	if j.Reserved > 0 {
		job["reserved_amount"] = j.Reserved
	}
	return job
}

func (h *OpenAIGatewayHandler) mediaTask(c *gin.Context, key *service.APIKey, path string) {
	id := c.Param("task_id")
	if id == "" {
		id = c.Param("request_id")
	}
	svc := h.gatewayService.Multimodal
	j, err := svc.Task(c.Request.Context(), service.MediaOwnerOf(key), id)
	if err != nil {
		mediaError(c, err)
		return
	}
	family := mm.TaskPath(j.Snapshot.Offer.Kind)
	if family == "videos/tasks" {
		family = "videos"
	}
	if !strings.HasPrefix(path, family+"/") {
		mediaError(c, service.ErrMediaNotFound)
		return
	}
	if c.Request.Method == http.MethodDelete || strings.HasSuffix(path, "/cancel") {
		job, e := svc.Cancel(c.Request.Context(), j)
		if e != nil {
			mediaError(c, e)
			return
		}
		c.JSON(http.StatusOK, publicMediaJob(job))
		return
	}
	if strings.HasSuffix(path, "/content") || c.Param("file_id") != "" {
		h.downloadMedia(c, j, c.Param("file_id"))
		return
	}
	if strings.HasSuffix(path, "/last-frame") {
		h.downloadMedia(c, j, "last-frame")
		return
	}
	c.JSON(http.StatusOK, publicMediaJob(j))
}

func (h *OpenAIGatewayHandler) downloadMedia(c *gin.Context, j *service.MediaTask, id string) {
	resp, err := h.gatewayService.Multimodal.Download(c.Request.Context(), j, id, c.GetHeader("Range"))
	if err != nil {
		mediaError(c, err)
		return
	}
	defer resp.Body.Close()
	for _, key := range []string{"Accept-Ranges", "Content-Range", "Content-Length"} {
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && key == "Content-Length" {
			continue
		}
		if value := resp.Header.Get(key); value != "" {
			c.Header(key, value)
		}
	}
	t, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if !(strings.HasPrefix(t, "image/") || strings.HasPrefix(t, "audio/") || strings.HasPrefix(t, "video/") || strings.HasPrefix(t, "model/")) || t == "image/svg+xml" {
		t = "application/octet-stream"
	}
	c.Header("Content-Type", t)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "private, no-store")
	c.Status(resp.StatusCode)
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		_, _ = io.Copy(c.Writer, resp.Body)
	}
}

func (h *OpenAIGatewayHandler) imageResult(c *gin.Context, j *service.MediaTask, urlOnly bool) {
	base := mediaJobURL(j)
	c.Header("Location", base)
	images := make([]gin.H, 0, len(j.Result.Files))
	remaining := int64(128 << 20)
	for _, file := range j.Result.Files {
		if urlOnly {
			images = append(images, gin.H{"url": base + "/files/" + file.ID})
			continue
		}
		resp, err := h.gatewayService.Multimodal.Download(c.Request.Context(), j, file.ID, "")
		if err != nil {
			mediaError(c, err)
			return
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, remaining+1))
		resp.Body.Close()
		remaining -= int64(len(b))
		if err != nil || len(b) == 0 || remaining < 0 || resp.StatusCode != 200 {
			mediaError(c, service.ErrMediaUpstream)
			return
		}
		images = append(images, gin.H{"b64_json": base64.StdEncoding.EncodeToString(b)})
	}
	c.JSON(http.StatusOK, gin.H{"created": j.CreatedAt.Unix(), "id": j.ID, "data": images, "usage": j.Detail()})
}
