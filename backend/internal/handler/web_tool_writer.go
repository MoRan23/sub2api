package handler

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/webdelegate"
	"github.com/gin-gonic/gin"
)

// Isolate intermediate Content-Length, cookies and status from the client.
// A target search uses only the bounded buffer and has no downstream writer.
type webTurnWriter struct {
	header    http.Header
	status    int
	size      int
	body      bytes.Buffer
	stream    *webdelegate.Stream
	cancelled chan bool
	err       error
}

func newWebTurnWriter() *webTurnWriter {
	return &webTurnWriter{header: make(http.Header), status: http.StatusOK, size: -1, cancelled: make(chan bool)}
}

var _ gin.ResponseWriter = (*webTurnWriter)(nil)

func (w *webTurnWriter) Header() http.Header { return w.header }
func (w *webTurnWriter) WriteHeader(code int) {
	if code > 0 && !w.Written() {
		w.status = code
	}
}
func (w *webTurnWriter) WriteHeaderNow() {
	if w.size < 0 {
		w.size = 0
	}
}
func (w *webTurnWriter) Status() int              { return w.status }
func (w *webTurnWriter) Size() int                { return w.size }
func (w *webTurnWriter) Written() bool            { return w.size >= 0 }
func (w *webTurnWriter) Flush()                   { w.WriteHeaderNow() }
func (w *webTurnWriter) CloseNotify() <-chan bool { return w.cancelled }
func (w *webTurnWriter) Pusher() http.Pusher      { return nil }
func (w *webTurnWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, http.ErrNotSupported
}
func (w *webTurnWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }
func (w *webTurnWriter) streaming() bool {
	return w.stream != nil && w.status < 300 && !strings.Contains(w.header.Get("Content-Type"), "application/json")
}
func (w *webTurnWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	w.WriteHeaderNow()
	if w.streaming() {
		w.err = w.stream.Write(p)
	}
	if !w.streaming() {
		if len(p) > webdelegate.MaxBufferedBytes-w.body.Len() {
			w.err = errors.New("web tool response is too large")
		}
		if w.err == nil {
			_, w.err = w.body.Write(p)
		}
	}
	if w.err != nil {
		return 0, w.err
	}
	w.size += len(p)
	return len(p), nil
}

func (w *webTurnWriter) commit(dst gin.ResponseWriter, body []byte) error {
	if !dst.Written() {
		for key, values := range w.header {
			switch http.CanonicalHeaderKey(key) {
			case "Content-Length", "Content-Encoding", "Transfer-Encoding", "Etag", "Content-Md5":
				continue
			}
			dst.Header()[key] = values
		}
		dst.WriteHeader(w.status)
	}
	_, err := dst.Write(body)
	return err
}

func (w *webTurnWriter) readTurn(req *webdelegate.Request) (*webdelegate.Turn, error) {
	if w.err != nil {
		return nil, w.err
	}
	if w.streaming() {
		return w.stream.End()
	}
	return req.Decode(w.body.Bytes())
}

// No other goroutine writes to the primary stream while a web call runs.
func webToolKeepalive(ctx context.Context, session *webdelegate.Session, cancel context.CancelFunc) func() {
	if session.Emit == nil {
		return func() {}
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := session.Ping(); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	return func() { close(stop); <-done }
}
