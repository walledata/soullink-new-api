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
	"time"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

const (
	alignRequestTimeout = 125 * time.Second
	maxAlignRespBytes   = 4 << 20
)

func Align(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	if !Managed(c) {
		fail(c, http.StatusForbidden, "Alignment model unavailable")
		return
	}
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
	upstreamBody, _, err := rewriteJSONModel(rawBody, tgt.originModel, tgt.upstreamModel)
	if err != nil {
		fail(c, http.StatusBadRequest, invalidJSONBody.Error())
		return
	}

	b := reserve(c, info, alignPath)
	if b == nil {
		return
	}
	defer b.finish(c)

	ctx, cancel := context.WithTimeout(c.Request.Context(), alignRequestTimeout)
	defer cancel()

	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	endpoint := alignUpstreamURL(tgt.baseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(upstreamBody))
	if err != nil {
		b.result = unsent
		fail(c, http.StatusServiceUnavailable, "Invalid alignment route")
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
			fail(c, http.StatusGatewayTimeout, "Alignment upstream timed out")
			return
		}
		fail(c, http.StatusBadGateway, "Alignment upstream unavailable")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		forwardError(c, resp, b)
		return
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAlignRespBytes+1))
	if err != nil {
		fail(c, http.StatusBadGateway, "Alignment upstream response interrupted")
		return
	}
	if len(data) == 0 || len(data) > maxAlignRespBytes {
		b.result = rejected
		fail(c, http.StatusBadGateway, "Invalid alignment upstream response")
		return
	}

	b.info.IsStream = false
	b.result = charge

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		c.Header("Content-Type", ct)
	} else {
		c.Header("Content-Type", "application/json; charset=utf-8")
	}
	if upstreamID := safeRequestID(resp.Header.Get("X-Request-ID")); upstreamID != "" {
		c.Header("X-Request-ID", upstreamID)
	}
	c.Header("Cache-Control", "no-store")
	c.Status(resp.StatusCode)
	_, _ = c.Writer.Write(data)
}
