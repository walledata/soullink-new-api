package openrouter

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRates(t *testing.T) {
	for _, tc := range []struct{ raw, unit, total string }{
		{`{"prompt":"0.00002","completion":0}`, "characters", "0.00006"},
		{`{"prompt":0,"completion":"0.0025"}`, "seconds", "0.025"},
		{`{"prompt":"0.00","completion":0}`, "free", "0"},
	} {
		r, e := parseTariff(common.RawMessage(tc.raw))
		require.NoError(t, e)
		q := r.quote("你好A", "future/model")
		assert.Equal(t, tc.unit, q.rule)
		assert.Equal(t, tc.total, q.usd.String())
	}
	rate, e := parseTariff(common.RawMessage(`{"prompt":"1","completion":"2"}`))
	require.NoError(t, e)
	q := rate.quote("你好A", "vendor/name")
	assert.Equal(t, service.CountTokenInput("你好A", "vendor/name"), q.input)
	assert.Equal(t, 250, q.output)
	assert.Equal(t, int64(q.input+500), q.usd.IntPart())
	for _, raw := range []string{`{}`, `{"prompt":0}`, `{"prompt":0,"completion":null}`, `{"prompt":false,"completion":0}`, `{"prompt":-1,"completion":1}`, `{"prompt":"NaN","completion":0}`, `{"prompt":"1e99999","completion":1}`} {
		_, err := parseTariff(common.RawMessage(raw))
		assert.Error(t, err)
	}
}

func TestTextForBilling(t *testing.T) {
	for _, v := range []string{`"你好A"`, `[{"text":"你","instructions":"long"},{"text":"好A"}]`} {
		s, err := requestText([]byte(`{"model":"a/b","input":`+v+`,"instructions":"ignore","x":{"nested":2}}`), "a/b", true)
		require.NoError(t, err)
		assert.Equal(t, "你好A", s)
	}
	for _, raw := range []string{`{"input":"a"}`, `{"model":"a/c","input":"a"}`, `{"model":"a/b","model":"a/b","input":"a"}`, `{"model":"a/b","input":"a","inpu\u0074":"b"}`, `{"model":"a/b","input":"a","instructions":"","instructions":null}`, `{"model":"a/b","input":[{"text":"a","text":"b"}]}`, `{"model":"a/b","input":"x"}{}`} {
		for _, need := range []bool{false, true} {
			_, err := requestText([]byte(raw), "a/b", need)
			assert.Error(t, err, raw)
		}
	}
}
