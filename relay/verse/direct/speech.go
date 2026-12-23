package direct

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/gin-gonic/gin"
)

var speechPassthroughHeaders = []string{
	"Content-Type",
	"X-Audio-Sample-Rate",
	"X-Audio-Channels",
	"X-Audio-Format",
}

func Speech(c *gin.Context) {
	p := prepareRequest(c, speechPath, capabilitySpeech)
	if p == nil {
		return
	}
	defer p.bill.finish(c)

	ctx := c.Request.Context()
	endpoint := speechUpstreamURL(p.target.baseURL, p.target.upstreamModel)
	req, err := newUpstreamRequest(ctx, c, endpoint, p)
	if err != nil {
		fail(c, http.StatusServiceUnavailable, "Invalid speech route")
		return
	}

	resp, err := transport.RoundTrip(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fail(c, http.StatusGatewayTimeout, "Speech upstream timed out")
			return
		}
		fail(c, http.StatusBadGateway, "Speech upstream unavailable")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		forwardError(c, resp)
		return
	}

	buf := make([]byte, 32<<10)
	var firstN int
	var firstErr error
	for firstN == 0 && firstErr == nil {
		firstN, firstErr = resp.Body.Read(buf)
	}
	if firstN == 0 || (firstErr != nil && firstErr != io.EOF) {
		if errors.Is(firstErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fail(c, http.StatusGatewayTimeout, "Speech upstream timed out")
			return
		}
		fail(c, http.StatusBadGateway, "Empty or interrupted speech response")
		return
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	isStream := p.streamRequested || mediaType == "audio/pcm" || mediaType == "text/event-stream" || resp.ContentLength < 0
	p.bill.info.IsStream = isStream
	p.bill.charged = true

	for _, name := range speechPassthroughHeaders {
		if value := resp.Header.Get(name); value != "" {
			c.Header(name, value)
		}
	}
	if !isStream && resp.ContentLength > 0 {
		if cl := resp.Header.Get("Content-Length"); cl != "" {
			c.Header("Content-Length", cl)
		}
	}
	if upstreamID := safeRequestID(resp.Header.Get("X-Request-ID")); upstreamID != "" {
		c.Header("X-Request-ID", upstreamID)
	}
	c.Header("Cache-Control", "no-store, no-transform")
	if isStream {
		c.Header("X-Accel-Buffering", "no")
	}
	c.Status(resp.StatusCode)

	n, readErr := firstN, firstErr
	for {
		if n > 0 {
			written, writeErr := c.Writer.Write(buf[:n])
			if writeErr != nil || written != n {
				logger.LogWarn(c, common.LogText("Verse direct speech client write interrupted"))
				return
			}
			c.Writer.Flush()
		}
		if readErr == io.EOF {
			return
		}
		if readErr != nil {
			logger.LogWarn(c, common.LogText("Verse direct speech stream interrupted"))
			abortHalfSentTransfer(c.Writer)
			return
		}
		n, readErr = resp.Body.Read(buf)
	}
}

// abortHalfSentTransfer closes the hijacked TCP connection without writing a
// terminating HTTP/1.1 zero-length chunk so downstream clients receive an
// unexpected EOF rather than silently accepting truncated audio.
// Avoids panicking http.ErrAbortHandler because New API's PanicRecover catches
// all panics and would append a JSON 500 body onto the audio stream.
func abortHalfSentTransfer(w gin.ResponseWriter) {
	defer func() { _ = recover() }()
	if conn, _, err := w.Hijack(); err == nil && conn != nil {
		_ = conn.Close()
	}
}
