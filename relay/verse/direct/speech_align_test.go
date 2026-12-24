package direct

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupBillingFixture(t *testing.T, modelPrices string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())

	origRedis := common.RedisEnabled
	origPrimary := model.DB
	origLogs := model.LOG_DB
	origExport := common.DataExportEnabled
	origBatch := common.BatchUpdateEnabled
	origLogConsume := common.LogConsumeEnabled
	origQuotaRemind := common.QuotaRemindEnabled
	origPrices := ratio_setting.ModelPrice2JSONString()
	origRatios := ratio_setting.ModelRatio2JSONString()
	origSelfUse := operation_setting.SelfUseModeEnabled

	t.Cleanup(func() {
		common.RedisEnabled = origRedis
		model.DB = origPrimary
		model.LOG_DB = origLogs
		common.DataExportEnabled = origExport
		common.BatchUpdateEnabled = origBatch
		common.LogConsumeEnabled = origLogConsume
		common.QuotaRemindEnabled = origQuotaRemind
		operation_setting.SelfUseModeEnabled = origSelfUse
		_ = ratio_setting.UpdateModelPriceByJSONString(origPrices)
		_ = ratio_setting.UpdateModelRatioByJSONString(origRatios)
	})

	common.RedisEnabled = false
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
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.UserSubscription{}))
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
	require.NoError(t, model.DB.Create(&model.User{Id: 1, Username: "tester", Quota: 50000, Group: "default"}).Error)
	require.NoError(t, model.DB.Create(&model.Token{Id: 7, UserId: 1, Key: "fixture-tok", Name: "voice-tok", RemainQuota: 50000, Group: "default"}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 3, Name: "soullink-direct", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled}).Error)

	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(modelPrices))
}

func makeDistributedEngine(upstreamURL, modelName, mapping string, userSetting dto.UserSetting, pre ...gin.HandlerFunc) *gin.Engine {
	r := gin.New()
	for _, mw := range pre {
		r.Use(mw)
	}
	r.Use(middleware.RelayPanicRecover())
	r.Use(func(c *gin.Context) {
		c.Set("id", 1)
		c.Set("token_id", 7)
		c.Set("token_name", "voice-tok")
		c.Set("token_key", "fixture-tok")
		c.Set("token_unlimited_quota", false)
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserQuota, 50000)
		common.SetContextKey(c, constant.ContextKeyUserSetting, userSetting)
		common.SetContextKey(c, constant.ContextKeyRequestStartTime, time.Now())
		c.Set(common.RequestIdKey, "req-test-1")
		c.Set("original_model", modelName)
		c.Set("channel_id", 3)
		c.Set("channel_type", constant.ChannelTypeOpenAI)
		c.Set("base_url", upstreamURL)
		c.Set("channel_key", "fixture-gpu-key")
		c.Set("model_mapping", mapping)
		c.Next()
	})
	r.POST(speechPath, Speech)
	r.POST(alignPath, Align)
	return r
}

func TestSpeechStreamingIncrementalFlushAndHeaders(t *testing.T) {
	setupBillingFixture(t, `{"soullink-direct/drama3":0}`)

	allowSecondChunk := make(chan struct{})
	var gotPath, gotAuth, gotReqID string
	var gotBody map[string]any

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotReqID = r.Header.Get("X-Request-ID")
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.NoError(t, common.Unmarshal(raw, &gotBody))

		w.Header().Set("Content-Type", "audio/pcm")
		w.Header().Set("X-Audio-Sample-Rate", "24000")
		w.Header().Set("X-Audio-Channels", "1")
		w.Header().Set("X-Audio-Format", "pcm_s16le")
		w.Header().Set("X-Request-ID", "gpu-req-99")
		w.WriteHeader(http.StatusOK)

		flusher := w.(http.Flusher)
		_, _ = w.Write([]byte("PCM1"))
		flusher.Flush()

		select {
		case <-allowSecondChunk:
		case <-time.After(3 * time.Second):
			assert.Fail(t, "client did not receive first chunk before upstream finished")
			return
		}
		_, _ = w.Write([]byte("PCM2"))
		flusher.Flush()
	}))
	defer upstream.Close()

	gateway := httptest.NewServer(makeDistributedEngine(
		upstream.URL,
		"soullink-direct/drama3",
		`{"soullink-direct/drama3":"drama3"}`,
		dto.UserSetting{},
	))
	defer gateway.Close()

	payload := `{"model":"soullink-direct/drama3","input":"[温柔]你好","voice":"youxi","response_format":"pcm","stream":true,"stream_format":"audio","max_new_tokens":4096,"custom_flag":"keep"}`
	req, err := http.NewRequest(http.MethodPost, gateway.URL+speechPath, bytes.NewBufferString(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", "client-req-1")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "audio/pcm", resp.Header.Get("Content-Type"))
	assert.Equal(t, "24000", resp.Header.Get("X-Audio-Sample-Rate"))
	assert.Equal(t, "1", resp.Header.Get("X-Audio-Channels"))
	assert.Equal(t, "pcm_s16le", resp.Header.Get("X-Audio-Format"))
	assert.Equal(t, "gpu-req-99", resp.Header.Get("X-Request-ID"))
	assert.Equal(t, "no", resp.Header.Get("X-Accel-Buffering"))

	// Must receive chunk 1 BEFORE releasing chunk 2 (proves incremental forwarding).
	first := make([]byte, 4)
	_, err = io.ReadFull(resp.Body, first)
	require.NoError(t, err)
	assert.Equal(t, "PCM1", string(first))
	close(allowSecondChunk)

	rest, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "PCM2", string(rest))

	assert.Equal(t, "/drama3/speech", gotPath)
	assert.Equal(t, "Bearer fixture-gpu-key", gotAuth)
	assert.Equal(t, "client-req-1", gotReqID)
	assert.Equal(t, "drama3", gotBody["model"])
	assert.Equal(t, true, gotBody["stream"])
	assert.Equal(t, "audio", gotBody["stream_format"])
	assert.Equal(t, float64(4096), gotBody["max_new_tokens"])
	assert.Equal(t, "keep", gotBody["custom_flag"])

	var logs []model.Log
	require.Eventually(t, func() bool {
		logs = nil
		return model.LOG_DB.Find(&logs).Error == nil && len(logs) == 1
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, "soullink-direct/drama3", logs[0].ModelName)
	assert.Equal(t, 0, logs[0].Quota)
	assert.True(t, logs[0].IsStream)
	assert.Equal(t, 3, logs[0].ChannelId)
	assert.Contains(t, logs[0].Other, `"billing_mode":"verse_direct_per_call"`)
	assert.Contains(t, logs[0].Other, `"upstream_model":"drama3"`)
	assert.Contains(t, logs[0].Other, `"is_stream":true`)
	var user model.User
	require.NoError(t, model.DB.First(&user, 1).Error)
	assert.Equal(t, 50000, user.Quota)
	assert.Equal(t, 0, user.UsedQuota)
	assert.Equal(t, 1, user.RequestCount)
}

func TestSpeechInterruptedChunkedStreamSignalsEOFErrorWithoutJSON500(t *testing.T) {
	setupBillingFixture(t, `{"soullink-direct/drama3":0}`)

	firstReadDone := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/pcm")
		w.Header().Set("X-Audio-Sample-Rate", "24000")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = w.Write([]byte("PCM1"))
		flusher.Flush()

		select {
		case <-firstReadDone:
		case <-time.After(3 * time.Second):
			return
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer upstream.Close()

	handlerDone := make(chan struct{})
	gateway := httptest.NewServer(makeDistributedEngine(
		upstream.URL,
		"soullink-direct/drama3",
		`{"soullink-direct/drama3":"drama3"}`,
		dto.UserSetting{},
		func(c *gin.Context) {
			defer close(handlerDone)
			c.Next()
		},
	))
	defer gateway.Close()

	resp, err := http.Post(gateway.URL+speechPath, "application/json", bytes.NewBufferString(`{"model":"soullink-direct/drama3","input":"hi","stream":true,"stream_format":"audio"}`))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	first := make([]byte, 4)
	_, err = io.ReadFull(resp.Body, first)
	require.NoError(t, err)
	assert.Equal(t, "PCM1", string(first))
	close(firstReadDone)

	tail, readErr := io.ReadAll(resp.Body)
	assert.Error(t, readErr, "aborted upstream stream must not deliver clean EOF")
	assert.NotContains(t, string(tail), `"error"`, "RelayPanicRecover must not append JSON 500 onto audio")

	// Wait for the hijacked server goroutine to finish bill.finish before tearing down DB.
	select {
	case <-handlerDone:
	case <-time.After(3 * time.Second):
		require.Fail(t, "gateway handler did not exit after aborting half-sent transfer")
	}
}

func TestSpeechNonStreamingWAVAndUpstreamFailure(t *testing.T) {
	setupBillingFixture(t, `{"soullink-direct/drama3":0}`)

	wavBytes := append([]byte("RIFF\x28\x00\x00\x00WAVEfmt "), make([]byte, 32)...)
	var failMode atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failMode.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"detail":"bad voice"}`))
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(wavBytes)
	}))
	defer upstream.Close()

	reqDone := make(chan struct{}, 1)
	gateway := httptest.NewServer(makeDistributedEngine(
		upstream.URL,
		"soullink-direct/drama3",
		`{"soullink-direct/drama3":"drama3"}`,
		dto.UserSetting{},
		func(c *gin.Context) {
			defer func() { reqDone <- struct{}{} }()
			c.Next()
		},
	))
	defer gateway.Close()

	resp, err := http.Post(gateway.URL+speechPath, "application/json", bytes.NewBufferString(`{"model":"soullink-direct/drama3","input":"你好","voice":"youxi","response_format":"wav"}`))
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	<-reqDone
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "audio/wav", resp.Header.Get("Content-Type"))
	assert.Equal(t, wavBytes, body)

	var logs []model.Log
	require.NoError(t, model.LOG_DB.Find(&logs).Error)
	require.Len(t, logs, 1)
	assert.False(t, logs[0].IsStream)
	assert.Contains(t, logs[0].Other, `"is_stream":false`)
	assert.Equal(t, 0, logs[0].Quota)

	// Upstream 422 must pass through without writing a consume log.
	failMode.Store(true)
	resp2, err := http.Post(gateway.URL+speechPath, "application/json", bytes.NewBufferString(`{"model":"soullink-direct/drama3","input":"你好","voice":"bad"}`))
	require.NoError(t, err)
	errBody, err := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	require.NoError(t, err)
	<-reqDone
	assert.Equal(t, http.StatusUnprocessableEntity, resp2.StatusCode)
	assert.JSONEq(t, `{"detail":"bad voice"}`, string(errBody))

	require.NoError(t, model.LOG_DB.Find(&logs).Error)
	assert.Len(t, logs, 1, "failed request must not add consume log")
}

func TestAlignPassthroughAndZeroQuotaLog(t *testing.T) {
	setupBillingFixture(t, `{"soullink-direct/qwen3-forced-aligner-0.6b":0}`)

	var gotPath, gotAuth string
	var gotBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.NoError(t, common.Unmarshal(raw, &gotBody))

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("X-Request-ID", "align-upstream-1")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"items":[{"text":"你","start_time":0.0,"end_time":0.2}]}`))
	}))
	defer upstream.Close()

	gateway := httptest.NewServer(makeDistributedEngine(
		upstream.URL,
		"soullink-direct/qwen3-forced-aligner-0.6b",
		`{"soullink-direct/qwen3-forced-aligner-0.6b":"qwen3-forced-aligner-0.6b"}`,
		dto.UserSetting{},
	))
	defer gateway.Close()

	payload := `{"model":"soullink-direct/qwen3-forced-aligner-0.6b","text":"你好","sample_rate":24000,"audio_pcm_s16le_b64":"AAAAAA==","language":"Chinese"}`
	resp, err := http.Post(gateway.URL+alignPath, "application/json", bytes.NewBufferString(payload))
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "align-upstream-1", resp.Header.Get("X-Request-ID"))
	assert.JSONEq(t, `{"ok":true,"items":[{"text":"你","start_time":0.0,"end_time":0.2}]}`, string(body))

	assert.Equal(t, "/align", gotPath)
	assert.Equal(t, "Bearer fixture-gpu-key", gotAuth)
	assert.Equal(t, "qwen3-forced-aligner-0.6b", gotBody["model"])
	assert.Equal(t, "你好", gotBody["text"])
	assert.Equal(t, float64(24000), gotBody["sample_rate"])
	assert.Equal(t, "AAAAAA==", gotBody["audio_pcm_s16le_b64"])
	assert.Equal(t, "Chinese", gotBody["language"])

	var logs []model.Log
	require.Eventually(t, func() bool {
		logs = nil
		return model.LOG_DB.Find(&logs).Error == nil && len(logs) == 1
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, "soullink-direct/qwen3-forced-aligner-0.6b", logs[0].ModelName)
	assert.Equal(t, 0, logs[0].Quota)
	assert.False(t, logs[0].IsStream)
	assert.Contains(t, logs[0].Other, `"request_path":"/v1/audio/alignments"`)
	assert.Contains(t, logs[0].Other, `"is_stream":false`)
}

func TestCrossCapabilityRejectedBeforeUpstream(t *testing.T) {
	setupBillingFixture(t, `{"soullink-direct/drama3":0,"soullink-direct/qwen3-asr-0.6b":0,"soullink-direct/qwen3-forced-aligner-0.6b":0}`)

	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	mapping := `{"soullink-direct/drama3":"drama3","soullink-direct/qwen3-asr-0.6b":"qwen3-asr-0.6b","soullink-direct/qwen3-forced-aligner-0.6b":"qwen3-forced-aligner-0.6b"}`
	cases := []struct {
		model string
		path  string
	}{
		{"soullink-direct/drama3", alignPath},
		{"soullink-direct/qwen3-asr-0.6b", speechPath},
		{"soullink-direct/qwen3-asr-0.6b", alignPath},
		{"soullink-direct/qwen3-forced-aligner-0.6b", speechPath},
	}
	for _, tc := range cases {
		gateway := httptest.NewServer(makeDistributedEngine(upstream.URL, tc.model, mapping, dto.UserSetting{}))
		resp, err := http.Post(gateway.URL+tc.path, "application/json", bytes.NewBufferString(`{"model":"`+tc.model+`","input":"hi"}`))
		gateway.Close()
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, "model=%s path=%s", tc.model, tc.path)
	}
	assert.Zero(t, hits.Load())
}

func TestBillingRejectsUnpricedEvenWithSelfUseAndAcceptUnset(t *testing.T) {
	setupBillingFixture(t, `{}`)
	// Even with SelfUseModeEnabled, AcceptUnsetRatioModel, and ModelRatio=0,
	// missing explicit ModelPrice must be rejected before calling upstream.
	operation_setting.SelfUseModeEnabled = true
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"soullink-direct/drama3":0,"soullink-direct/qwen3-forced-aligner-0.6b":0}`))

	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	for _, tc := range []struct {
		path    string
		model   string
		mapping string
	}{
		{speechPath, "soullink-direct/drama3", `{"soullink-direct/drama3":"drama3"}`},
		{alignPath, "soullink-direct/qwen3-forced-aligner-0.6b", `{"soullink-direct/qwen3-forced-aligner-0.6b":"qwen3-forced-aligner-0.6b"}`},
	} {
		gateway := httptest.NewServer(makeDistributedEngine(
			upstream.URL,
			tc.model,
			tc.mapping,
			dto.UserSetting{AcceptUnsetRatioModel: true},
		))
		resp, err := http.Post(gateway.URL+tc.path, "application/json", bytes.NewBufferString(`{"model":"`+tc.model+`","input":"hi"}`))
		gateway.Close()
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "path=%s must reject unpriced model", tc.path)
	}
	assert.Zero(t, hits.Load(), "upstream must not be called when model price is unset")
}

func TestBillingPositivePerCallPriceSettlesAndRefunds(t *testing.T) {
	setupBillingFixture(t, `{"soullink-direct/drama3":0.02,"soullink-direct/qwen3-forced-aligner-0.6b":0.02}`)

	var statusCode atomic.Int32
	var oversizedErr atomic.Bool
	statusCode.Store(http.StatusOK)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := int(statusCode.Load())
		if code == http.StatusFound {
			w.Header().Set("Location", "https://example.invalid/redirect")
			w.WriteHeader(code)
			_, _ = w.Write([]byte("redirect"))
			return
		}
		if code != http.StatusOK {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(code)
			if oversizedErr.Load() {
				_, _ = w.Write(bytes.Repeat([]byte("X"), (1<<20)+4096))
			} else {
				_, _ = w.Write([]byte(`{"error":"upstream fail"}`))
			}
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("RIFFdata"))
	}))
	defer upstream.Close()

	reqDone := make(chan struct{}, 1)
	gateway := httptest.NewServer(makeDistributedEngine(
		upstream.URL,
		"soullink-direct/drama3",
		`{"soullink-direct/drama3":"drama3"}`,
		dto.UserSetting{},
		func(c *gin.Context) {
			defer func() { reqDone <- struct{}{} }()
			c.Next()
		},
	))
	defer gateway.Close()

	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 0.02 * 500000 = 10000 quota
	resp, err := client.Post(gateway.URL+speechPath, "application/json", bytes.NewBufferString(`{"model":"soullink-direct/drama3","input":"hi"}`))
	require.NoError(t, err)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	<-reqDone

	var user model.User
	require.NoError(t, model.DB.First(&user, 1).Error)
	assert.Equal(t, 40000, user.Quota)
	assert.Equal(t, 10000, user.UsedQuota)
	assert.Equal(t, 1, user.RequestCount)

	// 400 / 502 (with >1 MiB error body capped at 1 MiB) / 504 / 302 must all refund cleanly.
	for _, tc := range []struct {
		code      int
		oversized bool
	}{
		{http.StatusBadRequest, false},
		{http.StatusBadGateway, true},
		{http.StatusGatewayTimeout, false},
		{http.StatusFound, false},
	} {
		statusCode.Store(int32(tc.code))
		oversizedErr.Store(tc.oversized)
		r, err := client.Post(gateway.URL+speechPath, "application/json", bytes.NewBufferString(`{"model":"soullink-direct/drama3","input":"hi"}`))
		require.NoError(t, err)
		errBody, err := io.ReadAll(r.Body)
		r.Body.Close()
		require.NoError(t, err)
		assert.Equal(t, tc.code, r.StatusCode)
		if tc.oversized {
			assert.Len(t, errBody, 1<<20, "error body forwarding must be capped at 1 MiB")
		}
		<-reqDone
		require.Eventually(t, func() bool {
			var u model.User
			var tok model.Token
			return model.DB.First(&u, 1).Error == nil &&
				model.DB.First(&tok, 7).Error == nil &&
				u.Quota == 40000 &&
				tok.RemainQuota == 40000 &&
				u.RequestCount == 1
		}, 2*time.Second, 10*time.Millisecond, "status=%d must refund pre-consumed quota", tc.code)
	}
}

func TestUpstreamTimeoutReturns504AndRefunds(t *testing.T) {
	setupBillingFixture(t, `{"soullink-direct/drama3":0.02,"soullink-direct/qwen3-forced-aligner-0.6b":0.02}`)

	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	defer close(release)

	for _, tc := range []struct {
		path    string
		model   string
		mapping string
	}{
		{speechPath, "soullink-direct/drama3", `{"soullink-direct/drama3":"drama3"}`},
		{alignPath, "soullink-direct/qwen3-forced-aligner-0.6b", `{"soullink-direct/qwen3-forced-aligner-0.6b":"qwen3-forced-aligner-0.6b"}`},
	} {
		reqDone := make(chan struct{}, 1)
		gateway := httptest.NewServer(makeDistributedEngine(
			upstream.URL,
			tc.model,
			tc.mapping,
			dto.UserSetting{},
			func(c *gin.Context) {
				defer func() { reqDone <- struct{}{} }()
				ctx, cancel := context.WithTimeout(c.Request.Context(), 80*time.Millisecond)
				defer cancel()
				c.Request = c.Request.WithContext(ctx)
				c.Next()
			},
		))
		resp, err := http.Post(gateway.URL+tc.path, "application/json", bytes.NewBufferString(`{"model":"`+tc.model+`","input":"hi"}`))
		require.NoError(t, err)
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		<-reqDone
		gateway.Close()
		assert.Equal(t, http.StatusGatewayTimeout, resp.StatusCode, "path=%s must map deadline exceeded to 504", tc.path)

		require.Eventually(t, func() bool {
			var u model.User
			var tok model.Token
			return model.DB.First(&u, 1).Error == nil &&
				model.DB.First(&tok, 7).Error == nil &&
				u.Quota == 50000 &&
				tok.RemainQuota == 50000
		}, 2*time.Second, 10*time.Millisecond, "timed out request must refund pre-consumed quota")
	}

	// Also verify transport-level ResponseHeaderTimeout (net.Error Timeout, not context.DeadlineExceeded) maps to 504.
	origTimeout := transport.ResponseHeaderTimeout
	transport.ResponseHeaderTimeout = 60 * time.Millisecond
	t.Cleanup(func() { transport.ResponseHeaderTimeout = origTimeout })

	reqDone := make(chan struct{}, 1)
	gateway := httptest.NewServer(makeDistributedEngine(
		upstream.URL,
		"soullink-direct/drama3",
		`{"soullink-direct/drama3":"drama3"}`,
		dto.UserSetting{},
		func(c *gin.Context) {
			defer func() { reqDone <- struct{}{} }()
			c.Next()
		},
	))
	defer gateway.Close()
	resp, err := http.Post(gateway.URL+speechPath, "application/json", bytes.NewBufferString(`{"model":"soullink-direct/drama3","input":"hi"}`))
	require.NoError(t, err)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	<-reqDone
	assert.Equal(t, http.StatusGatewayTimeout, resp.StatusCode, "ResponseHeaderTimeout must map to 504")

	require.Eventually(t, func() bool {
		var u model.User
		var tok model.Token
		return model.DB.First(&u, 1).Error == nil &&
			model.DB.First(&tok, 7).Error == nil &&
			u.Quota == 50000 &&
			tok.RemainQuota == 50000
	}, 2*time.Second, 10*time.Millisecond, "transport header timeout must refund pre-consumed quota")
}
