package openrouter

import (
	"io"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		status int
		body   string
		want   outcome
	}{
		{500, `{"error":{"code":500,"message":"refused"}}`, rejected},
		{500, "proxy error", uncertain}, {504, `{"error":{"code":504,"message":"timeout"}}`, uncertain}, {307, "redirect", uncertain},
	} {
		source := httptest.NewRecorder()
		source.WriteHeader(tc.status)
		source.WriteString(tc.body)
		out := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(out)
		b := &bill{result: uncertain}
		forwardFailure(c, source.Result(), b)
		assert.Equal(t, tc.want, b.result)
		assert.Equal(t, tc.body, out.Body.String())
		assert.Equal(t, tc.status, out.Code)
	}
}
