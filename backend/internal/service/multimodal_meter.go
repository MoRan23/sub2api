package service

import (
	"context"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/http"
	"strings"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openaivideo"
	_ "golang.org/x/image/webp"
)

func (s *MultimodalService) videoMetadata(ctx context.Context, a *Account, j *MediaTask) (openaivideo.MP4Metadata, error) {
	return openaivideo.ReadMP4Metadata(func(offset int64, size int) ([]byte, error) {
		r, err := s.readMediaFile(ctx, a, j, "", fmt.Sprintf("bytes=%d-%d", offset, offset+int64(size)-1))
		if err != nil {
			return nil, err
		}
		defer r.Body.Close()
		if r.StatusCode == http.StatusPartialContent && strings.HasPrefix(r.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", offset)) ||
			r.StatusCode == http.StatusOK && offset == 0 {
			return io.ReadAll(io.LimitReader(r.Body, int64(size)))
		}
		return nil, mm.ErrMeter
	})
}

func (s *MultimodalService) imagePixels(ctx context.Context, a *Account, j *MediaTask, file string) (int64, error) {
	r, err := s.readMediaFile(ctx, a, j, file, "bytes=0-262143")
	if err != nil {
		return 0, err
	}
	defer r.Body.Close()
	cfg, _, err := image.DecodeConfig(io.LimitReader(r.Body, 256<<10))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 131072 || cfg.Height > 131072 {
		return 0, mm.ErrMeter
	}
	return int64(cfg.Width) * int64(cfg.Height), nil
}

// quoteCompleted uses the provider's final usage when present. Some successful
// tasks return only file IDs; never use request duration or count as output.
func (s *MultimodalService) quoteCompleted(ctx context.Context, a *Account, j *MediaTask, m *mm.Meter) (mm.Quote, error) {
	files := j.Result.Files
	if len(files) == 0 {
		return mm.Quote{}, mm.ErrMeter
	}
	o := j.Snapshot.Offer
	if o.Kind == mm.Image && o.Unit == mm.PerImage {
		if m.Count <= 0 {
			m.Count = int64(len(files))
		}
		if o.UsesPixelPrices() && (m.Pixels == 0 || m.Count > 1 && len(m.ImagePixels) == 0) {
			if m.Count != int64(len(files)) {
				return mm.Quote{}, mm.ErrMeter
			}
			for _, file := range files {
				pixels, err := s.imagePixels(ctx, a, j, file.ID)
				if err != nil {
					return mm.Quote{}, err
				}
				m.ImagePixels = append(m.ImagePixels, pixels)
			}
			m.Pixels = m.ImagePixels[0]
			m.Local = true
		}
	}
	if o.Kind != mm.Video || o.Unit == mm.Second && m.Seconds > 0 || o.Unit == mm.Tokens && m.Tokens > 0 {
		return o.Quote(*m)
	}
	meta, err := s.videoMetadata(ctx, a, j)
	if err != nil {
		return mm.Quote{}, err
	}
	m.Local = true
	m.VideoDimensions(meta.Width, meta.Height)
	m.Seconds = meta.Seconds
	if o.Unit != mm.Tokens {
		return o.Quote(*m)
	}
	if !strings.HasPrefix(j.Snapshot.Model, "doubao-seedance-") || meta.Frames <= 0 || m.Reference && len(j.Snapshot.VideoAssets) == 0 {
		return mm.Quote{}, mm.ErrMeter
	}
	// Seedance uses output dimensions and frame rate for both the rendered
	// frames and reference footage. Keep this local basis in the receipt.
	var referenceSeconds float64
	for _, id := range j.Snapshot.VideoAssets {
		if !mediaSegment.MatchString(id) {
			return mm.Quote{}, mm.ErrMeter
		}
		asset := &MediaTask{Result: MediaResult{Files: []MediaFile{{UpstreamID: id}}}}
		ref, err := s.videoMetadata(ctx, a, asset)
		if err != nil {
			return mm.Quote{}, err
		}
		referenceSeconds += ref.Seconds
	}
	frames := float64(meta.Frames) * (1 + referenceSeconds/meta.Seconds)
	m.Tokens = int64(math.Round(float64(m.Pixels) * frames / 1024))
	return o.Quote(*m)
}
