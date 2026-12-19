package service

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

var mediaStorage = &http.Client{
	Transport:     &http.Transport{DialContext: safeDialContext, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: 45 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Timeout:       15 * time.Minute,
}

func storageRequest(ctx context.Context, method, target string, reader io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil || req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Hostname() == "" || req.URL.Port() != "" && req.URL.Port() != "443" {
		return nil, ErrMediaUpstream
	}
	return req, nil
}

func (s *MultimodalService) Upload(ctx context.Context, owner MediaOwner, model, previous, contentType string, size int64, file io.Reader) (MediaAsset, error) {
	mimeType, _, err := mime.ParseMediaType(contentType)
	if err != nil || size <= 0 || size > 1<<30 {
		return MediaAsset{}, mm.ErrSpec
	}
	g, err := s.group(ctx, "group", owner.GroupID, true)
	if err != nil {
		return MediaAsset{}, err
	}
	if s.gateway.checkChannelPricingRestriction(ctx, &owner.GroupID, model) {
		return MediaAsset{}, ErrMediaDisabled
	}
	restrictTarget := s.gateway.needsUpstreamChannelRestrictionCheck(ctx, &owner.GroupID)
	if model != "" && s.gateway.channelService != nil {
		model = s.gateway.channelService.ResolveChannelMapping(ctx, owner.GroupID, model).MappedModel
	}
	var bound int64
	var revision string
	if previous != "" {
		prior, e := s.repo.Asset(ctx, owner, previous)
		if e != nil {
			return MediaAsset{}, e
		}
		bound = prior.AccountID
		revision = prior.Revision
	}
	var selected *Account
	now := time.Now()
	for _, candidate := range g.accounts {
		a := candidate.account
		if bound != 0 && (bound != a.ID || revision != mediaRevision(a)) || model != "" && !a.IsModelSupported(model) {
			continue
		}
		for id, m := range candidate.catalog.Models {
			if m.Pending || m.Kind == mm.Text || model != "" && a.GetMappedModel(model) != id || model == "" && !a.IsModelSupported(id) {
				continue
			}
			if !m.AllowsFile(mimeType, size) || restrictTarget && s.gateway.IsModelRestricted(ctx, owner.GroupID, id) || model == "" && s.gateway.checkChannelPricingRestriction(ctx, &owner.GroupID, id) {
				continue
			}
			saleID := id
			if model != "" {
				saleID = model
			}
			if !g.enabled(id) || g.offer(saleID).Status != "ready" {
				continue
			}
			if candidate.plan.Includes(id, now) {
				selected = a
				break
			}
			if candidate.plan.AllowPaid && selected == nil {
				selected = a
			}
		}
		if selected == a && candidate.plan.Covers(a.GetMappedModel(model), mm.Spec{}, now) {
			break
		}
	}
	if selected == nil {
		return MediaAsset{}, ErrMediaDisabled
	}
	payload, _ := json.Marshal(map[string]interface{}{"mime_type": mimeType, "size_bytes": size})
	data, err := s.json(ctx, selected, http.MethodPost, mediaPrefix+"uploads", payload, uuid.NewString())
	if err != nil {
		return MediaAsset{}, ErrMediaUpstream
	}
	id := gjson.GetBytes(data, "asset_id").String()
	if !mediaSegment.MatchString(id) {
		return MediaAsset{}, ErrMediaUpstream
	}
	req, err := storageRequest(ctx, http.MethodPut, gjson.GetBytes(data, "upload_url").String(), file)
	if err != nil {
		return MediaAsset{}, err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", mimeType)
	resp, err := mediaStorage.Do(req)
	if err != nil {
		return MediaAsset{}, ErrMediaUpstream
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return MediaAsset{}, ErrMediaUpstream
	}
	resp, err = s.request(ctx, selected, http.MethodPost, mediaPrefix+"uploads/"+id+"/commit", nil, nil)
	if err != nil {
		return MediaAsset{}, ErrMediaUpstream
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return MediaAsset{}, ErrMediaUpstream
	}
	asset := MediaAsset{MediaOwner: owner, ID: "ma_" + uuid.NewString(), UpstreamID: id, MimeType: mimeType, SizeBytes: size, AccountID: selected.ID, Revision: mediaRevision(selected)}
	return asset, s.repo.PutAsset(ctx, asset)
}

func (s *MultimodalService) Download(ctx context.Context, j *MediaTask, fileID, byteRange string) (*http.Response, error) {
	if j.Status != "succeeded" || !j.Terminal() {
		return nil, ErrMediaConflict
	}
	a, err := s.executionAccount(ctx, j.AccountID, j.Snapshot.Revision)
	if err != nil {
		return nil, err
	}
	return s.readMediaFile(ctx, a, j, fileID, byteRange)
}

func (s *MultimodalService) readMediaFile(ctx context.Context, a *Account, j *MediaTask, fileID, byteRange string) (*http.Response, error) {
	var path string
	var signedAsset *int
	for i, file := range j.Result.Files {
		if !(i == 0 && fileID == "" || file.ID == fileID || file.Name == fileID && fileID != "artifact") {
			continue
		}
		switch {
		case file.AssetIndex != nil:
			signedAsset = file.AssetIndex
			path = remoteTask(j)
		case file.UpstreamID != "":
			path = mediaPrefix + "assets/" + file.UpstreamID + "/content"
		case file.Name == "last-frame":
			path = remoteTask(j) + "/last-frame"
		case strings.HasPrefix(file.Name, "subtitles"):
			path = remoteTask(j) + "/subtitles/" + file.Name
		default:
			path = remoteTask(j) + "/content"
			if file.Artifact != "" {
				path += "?artifact=" + url.QueryEscape(file.Artifact)
			}
		}
		break
	}
	if path == "" {
		return nil, ErrMediaNotFound
	}
	var err error
	h := http.Header{"Accept": {"*/*"}}
	if byteRange != "" {
		h.Set("Range", byteRange)
	}
	var resp *http.Response
	var redirect string
	if signedAsset != nil {
		body, e := s.json(ctx, a, http.MethodGet, path, nil, "")
		if e != nil {
			return nil, ErrMediaUpstream
		}
		task := mm.TaskEnvelope(body)
		assets := mediaOutput(task, "assets").Array()
		if *signedAsset < 0 || *signedAsset >= len(assets) {
			return nil, ErrMediaNotFound
		}
		redirect = assets[*signedAsset].Get("url").String()
	}
	if signedAsset == nil {
		resp, err = s.request(ctx, a, http.MethodGet, path, nil, h)
		if err != nil {
			return nil, ErrMediaUpstream
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			resp.Body.Close()
			redirect = resp.Header.Get("Location")
			resp = nil
		}
	}
	if resp == nil {
		req, e := storageRequest(ctx, http.MethodGet, redirect, nil)
		if e != nil {
			return nil, e
		}
		req.Header = h
		resp, err = mediaStorage.Do(req)
		if err != nil {
			return nil, ErrMediaUpstream
		}
	}
	if resp.StatusCode != 200 && resp.StatusCode != 206 && resp.StatusCode != 416 {
		resp.Body.Close()
		return nil, ErrMediaUpstream
	}
	return resp, nil
}
