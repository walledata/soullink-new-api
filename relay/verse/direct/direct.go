package direct

import (
	"bytes"
	"context"
	"errors"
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
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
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

var (
	originModelPattern   = regexp.MustCompile(`^soullink-direct/[A-Za-z0-9._:-]+$`)
	upstreamModelPattern = regexp.MustCompile(`^[A-Za-z0-9._:/-]+$`)
	safeRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	invalidJSONBody      = errors.New("invalid request JSON body")
)

// One fresh connection per operation. No environment proxy, redirect, replayable
// body or reused connection on which the HTTP transport could silently retry a POST.
var defaultTransport http.RoundTripper = &http.Transport{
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

var transport = defaultTransport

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

func pinnedChannelIDs() (map[int]bool, bool, bool) {
	raw := strings.TrimSpace(os.Getenv("VERSE_SOULLINK_DIRECT_CHANNEL_IDS"))
	if raw == "" {
		return nil, false, true
	}
	ids := make(map[int]bool)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		id, err := strconv.Atoi(part)
		if err != nil || id < 1 {
			return nil, true, false
		}
		ids[id] = true
	}
	return ids, true, len(ids) > 0
}

// Managed reports whether the already-distributed request targets a
// soullink-direct voice model or pinned soullink-direct channel.
func Managed(c *gin.Context) bool {
	if strings.HasPrefix(c.GetString("original_model"), ModelPrefix) {
		return true
	}
	ids, pinned, valid := pinnedChannelIDs()
	return pinned && valid && ids[c.GetInt("channel_id")]
}

type target struct {
	baseURL       string
	apiKey        string
	originModel   string
	upstreamModel string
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

func resolveTarget(c *gin.Context, info *relaycommon.RelayInfo) (*target, int, string) {
	origin := strings.TrimSpace(info.OriginModelName)
	if !validOriginModel(origin) {
		return nil, http.StatusForbidden, "Direct voice model unavailable"
	}
	if ids, pinned, valid := pinnedChannelIDs(); pinned {
		if !valid || !ids[info.ChannelId] {
			logger.LogWarn(c, common.LogText("Verse direct selected channel mismatch"))
			return nil, http.StatusServiceUnavailable, "Channel unavailable"
		}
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
	return &target{
		baseURL:       baseURL,
		apiKey:        apiKey,
		originModel:   origin,
		upstreamModel: info.UpstreamModelName,
	}, 0, ""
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
