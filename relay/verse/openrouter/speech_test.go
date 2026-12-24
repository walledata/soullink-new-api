package openrouter

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type firstRead struct {
	payload string
	err     error
	zero    bool
}

func (r *firstRead) Read(p []byte) (int, error) {
	if r.zero {
		r.zero = false
		return 0, nil
	}
	return copy(p, r.payload), r.err
}

type brokenWriter struct {
	bill *bill
	t    *testing.T
}

func (w brokenWriter) Write([]byte) (int, error) {
	assert.Equal(w.t, charge, w.bill.result)
	return 0, io.ErrClosedPipe
}

func (brokenWriter) Flush() {}

func TestChargeBeforeWrite(t *testing.T) {
	for _, end := range []error{io.EOF, io.ErrUnexpectedEOF} {
		for _, data := range []string{"", ": heart\n\n", "audio"} {
			w := httptest.NewRecorder()
			b := &bill{result: uncertain}
			err := stream(&firstRead{data, end, true}, w, b)
			want := charge
			if data == "" {
				want = uncertain
				if end == io.EOF {
					want = rejected
				}
			}
			assert.Equal(t, want, b.result)
			assert.Equal(t, data, w.Body.String())
			assert.Equal(t, end != io.EOF, err != nil)
		}
	}
	b := &bill{}
	require.Error(t, stream(&firstRead{"x", io.EOF, false}, brokenWriter{b, t}, b))
	assert.Equal(t, charge, b.result)
}

func TestErrorProvenance(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body       string
		retryAfter string
		want       outcome
	}{
		{429, `{"error":{"code":429,"message":"rate limited"}}`, "30", rejected},
		{500, `{"error":{"code":500,"message":"refused"}}`, "", rejected},
		{500, "proxy error", "", uncertain},
		{504, `{"error":{"code":504,"message":"timeout"}}`, "5", uncertain},
		{307, "redirect", "", uncertain},
	} {
		source := httptest.NewRecorder()
		source.Header().Set("Content-Type", "application/json")
		source.Header().Set("X-Audio-Media-Type", "audio/mpeg")
		source.Header().Set("Set-Cookie", "sid=fixture")
		if tc.retryAfter != "" {
			source.Header().Set("Retry-After", tc.retryAfter)
		}
		source.WriteHeader(tc.status)
		source.WriteString(tc.body)
		out := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(out)
		b := &bill{result: uncertain}
		forwardFailure(c, source.Result(), b)
		assert.Equal(t, tc.want, b.result)
		assert.Equal(t, tc.body, out.Body.String())
		assert.Equal(t, tc.status, out.Code)
		assert.Equal(t, "application/json", out.Header().Get("Content-Type"))
		assert.Equal(t, tc.retryAfter, out.Header().Get("Retry-After"))
		assert.Empty(t, out.Header().Values("X-Audio-Media-Type"))
		assert.Empty(t, out.Header().Values("Set-Cookie"))
	}
}

func TestSpeechResponseHeadersAndFallbackCleanup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())

	origRedis := common.RedisEnabled
	origMemCache := common.MemoryCacheEnabled
	origExport := common.DataExportEnabled
	origBatch := common.BatchUpdateEnabled
	origLogConsume := common.LogConsumeEnabled
	origQuotaRemind := common.QuotaRemindEnabled
	origPrimary := model.DB
	origLogs := model.LOG_DB
	origDial := transport.DialContext
	origCatalogPath := catalogFile.path
	origCatalogFile := catalogFile.file
	origCatalogPinned := catalogFile.pinned
	origCatalogLast := catalogFile.last

	t.Cleanup(func() {
		common.RedisEnabled = origRedis
		common.DataExportEnabled = origExport
		common.BatchUpdateEnabled = origBatch
		common.LogConsumeEnabled = origLogConsume
		common.QuotaRemindEnabled = origQuotaRemind
		model.DB = origPrimary
		model.LOG_DB = origLogs
		common.MemoryCacheEnabled = false
		model.InitChannelCache()
		common.MemoryCacheEnabled = origMemCache
		transport.DialContext = origDial
		catalogFile.mu.Lock()
		if catalogFile.pinned != nil && catalogFile.pinned != origCatalogPinned {
			_ = catalogFile.pinned.Close()
		}
		catalogFile.path = origCatalogPath
		catalogFile.file = origCatalogFile
		catalogFile.pinned = origCatalogPinned
		catalogFile.last = origCatalogLast
		catalogFile.mu.Unlock()
	})

	common.RedisEnabled = false
	common.MemoryCacheEnabled = true
	common.DataExportEnabled = false
	common.BatchUpdateEnabled = false
	common.LogConsumeEnabled = true
	common.QuotaRemindEnabled = false

	for _, target := range []**gorm.DB{&model.DB, &model.LOG_DB} {
		db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		require.NoError(t, err)
		*target = db
		sqlDB, err := db.DB()
		require.NoError(t, err)
		t.Cleanup(func() { _ = sqlDB.Close() })
		sqlDB.SetMaxOpenConns(1)
	}
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Ability{}, &model.UserSubscription{}))
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
	baseURL := egress
	require.NoError(t, model.DB.Create(&model.User{Id: 1, Username: "tester", Quota: 50000, Group: "default"}).Error)
	require.NoError(t, model.DB.Create(&model.Token{Id: 7, UserId: 1, Key: "fixture-tok", Name: "speech-tok", RemainQuota: 50000, Group: "default"}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 1, Name: "openrouter", Type: constant.ChannelTypeOpenRouter, Status: common.ChannelStatusEnabled, BaseURL: &baseURL, Models: "vendor/voice", Group: "default"}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "vendor/voice", ChannelId: 1, Enabled: true}).Error)
	model.InitChannelCache()

	catalogPath := filepath.Join(t.TempDir(), "speech.json")
	catalogJSON := `{"speech":{"data":[{"id":"vendor/voice","output_modalities":[{"type":"speech"}]}]},"prices":{"total_count":1,"data":[{"id":"vendor/voice","pricing":{"prompt":"0.0001","completion":"0"}}]}}`
	require.NoError(t, os.WriteFile(catalogPath, []byte(catalogJSON), 0o600))
	catalogFile.mu.Lock()
	catalogFile.path = catalogPath
	catalogFile.file = nil
	catalogFile.pinned = nil
	catalogFile.last = nil
	catalogFile.mu.Unlock()
	t.Setenv("VERSE_OPENROUTER_CHANNEL_ID", "1")

	var mode string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "sse_ok":
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("X-Generation-Id", "gen-speech123")
			w.Header().Set("X-Audio-Media-Type", "audio/mpeg")
			w.Header().Set("Content-Disposition", `attachment; filename="speech.mp3"`)
			w.Header().Set("X-Internal-Secret", "drop-me")
			w.Header().Set("Set-Cookie", "sid=drop-me")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: audio\n\n"))
		case "empty_200":
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Header().Set("X-Generation-Id", "gen-empty123")
			w.Header().Set("X-Audio-Media-Type", "audio/mpeg")
			w.Header().Set("Content-Disposition", `attachment; filename="speech.mp3"`)
			w.WriteHeader(http.StatusOK)
		case "interrupted_before_first_byte":
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\n" +
				"Content-Type: audio/mpeg\r\n" +
				"Content-Length: 16\r\n" +
				"X-Generation-Id: gen-cut123\r\n" +
				"X-Audio-Media-Type: audio/mpeg\r\n" +
				"Content-Disposition: attachment; filename=\"speech.mp3\"\r\n\r\n")
			_ = rw.Flush()
			_ = conn.Close()
		case "rate_limited_429":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "42")
			w.Header().Set("X-Audio-Media-Type", "audio/mpeg")
			w.Header().Set("Set-Cookie", "sid=drop-me")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"message":"rate limited"}}`))
		}
	}))
	defer upstream.Close()

	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}

	reqDone := make(chan struct{}, 1)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		defer func() { reqDone <- struct{}{} }()
		c.Set("id", 1)
		c.Set("token_id", 7)
		c.Set("token_name", "speech-tok")
		c.Set("token_key", "fixture-tok")
		c.Set("token_unlimited_quota", false)
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserQuota, 50000)
		common.SetContextKey(c, constant.ContextKeyRequestStartTime, time.Now())
		c.Set(common.RequestIdKey, "req-speech-hdr")
		c.Set("original_model", "vendor/voice")
		c.Set("channel_id", 1)
		c.Set("channel_type", constant.ChannelTypeOpenRouter)
		c.Set("base_url", egress)
		c.Next()
	})
	engine.POST(speechPath, Speech)
	gateway := httptest.NewServer(engine)
	defer gateway.Close()

	postSpeech := func(t *testing.T) (*http.Response, string) {
		t.Helper()
		resp, err := http.Post(gateway.URL+speechPath, "application/json", bytes.NewBufferString(`{"model":"vendor/voice","input":"hi"}`))
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		<-reqDone
		return resp, string(body)
	}

	t.Run("2xx forwards audio headers and drops non-whitelisted", func(t *testing.T) {
		mode = "sse_ok"
		resp, body := postSpeech(t)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "text/event-stream; charset=utf-8", resp.Header.Get("Content-Type"))
		assert.Equal(t, "gen-speech123", resp.Header.Get("X-Generation-Id"))
		assert.Equal(t, "audio/mpeg", resp.Header.Get("X-Audio-Media-Type"))
		assert.Equal(t, `attachment; filename="speech.mp3"`, resp.Header.Get("Content-Disposition"))
		assert.Empty(t, resp.Header.Values("X-Internal-Secret"))
		assert.Empty(t, resp.Header.Values("Set-Cookie"))
		assert.Equal(t, "data: audio\n\n", body)
	})

	t.Run("empty 200 clears headers on 502 fallback and refunds", func(t *testing.T) {
		var before model.User
		require.NoError(t, model.DB.First(&before, 1).Error)

		mode = "empty_200"
		resp, body := postSpeech(t)
		assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Content-Type"), "application/json")
		assert.Empty(t, resp.Header.Values("X-Generation-Id"))
		assert.Empty(t, resp.Header.Values("X-Audio-Media-Type"))
		assert.Empty(t, resp.Header.Values("Content-Disposition"))
		assert.Contains(t, body, `"speech_error"`)

		require.Eventually(t, func() bool {
			var u model.User
			var tok model.Token
			return model.DB.First(&u, 1).Error == nil &&
				model.DB.First(&tok, 7).Error == nil &&
				u.Quota == before.Quota &&
				tok.RemainQuota == before.Quota
		}, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("interrupted before first byte clears headers on 502 fallback", func(t *testing.T) {
		mode = "interrupted_before_first_byte"
		resp, body := postSpeech(t)
		assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Content-Type"), "application/json")
		assert.Empty(t, resp.Header.Values("X-Generation-Id"))
		assert.Empty(t, resp.Header.Values("X-Audio-Media-Type"))
		assert.Empty(t, resp.Header.Values("Content-Disposition"))
		assert.Contains(t, body, `"speech_error"`)
	})

	t.Run("failure forwards Retry-After and refunds", func(t *testing.T) {
		var before model.User
		require.NoError(t, model.DB.First(&before, 1).Error)

		mode = "rate_limited_429"
		resp, body := postSpeech(t)
		assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
		assert.Equal(t, "42", resp.Header.Get("Retry-After"))
		assert.Empty(t, resp.Header.Values("X-Audio-Media-Type"))
		assert.Empty(t, resp.Header.Values("Set-Cookie"))
		assert.JSONEq(t, `{"error":{"code":429,"message":"rate limited"}}`, body)

		require.Eventually(t, func() bool {
			var u model.User
			var tok model.Token
			return model.DB.First(&u, 1).Error == nil &&
				model.DB.First(&tok, 7).Error == nil &&
				u.Quota == before.Quota &&
				tok.RemainQuota == before.Quota
		}, 2*time.Second, 10*time.Millisecond)
	})
}
