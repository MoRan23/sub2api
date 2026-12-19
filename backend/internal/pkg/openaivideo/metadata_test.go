package openaivideo

import (
	"encoding/binary"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadMP4Metadata(t *testing.T) {
	header := make([]byte, 84)
	binary.BigEndian.PutUint16(header[76:], 1920)
	binary.BigEndian.PutUint16(header[80:], 1080)
	samples := make([]byte, 12)
	binary.BigEndian.PutUint32(samples[4:], 100)
	binary.BigEndian.PutUint32(samples[8:], 106)
	audio := mp4TestBox("trak", mp4TestBox("mdia", mp4TestBox("hdlr", make([]byte, 8), []byte("soun"))))
	video := func(version byte) []byte {
		mdhd := make([]byte, 24)
		binary.BigEndian.PutUint32(mdhd[12:], 25000)
		binary.BigEndian.PutUint32(mdhd[16:], 106000)
		if version == 1 {
			mdhd = make([]byte, 36)
			mdhd[0] = 1
			binary.BigEndian.PutUint32(mdhd[20:], 25000)
			binary.BigEndian.PutUint64(mdhd[24:], 106000)
		}
		return mp4TestBox("trak", mp4TestBox("tkhd", header), mp4TestBox("mdia",
			mp4TestBox("hdlr", make([]byte, 8), []byte("vide")), mp4TestBox("mdhd", mdhd),
			mp4TestBox("minf", mp4TestBox("stbl", mp4TestBox("stsz", samples)))))
	}
	read := func(data []byte) (MP4Metadata, error) {
		requests := 0
		return ReadMP4Metadata(func(offset int64, size int) ([]byte, error) {
			requests++
			require.LessOrEqual(t, requests, 3)
			require.LessOrEqual(t, size, 4<<20)
			if offset >= int64(len(data)) {
				return nil, io.EOF
			}
			return data[offset:min(len(data), int(offset)+size)], nil
		})
	}
	mdat := make([]byte, 512<<10)
	binary.BigEndian.PutUint32(mdat, 1)
	copy(mdat[4:], "mdat")
	binary.BigEndian.PutUint64(mdat[8:], uint64(len(mdat)))
	tail := mp4TestBox("moov", audio, mp4TestBox("free", make([]byte, 70<<10)), video(1))
	for _, data := range [][]byte{mp4TestBox("moov", video(0)), append(mdat, tail...)} {
		meta, err := read(data)
		require.NoError(t, err)
		require.Equal(t, MP4Metadata{Width: 1920, Height: 1080, Frames: 106, Seconds: 4.24}, meta)
	}
	for _, data := range [][]byte{tail[:20], mp4TestBox("moov", audio), mp4TestBox("moov", video(0), video(1)), {0, 64, 0, 1, 'm', 'o', 'o', 'v'}} {
		_, err := read(data)
		require.Error(t, err)
	}
}
