package direct

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	ModelPrefix  = "soullink-direct/"
	MaxBodyBytes = 25 << 20
	speechPath   = "/v1/audio/speech"
	alignPath    = "/v1/audio/alignments"
	billingMode  = "verse_direct_per_call"
)

type capability uint8

const (
	capabilitySpeech capability = iota + 1
	capabilityAlign
)

var (
	originModelPattern   = regexp.MustCompile(`^soullink-direct/[A-Za-z0-9._:-]+$`)
	upstreamModelPattern = regexp.MustCompile(`^[A-Za-z0-9._:/-]+$`)
	safeRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	invalidJSONBody      = errors.New("invalid request JSON body")
	errInvalidChannelPin = errors.New("invalid VERSE_SOULLINK_DIRECT_CHANNEL_IDS")
)

// One fresh connection per operation. No environment proxy, redirect, replayable
// body or reused connection on which the HTTP transport could silently retry a POST.
var transport = &http.Transport{
	DisableKeepAlives:     true,
	DisableCompression:    true,
	ResponseHeaderTimeout: 310 * time.Second,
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

func fail(c *gin.Context, status int, msg string) {
	c.AbortWithStatusJSON(status, gin.H{
		"error": gin.H{
			"message": i18n.T(c, msg),
			"type":    "direct_voice_error",
		},
	})
}

// pinnedChannelIDs parses optional VERSE_SOULLINK_DIRECT_CHANNEL_IDS.
// Returns (nil, nil) when unpinned, (set, nil) when pinned, and (nil, err) on malformed config.
func pinnedChannelIDs() (map[int]bool, error) {
	raw := strings.TrimSpace(os.Getenv("VERSE_SOULLINK_DIRECT_CHANNEL_IDS"))
	if raw == "" {
		return nil, nil
	}
	ids := make(map[int]bool)
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		id, err := strconv.Atoi(part)
		if err != nil || id < 1 {
			return nil, errInvalidChannelPin
		}
		ids[id] = true
	}
	if len(ids) == 0 {
		return nil, errInvalidChannelPin
	}
	return ids, nil
}

// Managed reports whether the already-distributed request targets a
// soullink-direct/ model. Optional VERSE_SOULLINK_DIRECT_CHANNEL_IDS acts as an
// additional allowlist check inside resolveTarget, never hijacking unrelated models.
func Managed(c *gin.Context) bool {
	return strings.HasPrefix(c.GetString("original_model"), ModelPrefix)
}

type target struct {
	baseURL       string
	apiKey        string
	originModel   string
	upstreamModel string
}

type preparedRequest struct {
	info            *relaycommon.RelayInfo
	target          *target
	upstreamBody    []byte
	streamRequested bool
	bill            *bill
}

func validOriginModel(id string) bool {
	return len(id) <= 128 && originModelPattern.MatchString(id) &&
		!strings.Contains(id, "..") && !strings.HasSuffix(id, "/.")
}

func validUpstreamModel(id string) bool {
	return len(id) > 0 && len(id) <= 128 && upstreamModelPattern.MatchString(id) &&
		!strings.HasPrefix(id, ModelPrefix) && !strings.HasPrefix(id, "/") &&
		!strings.HasSuffix(id, "/") && !strings.Contains(id, "..")
}

// allowsCapability prevents cross-capability abuse (for example calling
// /v1/audio/alignments with a TTS or ASR model token, or calling /v1/audio/speech
// with an ASR or aligner model).
func allowsCapability(cap capability, upstreamModel string) bool {
	lower := strings.ToLower(upstreamModel)
	isAligner := strings.Contains(lower, "align")
	isASR := strings.Contains(lower, "asr") || strings.Contains(lower, "whisper")
	switch cap {
	case capabilityAlign:
		return isAligner && !isASR
	case capabilitySpeech:
		return !isAligner && !isASR
	default:
		return false
	}
}

func validDirectBaseURL(raw string) (string, bool) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n?#") {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", false
	}
	if strings.EqualFold(u.Hostname(), "caddy") {
		return "", false
	}
	switch u.Scheme {
	case "https":
		return trimmed, true
	case "http":
		host := strings.ToLower(u.Hostname())
		if host == "127.0.0.1" || host == "localhost" || host == "::1" {
			return trimmed, true
		}
		return "", false
	default:
		return "", false
	}
}

func validAPIKey(key string) bool {
	if len(key) < 1 || len(key) > 1024 {
		return false
	}
	for _, r := range key {
		if r < '!' || r > '~' {
			return false
		}
	}
	return true
}

func safeRequestID(raw string) string {
	v := strings.TrimSpace(raw)
	if safeRequestIDPattern.MatchString(v) {
		return v
	}
	return ""
}

func isTimeout(ctx context.Context, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// verifyAccess re-checks token model limits and pinned channel constraints.
// middleware.Distribute skips TokenModelLimitAllows and ability checks when an
// admin channel pin (sk-<key>-<channel_id>) is used, so we enforce them here.
func verifyAccess(c *gin.Context, info *relaycommon.RelayInfo) (int, string) {
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		limit, ok := common.GetContextKeyType[map[string]bool](c, constant.ContextKeyTokenModelLimit)
		if !ok || !middleware.TokenModelLimitAllows(limit, info.OriginModelName) {
			return http.StatusForbidden, "Direct voice model not allowed for token"
		}
	}
	pin, pinned, conflicts := service.GetChannelConstraints(c).ResolvedPin()
	if len(conflicts) > 0 || (pinned && pin.ChannelId != info.ChannelId) {
		return http.StatusForbidden, "Channel not allowed"
	}
	if pinned {
		group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
		if selected := c.GetString("auto_group"); selected != "" {
			group = selected
		}
		var allowed bool
		if group == "auto" {
			groups := service.GetRequestAutoGroups(c, common.GetContextKeyString(c, constant.ContextKeyUserGroup))
			allowed = model.IsChannelEnabledForAnyGroupModel(groups, info.OriginModelName, info.ChannelId)
		} else {
			allowed = model.IsChannelEnabledForGroupModel(group, info.OriginModelName, info.ChannelId)
		}
		if !allowed {
			return http.StatusForbidden, "Direct voice model unavailable on pinned channel"
		}
	}
	return 0, ""
}

func resolveTarget(c *gin.Context, info *relaycommon.RelayInfo, cap capability) (*target, int, string) {
	origin := strings.TrimSpace(info.OriginModelName)
	if !validOriginModel(origin) {
		return nil, http.StatusForbidden, "Direct voice model unavailable"
	}
	if status, msg := verifyAccess(c, info); status != 0 {
		return nil, status, msg
	}
	ids, err := pinnedChannelIDs()
	if err != nil {
		logger.LogWarn(c, common.LogText("Verse direct invalid VERSE_SOULLINK_DIRECT_CHANNEL_IDS"))
		return nil, http.StatusServiceUnavailable, "Channel unavailable"
	}
	if ids != nil && !ids[info.ChannelId] {
		logger.LogWarn(c, common.LogText("Verse direct selected channel mismatch"))
		return nil, http.StatusServiceUnavailable, "Channel unavailable"
	}
	if info.ChannelType != constant.ChannelTypeOpenAI {
		logger.LogWarn(c, common.LogText("Verse direct requires OpenAI channel type"))
		return nil, http.StatusServiceUnavailable, "Channel unavailable"
	}
	baseURL, ok := validDirectBaseURL(info.ChannelBaseUrl)
	if !ok {
		logger.LogWarn(c, common.LogText("Verse direct invalid channel base_url"))
		return nil, http.StatusServiceUnavailable, "Channel unavailable"
	}
	apiKey := strings.TrimSpace(info.ApiKey)
	if !validAPIKey(apiKey) {
		logger.LogWarn(c, common.LogText("Verse direct missing channel api key"))
		return nil, http.StatusServiceUnavailable, "Channel unavailable"
	}
	if err := helper.ModelMappedHelper(c, info, nil); err != nil {
		logger.LogWarn(c, common.LogText("Verse direct model_mapping invalid: %s", err.Error()))
		return nil, http.StatusServiceUnavailable, "Channel model mapping invalid"
	}
	if !info.IsModelMapped || !validUpstreamModel(info.UpstreamModelName) {
		logger.LogWarn(c, common.LogText("Verse direct requires model_mapping without soullink-direct/ prefix"))
		return nil, http.StatusServiceUnavailable, "Channel model mapping required"
	}
	if !allowsCapability(cap, info.UpstreamModelName) {
		return nil, http.StatusForbidden, "Model is not permitted for this endpoint"
	}
	return &target{
		baseURL:       baseURL,
		apiKey:        apiKey,
		originModel:   origin,
		upstreamModel: info.UpstreamModelName,
	}, 0, ""
}

// prepareRequest validates content type, channel/model authorization, JSON model
// rewriting and explicit per-call billing reservation for both Speech and Align.
func prepareRequest(c *gin.Context, requestPath string, cap capability) *preparedRequest {
	c.Header("Cache-Control", "private, no-store")
	if !Managed(c) {
		fail(c, http.StatusForbidden, "Direct voice model unavailable")
		return nil
	}
	typ, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || typ != "application/json" {
		fail(c, http.StatusUnsupportedMediaType, "Expected application/json")
		return nil
	}

	info := relaycommon.GenRelayInfoOpenAIAudio(c, nil)
	info.InitChannelMeta(c)

	tgt, status, msg := resolveTarget(c, info, cap)
	if tgt == nil {
		fail(c, status, msg)
		return nil
	}

	storage, err := common.GetBodyStorage(c)
	if err != nil {
		fail(c, http.StatusBadRequest, "Missing body")
		return nil
	}
	rawBody, err := storage.Bytes()
	if err != nil {
		fail(c, http.StatusBadRequest, "Unreadable body")
		return nil
	}
	upstreamBody, streamRequested, err := rewriteJSONModel(rawBody, tgt.originModel, tgt.upstreamModel)
	if err != nil {
		fail(c, http.StatusBadRequest, invalidJSONBody.Error())
		return nil
	}

	b := reserve(c, info, requestPath)
	if b == nil {
		return nil
	}
	return &preparedRequest{
		info:            info,
		target:          tgt,
		upstreamBody:    upstreamBody,
		streamRequested: streamRequested,
		bill:            b,
	}
}

func newUpstreamRequest(ctx context.Context, c *gin.Context, endpoint string, p *preparedRequest) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(p.upstreamBody))
	if err != nil {
		return nil, err
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.target.apiKey)
	if accept := c.GetHeader("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	}
	if reqID := safeRequestID(c.GetHeader("X-Request-ID")); reqID != "" {
		req.Header.Set("X-Request-ID", reqID)
	}
	return req, nil
}

// forwardError copies up to 1 MiB of an upstream non-2xx error body verbatim.
// Pre-consumed quota is refunded by bill.finish because bill.charged stays false.
func forwardError(c *gin.Context, r *http.Response) {
	const capBytes = 1 << 20
	data, _ := io.ReadAll(io.LimitReader(r.Body, capBytes))
	if ct := r.Header.Get("Content-Type"); ct != "" {
		c.Header("Content-Type", ct)
	}
	if upstreamID := safeRequestID(r.Header.Get("X-Request-ID")); upstreamID != "" {
		c.Header("X-Request-ID", upstreamID)
	}
	c.Header("Cache-Control", "no-store")
	c.Status(r.StatusCode)
	_, _ = c.Writer.Write(data)
}

// rewriteJSONModel validates that body is a UTF-8 JSON object with a single
// top-level "model" string matching expectedOrigin, and rewrites ONLY that
// field to upstreamModel while keeping all other keys and bytes verbatim.
func rewriteJSONModel(body []byte, expectedOrigin, upstreamModel string) ([]byte, bool, error) {
	if !utf8.Valid(body) || !gjson.ValidBytes(body) {
		return nil, false, invalidJSONBody
	}
	obj := gjson.ParseBytes(body)
	if !obj.IsObject() {
		return nil, false, invalidJSONBody
	}
	seen := make(map[string]bool)
	seenModel := false
	streamRequested := false
	valid := true
	obj.ForEach(func(key, val gjson.Result) bool {
		name := key.String()
		if seen[name] {
			valid = false
			return false
		}
		seen[name] = true
		if strings.EqualFold(name, "model") {
			if seenModel || name != "model" || val.Type != gjson.String || val.Str != expectedOrigin {
				valid = false
				return false
			}
			seenModel = true
		}
		if name == "stream" && val.Type == gjson.True {
			streamRequested = true
		}
		return true
	})
	if !valid || !seenModel {
		return nil, false, invalidJSONBody
	}
	rewritten, err := sjson.SetBytes(bytes.Clone(body), "model", upstreamModel)
	if err != nil {
		return nil, false, err
	}
	if !gjson.ValidBytes(rewritten) || gjson.GetBytes(rewritten, "model").Str != upstreamModel {
		return nil, false, invalidJSONBody
	}
	return rewritten, streamRequested, nil
}

func speechUpstreamURL(baseURL, upstreamModel string) string {
	if upstreamModel == "drama3" {
		if strings.HasSuffix(baseURL, "/drama3/speech") {
			return baseURL
		}
		if strings.HasSuffix(baseURL, "/drama3") {
			return baseURL + "/speech"
		}
		return baseURL + "/drama3/speech"
	}
	if strings.HasSuffix(baseURL, "/v1/audio/speech") {
		return baseURL
	}
	if strings.HasSuffix(baseURL, "/v1") {
		return baseURL + "/audio/speech"
	}
	return baseURL + "/v1/audio/speech"
}

func alignUpstreamURL(baseURL string) string {
	if strings.HasSuffix(baseURL, "/align") {
		return baseURL
	}
	return baseURL + "/align"
}
