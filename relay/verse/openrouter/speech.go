package openrouter

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// One connection per operation. No environment proxy, redirect, replayable body
// or reused connection on which the HTTP transport could retry a POST.
var transport = &http.Transport{
	DisableKeepAlives: true, DisableCompression: true, ResponseHeaderTimeout: 310 * time.Second,
	DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := net.Dialer{Timeout: 10 * time.Second}
		conn, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return idleConn{conn}, nil
	},
}

type idleConn struct{ net.Conn }

func (c idleConn) Read(b []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(310 * time.Second)); err != nil {
		return 0, err
	}
	return c.Conn.Read(b)
}

var invalidBody = errors.New("invalid speech request")

func requestText(body []byte, id string, needText bool) (string, error) {
	if !utf8.Valid(body) || !gjson.ValidBytes(body) {
		return "", invalidBody
	}
	obj := gjson.ParseBytes(body)
	if !obj.IsObject() {
		return "", invalidBody
	}
	seen := make(map[string]bool)
	var input gjson.Result
	valid := true
	obj.ForEach(func(key, val gjson.Result) bool {
		name := key.String()
		if seen[name] {
			valid = false
			return false
		}
		seen[name] = true
		switch strings.ToLower(name) {
		case "model":
			valid = name == "model" && val.Type == gjson.String && val.Str == id && validID(id)
		case "input":
			input = val
			valid = name == "input"
		}
		return valid
	})
	if !valid || !seen["model"] {
		return "", invalidBody
	}
	if !input.IsArray() {
		if !needText {
			return "", nil
		}
		if input.Type != gjson.String || input.Str == "" {
			return "", invalidBody
		}
		return input.Str, nil
	}
	var text strings.Builder
	input.ForEach(func(_, seg gjson.Result) bool {
		found := false
		seg.ForEach(func(k, v gjson.Result) bool {
			if !strings.EqualFold(k.String(), "text") {
				return true
			}
			if found || k.String() != "text" || needText && v.Type != gjson.String {
				valid = false
				return false
			}
			found = true
			if needText {
				text.WriteString(v.Str)
			}
			return true
		})
		valid = valid && (!needText || seg.IsObject() && found)
		return valid
	})
	if !valid || needText && text.Len() == 0 {
		return "", invalidBody
	}
	return text.String(), nil
}

func Speech(c *gin.Context) {
	a := authorize(c)
	if a == nil {
		return
	}
	if c.GetInt("channel_id") != a.channel.Id || c.GetInt("channel_type") != constant.ChannelTypeOpenRouter || c.GetString("base_url") != egress {
		logger.LogWarn(c, common.LogText("Verse selected channel mismatch"))
		fail(c, 503, "Channel unavailable")
		return
	}
	id := c.GetString("original_model")
	if !a.allows(c, id) {
		fail(c, 403, "Speech model unavailable")
		return
	}
	typ, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || typ != "application/json" {
		fail(c, 415, "Expected application/json")
		return
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		fail(c, 400, "Missing body")
		return
	}
	body, err := storage.Bytes()
	if err != nil {
		fail(c, 400, "Unreadable body")
		return
	}
	rate := a.rates[id]
	text, err := requestText(body, id, rate.prompt.IsPositive())
	if err != nil {
		fail(c, 400, invalidBody.Error())
		return
	}

	var connected atomic.Bool
	ctx := httptrace.WithClientTrace(c.Request.Context(), &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, a.channel.GetBaseURL()+speechPath, bytes.NewReader(body))
	if err != nil {
		fail(c, 503, "Invalid speech route")
		return
	}
	r.GetBody = nil
	r.Header.Set("Content-Type", "application/json")
	if accept := c.GetHeader("Accept"); accept != "" {
		r.Header.Set("Accept", accept)
	}
	b := reserve(c, rate.quote(text, id))
	if b == nil {
		return
	}
	defer b.finish(c)
	b.result = uncertain
	resp, err := transport.RoundTrip(r)
	if err != nil {
		if !connected.Load() {
			b.result = unsent
		}
		fail(c, 502, "Speech upstream unavailable")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		forwardFailure(c, resp, b)
		return
	}
	if ids := resp.Header.Values("X-Generation-Id"); len(ids) == 1 && generationID.MatchString(ids[0]) {
		c.Set(common.UpstreamRequestIdKey, ids[0])
		c.Header("X-Generation-Id", ids[0])
	}
	b.info.IsStream = strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	c.Header("Content-Type", resp.Header.Get("Content-Type"))
	if mediaType := resp.Header.Get("X-Audio-Media-Type"); mediaType != "" {
		c.Header("X-Audio-Media-Type", mediaType)
	}
	if disposition := resp.Header.Get("Content-Disposition"); disposition != "" {
		c.Header("Content-Disposition", disposition)
	}
	c.Status(resp.StatusCode)
	err = stream(resp.Body, c.Writer, b)
	if err != nil {
		logger.LogWarn(c, common.LogText("Verse speech stream interrupted"))
	}
	if b.result != charge && ctx.Err() == nil {
		c.Writer.Header().Del("X-Generation-Id")
		c.Writer.Header().Del("Content-Type")
		c.Writer.Header().Del("X-Audio-Media-Type")
		c.Writer.Header().Del("Content-Disposition")
		fail(c, 502, "Empty or interrupted speech response")
	}
}

func stream(body io.Reader, w interface {
	io.Writer
	http.Flusher
}, b *bill) error {
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			b.result = charge
			written, e := w.Write(buf[:n])
			if e != nil {
				return e
			}
			if written != n {
				return io.ErrShortWrite
			}
			w.Flush()
		}
		if err == io.EOF {
			if b.result != charge {
				b.result = rejected
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func forwardFailure(c *gin.Context, r *http.Response, b *bill) {
	// Require the provider's explicit error envelope. Proxy status alone
	// cannot distinguish a rejection from a lost response.
	const capBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(r.Body, capBytes+1))
	var reply struct {
		Error struct {
			Code    int
			Message string
		}
	}
	if err == nil && len(data) <= capBytes && r.StatusCode >= 400 &&
		r.StatusCode != 502 && r.StatusCode != 504 && len(r.Header.Values("X-Generation-Id")) == 0 &&
		common.Unmarshal(data, &reply) == nil &&
		reply.Error.Code == r.StatusCode && reply.Error.Message != "" {
		b.result = rejected
	}
	c.Header("Content-Type", r.Header.Get("Content-Type"))
	if retryAfter := r.Header.Get("Retry-After"); retryAfter != "" {
		c.Header("Retry-After", retryAfter)
	}
	c.Status(r.StatusCode)
	_, _ = c.Writer.Write(data)
	if len(data) > capBytes {
		_, _ = io.Copy(c.Writer, r.Body)
	}
}
