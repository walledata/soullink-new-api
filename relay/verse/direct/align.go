package direct

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	alignRequestTimeout = 125 * time.Second
	maxAlignRespBytes   = 4 << 20
)

func Align(c *gin.Context) {
	p := prepareRequest(c, alignPath, capabilityAlign)
	if p == nil {
		return
	}
	defer p.bill.finish(c)

	ctx, cancel := context.WithTimeout(c.Request.Context(), alignRequestTimeout)
	defer cancel()

	endpoint := alignUpstreamURL(p.target.baseURL)
	req, err := newUpstreamRequest(ctx, c, endpoint, p)
	if err != nil {
		fail(c, http.StatusServiceUnavailable, "Invalid alignment route")
		return
	}

	resp, err := transport.RoundTrip(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fail(c, http.StatusGatewayTimeout, "Alignment upstream timed out")
			return
		}
		fail(c, http.StatusBadGateway, "Alignment upstream unavailable")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		forwardError(c, resp)
		return
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAlignRespBytes+1))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fail(c, http.StatusGatewayTimeout, "Alignment upstream timed out")
			return
		}
		fail(c, http.StatusBadGateway, "Alignment upstream response interrupted")
		return
	}
	if len(data) == 0 || len(data) > maxAlignRespBytes {
		fail(c, http.StatusBadGateway, "Invalid alignment upstream response")
		return
	}

	p.bill.info.IsStream = false
	p.bill.charged = true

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
