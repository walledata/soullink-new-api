package router

import (
	"bytes"
	"encoding/binary"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/verse/direct"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildTestWAV16kMono(samples int) []byte {
	dataSize := uint32(samples * 2)
	buf := bytes.NewBuffer(make([]byte, 0, 44+int(dataSize)))
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))    // PCM fmt chunk size
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))     // PCM
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))     // mono
	_ = binary.Write(buf, binary.LittleEndian, uint32(16000)) // 16kHz
	_ = binary.Write(buf, binary.LittleEndian, uint32(32000)) // byte rate
	_ = binary.Write(buf, binary.LittleEndian, uint16(2))     // block align
	_ = binary.Write(buf, binary.LittleEndian, uint16(16))    // bits per sample
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, dataSize)
	buf.Write(make([]byte, dataSize))
	return buf.Bytes()
}

func TestVerseDirectEndToEndThroughRelayRouter(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())

	origMemCache := common.MemoryCacheEnabled
	origExport := common.DataExportEnabled
	origBatch := common.BatchUpdateEnabled
	origLogConsume := common.LogConsumeEnabled
	origCountToken := constant.CountToken
	origPrices := ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() {
		common.MemoryCacheEnabled = origMemCache
		common.DataExportEnabled = origExport
		common.BatchUpdateEnabled = origBatch
		common.LogConsumeEnabled = origLogConsume
		constant.CountToken = origCountToken
		_ = ratio_setting.UpdateModelPriceByJSONString(origPrices)
	})

	common.MemoryCacheEnabled = false
	common.DataExportEnabled = false
	common.BatchUpdateEnabled = false
	common.LogConsumeEnabled = true
	constant.CountToken = true

	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.UserSubscription{}))

	var seenTTSModel, seenASRModel, seenASRFilename, seenAlignModel string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer fixture-gpu-key", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/drama3/speech":
			var body map[string]any
			require.NoError(t, common.DecodeJson(r.Body, &body))
			seenTTSModel, _ = body["model"].(string)
			assert.Equal(t, true, body["stream"])
			assert.Equal(t, "audio", body["stream_format"])
			w.Header().Set("Content-Type", "audio/pcm")
			w.Header().Set("X-Audio-Sample-Rate", "24000")
			w.Header().Set("X-Audio-Channels", "1")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("PCM_STREAM_BYTES"))
		case "/v1/audio/transcriptions":
			require.NoError(t, r.ParseMultipartForm(4<<20))
			seenASRModel = r.FormValue("model")
			file, header, err := r.FormFile("file")
			require.NoError(t, err)
			defer file.Close()
			seenASRFilename = header.Filename
			data, err := io.ReadAll(file)
			require.NoError(t, err)
			require.True(t, len(data) >= 44 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"text":"测试语音","process_ms":42}`))
		case "/align":
			var body map[string]any
			require.NoError(t, common.DecodeJson(r.Body, &body))
			seenAlignModel, _ = body["model"].(string)
			assert.Equal(t, "测试语音", body["text"])
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"items":[{"text":"测","start_time":0.0,"end_time":0.1}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	baseURL := upstream.URL
	mapping := `{"soullink-direct/drama3":"drama3","soullink-direct/qwen3-asr-0.6b":"qwen3-asr-0.6b","soullink-direct/qwen3-forced-aligner-0.6b":"qwen3-forced-aligner-0.6b"}`
	directModels := "soullink-direct/drama3,soullink-direct/qwen3-asr-0.6b,soullink-direct/qwen3-forced-aligner-0.6b"

	require.NoError(t, model.DB.Create(&model.User{
		Id: 1, Username: "voice-user", AffCode: "aff1", Status: common.UserStatusEnabled, Quota: 10000, Group: "default",
	}).Error)
	require.NoError(t, model.DB.Create(&model.User{
		Id: 2, Username: "voice-admin", AffCode: "aff2", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, Quota: 10000, Group: "default",
	}).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		Id: 10, UserId: 1, Key: "directtoken", Name: "direct-tok", Status: common.TokenStatusEnabled,
		RemainQuota: 10000, Group: "default", ExpiredTime: -1,
	}).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		Id: 11, UserId: 1, Key: "limitedtoken", Name: "limited-tok", Status: common.TokenStatusEnabled,
		RemainQuota: 10000, Group: "default", ExpiredTime: -1,
		ModelLimitsEnabled: true, ModelLimits: "other/model",
	}).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		Id: 12, UserId: 2, Key: "adminlimited", Name: "admin-limited", Status: common.TokenStatusEnabled,
		RemainQuota: 10000, Group: "default", ExpiredTime: -1,
		ModelLimitsEnabled: true, ModelLimits: "other/model",
	}).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		Id: 13, UserId: 2, Key: "admintoken", Name: "admin-tok", Status: common.TokenStatusEnabled,
		RemainQuota: 10000, Group: "default", ExpiredTime: -1,
	}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{
		Id: 3, Name: "soullink-direct", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled,
		Key: "fixture-gpu-key", BaseURL: &baseURL, Group: "default", Models: directModels, ModelMapping: &mapping,
	}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{
		Id: 4, Name: "generic-openai", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled,
		Key: "fixture-other", BaseURL: &baseURL, Group: "default", Models: "other/model",
	}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{
		Id: 5, Name: "openrouter-speech", Type: constant.ChannelTypeOpenRouter, Status: common.ChannelStatusEnabled,
		Key: "fixture-or-key", BaseURL: &baseURL, Group: "default", Models: "openrouter/demo-tts",
	}).Error)
	for _, m := range []string{"soullink-direct/drama3", "soullink-direct/qwen3-asr-0.6b", "soullink-direct/qwen3-forced-aligner-0.6b"} {
		require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: m, ChannelId: 3, Enabled: true}).Error)
	}
	require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "other/model", ChannelId: 4, Enabled: true}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "openrouter/demo-tts", ChannelId: 5, Enabled: true}).Error)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"soullink-direct/drama3":0,"soullink-direct/qwen3-asr-0.6b":0,"soullink-direct/qwen3-forced-aligner-0.6b":0}`))

	engine := gin.New()
	SetRelayRouter(engine)
	srv := httptest.NewServer(engine)
	defer srv.Close()

	// 1. TTS streaming through SetRelayRouter
	ttsReq, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/audio/speech", bytes.NewBufferString(`{"model":"soullink-direct/drama3","input":"你好","voice":"youxi","response_format":"pcm","stream":true,"stream_format":"audio"}`))
	require.NoError(t, err)
	ttsReq.Header.Set("Authorization", "Bearer sk-directtoken")
	ttsReq.Header.Set("Content-Type", "application/json")
	ttsResp, err := http.DefaultClient.Do(ttsReq)
	require.NoError(t, err)
	ttsBody, _ := io.ReadAll(ttsResp.Body)
	ttsResp.Body.Close()
	assert.Equal(t, http.StatusOK, ttsResp.StatusCode)
	assert.Equal(t, "24000", ttsResp.Header.Get("X-Audio-Sample-Rate"))
	assert.Equal(t, "1", ttsResp.Header.Get("X-Audio-Channels"))
	assert.Equal(t, "PCM_STREAM_BYTES", string(ttsBody))
	assert.Equal(t, "drama3", seenTTSModel)

	// 2. Native ASR transcriptions through SetRelayRouter (zero New API relay code change)
	var formBuf bytes.Buffer
	mw := multipart.NewWriter(&formBuf)
	require.NoError(t, mw.WriteField("model", "soullink-direct/qwen3-asr-0.6b"))
	part, err := mw.CreateFormFile("file", "audio.wav")
	require.NoError(t, err)
	_, err = part.Write(buildTestWAV16kMono(1600))
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	asrReq, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/audio/transcriptions", &formBuf)
	require.NoError(t, err)
	asrReq.Header.Set("Authorization", "Bearer sk-directtoken")
	asrReq.Header.Set("Content-Type", mw.FormDataContentType())
	asrResp, err := http.DefaultClient.Do(asrReq)
	require.NoError(t, err)
	asrBody, _ := io.ReadAll(asrResp.Body)
	asrResp.Body.Close()
	assert.Equal(t, http.StatusOK, asrResp.StatusCode, string(asrBody))
	assert.JSONEq(t, `{"text":"测试语音","process_ms":42}`, string(asrBody))
	assert.Equal(t, "qwen3-asr-0.6b", seenASRModel)
	assert.Equal(t, "audio.wav", seenASRFilename)

	// 3. Forced alignment through SetRelayRouter
	alignReq, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/audio/alignments", bytes.NewBufferString(`{"model":"soullink-direct/qwen3-forced-aligner-0.6b","text":"测试语音","sample_rate":24000,"audio_pcm_s16le_b64":"AAAAAA==","language":"Chinese"}`))
	require.NoError(t, err)
	alignReq.Header.Set("Authorization", "Bearer sk-directtoken")
	alignReq.Header.Set("Content-Type", "application/json")
	alignResp, err := http.DefaultClient.Do(alignReq)
	require.NoError(t, err)
	alignBody, _ := io.ReadAll(alignResp.Body)
	alignResp.Body.Close()
	assert.Equal(t, http.StatusOK, alignResp.StatusCode, string(alignBody))
	assert.JSONEq(t, `{"ok":true,"items":[{"text":"测","start_time":0.0,"end_time":0.1}]}`, string(alignBody))
	assert.Equal(t, "qwen3-forced-aligner-0.6b", seenAlignModel)

	// 4. Non-direct model & cross-capability model on /v1/audio/alignments or /v1/audio/speech must be rejected (403)
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/v1/audio/alignments", `{"model":"other/model","text":"测试","sample_rate":16000,"audio_pcm_s16le_b64":"AAAA"}`},
		{"/v1/audio/alignments", `{"model":"soullink-direct/drama3","text":"测试","sample_rate":16000,"audio_pcm_s16le_b64":"AAAA"}`},
		{"/v1/audio/speech", `{"model":"soullink-direct/qwen3-forced-aligner-0.6b","input":"hi"}`},
	} {
		req, err := http.NewRequest(http.MethodPost, srv.URL+tc.path, bytes.NewBufferString(tc.body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer sk-directtoken")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, "path=%s body=%s", tc.path, tc.body)
	}

	// 5. Token without model permission (including admin channel pin sk-<key>-<channel_id>) must be rejected (403)
	for _, tc := range []struct {
		token string
		path  string
		body  string
	}{
		{"sk-limitedtoken", "/v1/audio/speech", `{"model":"soullink-direct/drama3","input":"hi"}`},
		{"sk-adminlimited-3", "/v1/audio/speech", `{"model":"soullink-direct/drama3","input":"hi"}`},
		{"sk-adminlimited-3", "/v1/audio/alignments", `{"model":"soullink-direct/qwen3-forced-aligner-0.6b","text":"测试","sample_rate":16000,"audio_pcm_s16le_b64":"AAAA"}`},
		{"sk-admintoken-3", "/v1/audio/speech", `{"model":"soullink-direct/unconfigured","input":"hi"}`},
	} {
		req, err := http.NewRequest(http.MethodPost, srv.URL+tc.path, bytes.NewBufferString(tc.body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, "token=%s path=%s", tc.token, tc.path)
	}

	// 6. Bare unprefixed model name must fail (404 model not configured for any group)
	bareReq, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/audio/speech", bytes.NewBufferString(`{"model":"drama3","input":"hi"}`))
	require.NoError(t, err)
	bareReq.Header.Set("Authorization", "Bearer sk-directtoken")
	bareReq.Header.Set("Content-Type", "application/json")
	bareResp, err := http.DefaultClient.Do(bareReq)
	require.NoError(t, err)
	bareResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, bareResp.StatusCode)

	// 7. OpenRouter TTS channel continues to dispatch to verseSpeech (openrouter) rather than direct.Speech
	t.Setenv("VERSE_OPENROUTER_CHANNEL_ID", "")
	orReq, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/audio/speech", bytes.NewBufferString(`{"model":"openrouter/demo-tts","input":"hi"}`))
	require.NoError(t, err)
	orReq.Header.Set("Authorization", "Bearer sk-directtoken")
	orReq.Header.Set("Content-Type", "application/json")
	orResp, err := http.DefaultClient.Do(orReq)
	require.NoError(t, err)
	orBody, err := io.ReadAll(orResp.Body)
	orResp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusServiceUnavailable, orResp.StatusCode)
	assert.Contains(t, string(orBody), `"type":"speech_error"`, "OpenRouter TTS must route to openrouter.Speech")

	// 8. /v1/audio/alignments enforces 25 MiB body limit (413)
	oversized := bytes.NewBuffer(make([]byte, 0, direct.MaxBodyBytes+128))
	oversized.WriteString(`{"model":"soullink-direct/qwen3-forced-aligner-0.6b","text":"`)
	oversized.Write(bytes.Repeat([]byte("a"), direct.MaxBodyBytes+64))
	oversized.WriteString(`"}`)
	bigReq, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/audio/alignments", oversized)
	require.NoError(t, err)
	bigReq.Header.Set("Authorization", "Bearer sk-directtoken")
	bigReq.Header.Set("Content-Type", "application/json")
	bigResp, err := http.DefaultClient.Do(bigReq)
	require.NoError(t, err)
	bigResp.Body.Close()
	assert.Equal(t, http.StatusRequestEntityTooLarge, bigResp.StatusCode)

	// 9. Verify billing & logs: 3 zero-quota consume logs, 0 quota deducted, 3 requests counted
	var logs []model.Log
	require.Eventually(t, func() bool {
		logs = nil
		return model.LOG_DB.Order("id asc").Find(&logs).Error == nil && len(logs) == 3
	}, 2*time.Second, 10*time.Millisecond)
	var user model.User
	require.NoError(t, model.DB.First(&user, 1).Error)
	assert.Equal(t, 10000, user.Quota)
	assert.Equal(t, 0, user.UsedQuota)
	assert.Equal(t, 3, user.RequestCount)
	assert.Equal(t, []string{
		"soullink-direct/drama3",
		"soullink-direct/qwen3-asr-0.6b",
		"soullink-direct/qwen3-forced-aligner-0.6b",
	}, []string{logs[0].ModelName, logs[1].ModelName, logs[2].ModelName})
	for _, entry := range logs {
		assert.Equal(t, 0, entry.Quota)
		assert.Equal(t, 3, entry.ChannelId)
		assert.Equal(t, 10, entry.TokenId)
	}
}
