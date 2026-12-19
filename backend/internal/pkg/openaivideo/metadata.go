package openaivideo

import (
	"encoding/binary"
	"errors"
	"math"
)

type MP4Metadata struct {
	Width, Height int
	Frames        int64
	Seconds       float64
}

var errMetadata = errors.New("missing or invalid MP4 video metadata")

// ReadMP4Metadata walks top-level box boundaries so a trailing moov does
// not require downloading mdat. read returns up to size bytes at offset.
func ReadMP4Metadata(read func(offset int64, size int) ([]byte, error)) (MP4Metadata, error) {
	const maxMoov = 4 << 20
	var offset int64
	var buf []byte
	for range 32 {
		if len(buf) < 16 {
			var err error
			buf, err = read(offset, 64<<10)
			if err != nil {
				return MP4Metadata{}, err
			}
		}
		if len(buf) < 8 {
			break
		}
		header := 8
		size := int64(binary.BigEndian.Uint32(buf))
		if size == 1 && len(buf) >= 16 {
			header = 16
			size = int64(binary.BigEndian.Uint64(buf[8:]))
		}
		if size < int64(header) || size > math.MaxInt64-offset {
			break
		}
		if string(buf[4:8]) == "moov" {
			if size > maxMoov {
				break
			}
			if size > int64(len(buf)) {
				var err error
				buf, err = read(offset, int(size))
				if err != nil {
					return MP4Metadata{}, err
				}
				if int64(len(buf)) < size {
					break
				}
			}
			return videoTrack(buf[header:size])
		}
		offset += size
		buf = buf[min(size, int64(len(buf))):]
	}
	return MP4Metadata{}, errMetadata
}

func boxBody(data []byte, kind string) []byte {
	for len(data) != 0 {
		box, n, err := nextBox(data)
		if err != nil {
			return nil
		}
		if box.typ == kind {
			return box.body
		}
		data = data[n:]
	}
	return nil
}

func videoTrack(moov []byte) (MP4Metadata, error) {
	var meta MP4Metadata
	err := childBoxes(moov, func(box mp4Box) error {
		if box.typ != "trak" {
			return nil
		}
		mdia := boxBody(box.body, "mdia")
		handler := boxBody(mdia, "hdlr")
		if len(handler) < 12 || string(handler[8:12]) != "vide" {
			return nil
		}
		tkhd := boxBody(box.body, "tkhd")
		mdhd := boxBody(mdia, "mdhd")
		if len(tkhd) < 84 || len(mdhd) < 24 || mdhd[0] > 1 || meta.Width != 0 {
			return errMetadata
		}
		meta.Width = int(binary.BigEndian.Uint16(tkhd[len(tkhd)-8:]))
		meta.Height = int(binary.BigEndian.Uint16(tkhd[len(tkhd)-4:]))
		scale := binary.BigEndian.Uint32(mdhd[12:])
		duration := uint64(binary.BigEndian.Uint32(mdhd[16:]))
		if mdhd[0] == 1 {
			if len(mdhd) < 36 {
				return errMetadata
			}
			scale = binary.BigEndian.Uint32(mdhd[20:])
			duration = binary.BigEndian.Uint64(mdhd[24:])
		}
		if scale == 0 || duration == 0 || duration > 86400*uint64(scale) {
			return errMetadata
		}
		meta.Seconds = float64(duration) / float64(scale)
		samples := boxBody(boxBody(boxBody(mdia, "minf"), "stbl"), "stsz")
		if len(samples) >= 12 {
			meta.Frames = int64(binary.BigEndian.Uint32(samples[8:]))
		}
		return nil
	})
	if err != nil || meta.Width == 0 || meta.Height == 0 {
		return MP4Metadata{}, errMetadata
	}
	return meta, nil
}
