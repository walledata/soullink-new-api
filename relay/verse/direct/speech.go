package direct

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

var speechPassthroughHeaders = []string{
	"Content-Type",
	"X-Audio-Sample-Rate",
	"X-Audio-Channels",
	"X-Audio-Format",
}

func Speech(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	typ, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || typ != "application/json" {
		fail(c, http.StatusUnsupportedMediaType, "Expected application/json")
		return
	}

	info := relaycommon.GenRelayInfoOpenAIAudio(c, nil)
	info.InitChannelMeta(c)

	tgt, status, msg := resolveTarget(c, info)
	if tgt == nil {
		fail(c, status, msg)
		return
	}

	storage, err := common.GetBodyStorage(c)
	if err != nil {
		fail(c, http.StatusBadRequest, "Missing body")
		return
	}
	rawBody, err := storage.Bytes()
	if err != nil {
		fail(c, http.StatusBadRequest, "Unreadable body")
		return
	}
	upstreamBody, streamRequested, err := rewriteJSONModel(rawBody, tgt.originModel, tgt.upstreamModel)
	if err != nil {
		fail(c, http.StatusBadRequest, invalidJSONBody.Error())
		return
	}

	b := reserve(c, info, speechPath)
	if b == nil {
		return
	}
	defer b.finish(c)

	var connected atomic.Bool
	ctx := httptrace.WithClientTrace(c.Request.Context(), &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	endpoint := speechUpstreamURL(tgt.baseURL, tgt.upstreamModel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(upstreamBody))
	if err != nil {
		b.result = unsent
		fail(c, http.StatusServiceUnavailable, "Invalid speech route")
		return
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tgt.apiKey)
	if accept := c.GetHeader("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	}
	if reqID := safeRequestID(c.GetHeader("X-Request-ID")); reqID != "" {
		req.Header.Set("X-Request-ID", reqID)
	}

	b.result = uncertain
	resp, err := transport.RoundTrip(req)
	if err != nil {
		if !connected.Load() {
			b.result = unsent
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fail(c, http.StatusGatewayTimeout, "Speech upstream timed out")
			return
		}
		fail(c, http.StatusBadGateway, "Speech upstream unavailable")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		forwardError(c, resp, b)
		return
	}

	buf := make([]byte, 32<<10)
	firstN, firstErr := readFirstNonEmpty(resp.Body, buf)
	if firstN == 0 {
		if firstErr == io.EOF {
			b.result = rejected
		}
		fail(c, http.StatusBadGateway, "Empty or interrupted speech response")
		return
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	isStream := streamRequested || mediaType == "audio/pcm" || mediaType == "text/event-stream" || resp.ContentLength < 0
	b.info.IsStream = isStream
	b.result = charge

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

	if err := streamRemaining(resp.Body, c.Writer, buf, firstN, firstErr); err != nil {
		logger.LogWarn(c, common.LogText("Verse direct speech stream interrupted"))
	}
}

func readFirstNonEmpty(body io.Reader, buf []byte) (int, error) {
	for {
		n, err := body.Read(buf)
		if n > 0 || err != nil {
			return n, err
		}
	}
}

func streamRemaining(body io.Reader, w interface {
	io.Writer
	http.Flusher
}, buf []byte, firstN int, firstErr error) error {
	n, err := firstN, firstErr
	for {
		if n > 0 {
			written, writeErr := w.Write(buf[:n])
			if writeErr != nil {
				return writeErr
			}
			if written != n {
				return io.ErrShortWrite
			}
			w.Flush()
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		n, err = body.Read(buf)
	}
}

func forwardError(c *gin.Context, r *http.Response, b *bill) {
	const capBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(r.Body, capBytes+1))
	if err == nil && r.StatusCode >= 400 && r.StatusCode != http.StatusBadGateway && r.StatusCode != http.StatusGatewayTimeout {
		b.result = rejected
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		c.Header("Content-Type", ct)
	}
	if upstreamID := safeRequestID(r.Header.Get("X-Request-ID")); upstreamID != "" {
		c.Header("X-Request-ID", upstreamID)
	}
	c.Header("Cache-Control", "no-store")
	c.Status(r.StatusCode)
	_, _ = c.Writer.Write(data)
	if len(data) > capBytes {
		_, _ = io.Copy(c.Writer, r.Body)
	}
}
