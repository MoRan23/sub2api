package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

var mediaSegment = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_.-]{0,254}$`)

func (s *MultimodalService) pollMedia() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.pollCtx.Done():
			return
		case <-ticker.C:
		}
		tasks, err := s.repo.ClaimTasks(s.pollCtx, 12)
		if err != nil {
			if s.pollCtx.Err() == nil {
				slog.Warn("media worker: failed to claim tasks")
			}
			continue
		}
		var wg sync.WaitGroup
		for _, task := range tasks {
			wg.Go(func() {
				if task.Result.Completed && task.Result.Quote != nil {
					task.Status = "succeeded"
					s.finish(s.ctx, task)
					return
				}
				a, e := s.gateway.accountRepo.GetByID(s.ctx, task.AccountID)
				if e != nil || a.Platform != PlatformMultimodal || a.Type != AccountTypeAPIKey || task.Snapshot.Revision != mediaRevision(a) {
					task.Status = "reconciling"
					s.deferTask(s.ctx, task, time.Minute)
					return
				}
				s.advance(s.ctx, a, task)
			})
		}
		wg.Wait()
	}
}

func (s *MultimodalService) deferTask(ctx context.Context, j *MediaTask, delay time.Duration) {
	if err := s.repo.UpdateTask(ctx, j, delay); err != nil && !errors.Is(err, ErrMediaConflict) && ctx.Err() == nil {
		slog.Warn("media worker: update failed", "task", j.ID)
	}
}

func remoteTask(j *MediaTask) string {
	return mediaPrefix + mm.TaskPath(j.Snapshot.Offer.Kind) + "/" + j.UpstreamID
}

func (s *MultimodalService) advance(ctx context.Context, a *Account, j *MediaTask) {
	if j.Result.RateLimited {
		j.Status = "failed"
		s.finish(ctx, j)
		return
	}
	timed, cancel := context.WithTimeout(ctx, 70*time.Second)
	defer cancel()
	var body []byte
	var err error
	submitting := j.UpstreamID == ""
	if submitting {
		if delay := a.getRateLimitRemainingForKey(j.Snapshot.Model); delay > 0 {
			s.rateLimitedSubmission(ctx, j, delay)
			return
		}
		headers := http.Header{"Idempotency-Key": {j.ID}}
		resp, requestErr := s.request(timed, a, http.MethodPost, mediaPrefix+j.Snapshot.Operation, bytes.NewReader(j.Payload), headers)
		if requestErr == nil && resp.StatusCode == http.StatusTooManyRequests {
			defer resp.Body.Close()
			errorBody := s.gateway.readUpstreamErrorBody(resp)
			delay := recordMultimodal429(ctx, s.gateway.accountRepo, a, j.Snapshot.Model, resp.Header, errorBody)
			s.rateLimitedSubmission(ctx, j, delay)
			return
		}
		body, err = mediaJSON(resp, requestErr)
	}
	if !submitting {
		body, err = s.json(timed, a, http.MethodGet, remoteTask(j), nil, "")
	}
	if err != nil {
		var status mediaHTTPError
		if submitting && errors.As(err, &status) && slices.Contains([]mediaHTTPError{400, 401, 403, 404, 405, 413, 415, 422}, status) {
			j.Status = "failed"
			s.finish(ctx, j)
			return
		}
		if j.Attempts >= 5 {
			j.Status = "reconciling"
		}
		s.deferTask(ctx, j, time.Duration(1<<min(j.Attempts+1, 6))*time.Second)
		return
	}
	s.accept(timed, a, j, body)
}

func (s *MultimodalService) rateLimitedSubmission(ctx context.Context, j *MediaTask, delay time.Duration) {
	// A previous attempt may already be running upstream. Reconcile with its original key.
	if j.Attempts > 0 {
		s.deferTask(ctx, j, delay)
		return
	}
	j.Result.RateLimited = true
	j.Status = "failed"
	s.finish(ctx, j)
}

func (j *MediaTask) bindRemoteID(v gjson.Result) bool {
	id := v.Get("task_id").String()
	if id == "" {
		id = v.Get("id").String()
	}
	if id == "" {
		return j.UpstreamID != ""
	}
	if !mediaSegment.MatchString(id) || j.UpstreamID != "" && j.UpstreamID != id {
		return false
	}
	j.UpstreamID = id
	return true
}

func (s *MultimodalService) accept(ctx context.Context, a *Account, j *MediaTask, body []byte) {
	v := mm.TaskEnvelope(body)
	if !j.bindRemoteID(v) {
		j.Status = "reconciling"
		s.deferTask(ctx, j, time.Minute)
		return
	}
	j.Payload = nil
	switch v.Get("status").String() {
	case "failed", "cancelled", "canceled":
		j.Status = "cancelled"
		if v.Get("status").String() == "failed" {
			j.Status = "failed"
		}
		s.finish(ctx, j)
	case "succeeded", "completed":
		j.Result.Completed = true
		if len(j.Result.Files) == 0 {
			j.Result.Files = mediaFiles(j.Snapshot.Offer.Kind, v)
		}
		measured := mm.Metered(j.Snapshot.Offer.Unit, j.Snapshot.Spec, body)
		q, err := s.quoteCompleted(ctx, a, j, &measured)
		j.Result.Measured = measured
		if err != nil {
			j.Status = "reconciling"
			s.deferTask(ctx, j, 30*time.Second)
			return
		}
		j.Status = "succeeded"
		j.Result.Quote = &q
		s.finish(ctx, j)
	case "running", "processing", "in_progress":
		j.Status = "running"
		s.deferTask(ctx, j, 4*time.Second)
	default:
		j.Status = "queued"
		s.deferTask(ctx, j, 3*time.Second)
	}
}

func (s *MultimodalService) finish(ctx context.Context, j *MediaTask) {
	changed, err := s.repo.Settle(ctx, j)
	if err != nil {
		j.Status = "reconciling"
		s.deferTask(ctx, j, 30*time.Second)
		if !errors.Is(err, ErrMediaConflict) {
			slog.Warn("media worker: settlement pending", "task", j.ID)
		}
		return
	}
	if changed {
		if j.Status == "succeeded" && s.gateway.deferredService != nil {
			s.gateway.deferredService.ScheduleLastUsedUpdate(j.AccountID)
		}
		s.invalidate(ctx, j)
		if j.Snapshot.Quota && s.gateway.engineBillingAPIKeys != nil {
			s.gateway.engineBillingAPIKeys.InvalidateAuthCacheByUserID(ctx, j.UserID)
		}
	}
}

func (s *MultimodalService) Cancel(ctx context.Context, j *MediaTask) (*MediaTask, error) {
	if j.Terminal() {
		return j, nil
	}
	if j.Result.Completed || j.UpstreamID == "" || !slices.Contains([]string{mm.Image, mm.Video}, j.Snapshot.Offer.Kind) {
		return nil, ErrMediaConflict
	}
	a, err := s.executionAccount(ctx, j.AccountID, j.Snapshot.Revision)
	if err != nil {
		return nil, err
	}
	body, err := s.json(ctx, a, http.MethodDelete, remoteTask(j), nil, "")
	if err != nil {
		return nil, ErrMediaUpstream
	}
	s.accept(ctx, a, j, body)
	return s.Task(ctx, j.MediaOwner, j.ID)
}

func (s *MultimodalService) executionAccount(ctx context.Context, id int64, rev string) (*Account, error) {
	a, err := s.gateway.accountRepo.GetByID(ctx, id)
	if err != nil || a.Platform != PlatformMultimodal || a.Type != AccountTypeAPIKey || rev != mediaRevision(a) {
		return nil, ErrMediaUpstream
	}
	return a, nil
}

func mediaOutput(task gjson.Result, field string) gjson.Result {
	if nested := task.Get("result." + field); nested.Exists() {
		return nested
	}
	return task.Get(field)
}

func mediaFiles(kind string, task gjson.Result) []MediaFile {
	var files []MediaFile
	seen := map[string]bool{}
	appendFile := func(asset, artifact, name string) {
		if len(files) >= 100 || seen[asset+"/"+artifact] {
			return
		}
		seen[asset+"/"+artifact] = true
		files = append(files, MediaFile{ID: "mf_" + uuid.NewString(), UpstreamID: asset, Artifact: artifact, Name: name})
	}
	if kind == mm.Video {
		appendFile("", "", "video")
		if mediaOutput(task, "last_frame").Exists() || mediaOutput(task, "last_frame_asset_id").Exists() {
			appendFile("", "last-frame", "last-frame")
		}
		return files
	}
	if kind == mm.World || kind == mm.ThreeD {
		appendFile("", "", "main")
		for _, key := range []string{"artifacts", "files", "outputs"} {
			mediaOutput(task, key).ForEach(func(k, v gjson.Result) bool {
				name := k.String()
				if v.Type == gjson.String && name == "" {
					name = v.String()
				}
				for _, field := range []string{"name", "artifact", "filename"} {
					if n := v.Get(field).String(); n != "" {
						name = n
						break
					}
				}
				if mediaSegment.MatchString(name) {
					label := "artifact"
					if publicMediaValue(name) && len(name) <= 64 && !strings.HasPrefix(name, "subtitles") && name != "last-frame" {
						label = name
					}
					appendFile("", name, label)
				}
				return true
			})
		}
		return files
	}
	for _, field := range []string{"asset_id", "audio_asset_id", "output_asset_id", "image_asset_id", "asset_ids", "assets", "images", "audio", "outputs", "data", "audio.asset_id", "image.asset_id", "files"} {
		for index, item := range mediaOutput(task, field).Array() {
			id := item.String()
			if item.IsObject() {
				id = item.Get("asset_id").String()
				if id == "" {
					id = item.Get("id").String()
				}
			}
			if mediaSegment.MatchString(id) {
				appendFile(id, "", "content")
				continue
			}
			if field == "assets" && strings.HasPrefix(item.Get("url").String(), "https://") && len(files) < 100 {
				files = append(files, MediaFile{ID: "mf_" + uuid.NewString(), Name: "content", AssetIndex: new(index)})
			}
		}
	}
	if len(files) > 0 && strings.HasPrefix(kind, "audio_") {
		subtitles := mediaOutput(task, "subtitles")
		subtitles.ForEach(func(k, v gjson.Result) bool {
			if !v.Exists() || v.String() == "" {
				return true
			}
			name := k.String()
			if subtitles.IsArray() {
				name = v.Get("name").String()
			}
			switch name {
			case "srt", "jsonl":
				name = "subtitles." + name
			case "subtitles.srt", "subtitles.jsonl", "subtitles_source.srt", "subtitles_source.jsonl":
			case "source", "target":
				prefix := "subtitles."
				if name == "source" {
					prefix = "subtitles_source."
				}
				for _, format := range []string{"srt", "jsonl"} {
					if v.Get(format).String() != "" {
						appendFile("", prefix+format, prefix+format)
					}
				}
				return true
			default:
				return true
			}
			appendFile("", name, name)
			return true
		})
	}
	return files
}
