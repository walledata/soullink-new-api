package direct

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRewriteJSONModelPreservesFieldsAndOrder(t *testing.T) {
	raw := []byte(`{"model":"soullink-direct/drama3","input":"[温柔]你好","voice":"youxi","response_format":"pcm","stream":true,"stream_format":"audio","max_new_tokens":4096,"extra":{"ratio":0.123456789,"tags":["a","b"]}}`)
	snapshot := append([]byte(nil), raw...)

	out, isStream, err := rewriteJSONModel(raw, "soullink-direct/drama3", "drama3")
	require.NoError(t, err)
	assert.True(t, isStream)
	assert.Equal(t, snapshot, raw, "input buffer must stay immutable")
	assert.Equal(t, `{"model":"drama3","input":"[温柔]你好","voice":"youxi","response_format":"pcm","stream":true,"stream_format":"audio","max_new_tokens":4096,"extra":{"ratio":0.123456789,"tags":["a","b"]}}`, string(out))

	// Non-streaming JSON
	nonStream := []byte(`{"text":"你好","sample_rate":24000,"audio_pcm_s16le_b64":"AAAA","language":"Chinese","model":"soullink-direct/qwen3-forced-aligner-0.6b"}`)
	out2, isStream2, err := rewriteJSONModel(nonStream, "soullink-direct/qwen3-forced-aligner-0.6b", "qwen3-forced-aligner-0.6b")
	require.NoError(t, err)
	assert.False(t, isStream2)
	assert.Contains(t, string(out2), `"model":"qwen3-forced-aligner-0.6b"`)
	assert.Contains(t, string(out2), `"audio_pcm_s16le_b64":"AAAA"`)

	// Reject malformed / ambiguous payloads
	for _, bad := range []string{
		`[]`,
		`{"input":"hi"}`,
		`{"model":"other/model","input":"hi"}`,
		`{"Model":"soullink-direct/drama3","input":"hi"}`,
		`{"model":"soullink-direct/drama3","model":"soullink-direct/drama3"}`,
		`{"model":"soullink-direct/drama3","input":"a","input":"b"}`,
		`{"model":123}`,
		`{not-json`,
	} {
		_, _, err := rewriteJSONModel([]byte(bad), "soullink-direct/drama3", "drama3")
		assert.Error(t, err, "expected error for %s", bad)
	}
}

func TestUpstreamURLRouting(t *testing.T) {
	assert.Equal(t, "https://voice.example.invalid/drama3/speech", speechUpstreamURL("https://voice.example.invalid", "drama3"))
	assert.Equal(t, "https://voice.example.invalid/drama3/speech", speechUpstreamURL("https://voice.example.invalid/drama3", "drama3"))
	assert.Equal(t, "https://voice.example.invalid/drama3/speech", speechUpstreamURL("https://voice.example.invalid/drama3/speech", "drama3"))
	assert.Equal(t, "https://voice.example.invalid/v1/audio/speech", speechUpstreamURL("https://voice.example.invalid", "future-tts"))
	assert.Equal(t, "https://voice.example.invalid/v1/audio/speech", speechUpstreamURL("https://voice.example.invalid/v1", "future-tts"))
	assert.Equal(t, "https://voice.example.invalid/align", alignUpstreamURL("https://voice.example.invalid"))
	assert.Equal(t, "https://voice.example.invalid/align", alignUpstreamURL("https://voice.example.invalid/align"))
}

func TestManagedRequiresModelPrefixEvenWhenChannelPinned(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("VERSE_SOULLINK_DIRECT_CHANNEL_IDS", "3")

	cDirect, _ := gin.CreateTestContext(httptest.NewRecorder())
	cDirect.Set("channel_id", 3)
	cDirect.Set("original_model", "soullink-direct/drama3")
	assert.True(t, Managed(cDirect))

	cOther, _ := gin.CreateTestContext(httptest.NewRecorder())
	cOther.Set("channel_id", 3)
	cOther.Set("original_model", "openai/tts-1")
	assert.False(t, Managed(cOther), "channel pin env must not hijack non-soullink-direct models")
}

func TestResolveTargetValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)

	makeCtx := func(channelID, channelType int, baseURL, apiKey, modelName, mapping string) (*gin.Context, *relaycommon.RelayInfo) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, speechPath, nil)
		c.Set("original_model", modelName)
		c.Set("channel_id", channelID)
		c.Set("channel_type", channelType)
		c.Set("base_url", baseURL)
		c.Set("channel_key", apiKey)
		c.Set("model_mapping", mapping)
		info := relaycommon.GenRelayInfoOpenAIAudio(c, nil)
		info.InitChannelMeta(c)
		return c, info
	}

	t.Run("valid https speech and align channels", func(t *testing.T) {
		c, info := makeCtx(3, constant.ChannelTypeOpenAI, "https://voice.example.invalid", "fixture-key", "soullink-direct/drama3", `{"soullink-direct/drama3":"drama3"}`)
		tgt, status, _ := resolveTarget(c, info, capabilitySpeech)
		require.NotNil(t, tgt)
		assert.Zero(t, status)
		assert.Equal(t, "https://voice.example.invalid", tgt.baseURL)
		assert.Equal(t, "drama3", tgt.upstreamModel)

		ca, infoA := makeCtx(3, constant.ChannelTypeOpenAI, "https://voice.example.invalid", "fixture-key", "soullink-direct/qwen3-forced-aligner-0.6b", `{"soullink-direct/qwen3-forced-aligner-0.6b":"qwen3-forced-aligner-0.6b"}`)
		tgtA, statusA, _ := resolveTarget(ca, infoA, capabilityAlign)
		require.NotNil(t, tgtA)
		assert.Zero(t, statusA)
		assert.Equal(t, "qwen3-forced-aligner-0.6b", tgtA.upstreamModel)
	})

	t.Run("cross capability model rejected with 403", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			model   string
			mapping string
			cap     capability
		}{
			{"tts on align", "soullink-direct/drama3", `{"soullink-direct/drama3":"drama3"}`, capabilityAlign},
			{"asr on align", "soullink-direct/qwen3-asr-0.6b", `{"soullink-direct/qwen3-asr-0.6b":"qwen3-asr-0.6b"}`, capabilityAlign},
			{"asr on speech", "soullink-direct/qwen3-asr-0.6b", `{"soullink-direct/qwen3-asr-0.6b":"qwen3-asr-0.6b"}`, capabilitySpeech},
			{"aligner on speech", "soullink-direct/qwen3-forced-aligner-0.6b", `{"soullink-direct/qwen3-forced-aligner-0.6b":"qwen3-forced-aligner-0.6b"}`, capabilitySpeech},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c, info := makeCtx(3, constant.ChannelTypeOpenAI, "https://voice.example.invalid", "fixture-key", tc.model, tc.mapping)
				tgt, status, _ := resolveTarget(c, info, tc.cap)
				assert.Nil(t, tgt)
				assert.Equal(t, http.StatusForbidden, status)
			})
		}
	})

	t.Run("missing model_mapping fails closed", func(t *testing.T) {
		c, info := makeCtx(3, constant.ChannelTypeOpenAI, "https://voice.example.invalid", "fixture-key", "soullink-direct/drama3", `{}`)
		tgt, status, _ := resolveTarget(c, info, capabilitySpeech)
		assert.Nil(t, tgt)
		assert.Equal(t, http.StatusServiceUnavailable, status)
	})

	t.Run("mapping retaining prefix fails closed", func(t *testing.T) {
		c, info := makeCtx(3, constant.ChannelTypeOpenAI, "https://voice.example.invalid", "fixture-key", "soullink-direct/drama3", `{"soullink-direct/drama3":"soullink-direct/other"}`)
		tgt, status, _ := resolveTarget(c, info, capabilitySpeech)
		assert.Nil(t, tgt)
		assert.Equal(t, http.StatusServiceUnavailable, status)
	})

	t.Run("cyclic model_mapping fails closed", func(t *testing.T) {
		c, info := makeCtx(3, constant.ChannelTypeOpenAI, "https://voice.example.invalid", "fixture-key", "soullink-direct/drama3", `{"soullink-direct/drama3":"alias","alias":"soullink-direct/drama3"}`)
		tgt, status, _ := resolveTarget(c, info, capabilitySpeech)
		assert.Nil(t, tgt)
		assert.Equal(t, http.StatusServiceUnavailable, status)
	})

	t.Run("wrong channel type or caddy egress or non-loopback http rejected", func(t *testing.T) {
		for _, tc := range []struct {
			chType int
			url    string
		}{
			{constant.ChannelTypeOpenRouter, "https://voice.example.invalid"},
			{constant.ChannelTypeOpenAI, "http://caddy:18443/api"},
			{constant.ChannelTypeOpenAI, "http://voice.example.invalid"},
			{constant.ChannelTypeOpenAI, "https://user:pass@voice.example.invalid"},
		} {
			c, info := makeCtx(3, tc.chType, tc.url, "fixture-key", "soullink-direct/drama3", `{"soullink-direct/drama3":"drama3"}`)
			tgt, status, _ := resolveTarget(c, info, capabilitySpeech)
			assert.Nil(t, tgt)
			assert.Equal(t, http.StatusServiceUnavailable, status)
		}
	})

	t.Run("optional channel ID pinning", func(t *testing.T) {
		t.Setenv("VERSE_SOULLINK_DIRECT_CHANNEL_IDS", "3, 5")
		c3, info3 := makeCtx(3, constant.ChannelTypeOpenAI, "http://127.0.0.1:8080", "fixture-key", "soullink-direct/drama3", `{"soullink-direct/drama3":"drama3"}`)
		tgt3, _, _ := resolveTarget(c3, info3, capabilitySpeech)
		require.NotNil(t, tgt3)

		c4, info4 := makeCtx(4, constant.ChannelTypeOpenAI, "http://127.0.0.1:8080", "fixture-key", "soullink-direct/drama3", `{"soullink-direct/drama3":"drama3"}`)
		tgt4, status4, _ := resolveTarget(c4, info4, capabilitySpeech)
		assert.Nil(t, tgt4)
		assert.Equal(t, http.StatusServiceUnavailable, status4)

		t.Setenv("VERSE_SOULLINK_DIRECT_CHANNEL_IDS", "bad")
		cBad, infoBad := makeCtx(3, constant.ChannelTypeOpenAI, "http://127.0.0.1:8080", "fixture-key", "soullink-direct/drama3", `{"soullink-direct/drama3":"drama3"}`)
		tgtBad, statusBad, _ := resolveTarget(cBad, infoBad, capabilitySpeech)
		assert.Nil(t, tgtBad)
		assert.Equal(t, http.StatusServiceUnavailable, statusBad)
	})
}
