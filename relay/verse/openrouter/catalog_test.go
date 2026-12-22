package openrouter

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAtomicCatalogReplacement(t *testing.T) {
	cc := catalogCache{path: filepath.Join(t.TempDir(), "speech.json")}
	defer func() {
		if cc.pinned != nil {
			cc.pinned.Close()
		}
	}()
	assert.Nil(t, cc.load())
	source := `{"speech":{"data":[{"id":"vendor/one","output_modalities":[{"type":"speech"}]}]},"prices":{"total_count":1,"data":[{"id":"vendor/one","pricing":{"prompt":1,"completion":0}}]}}`
	publish := func(data string) {
		require.NoError(t, os.WriteFile(cc.path+".tmp", []byte(data), 0600))
		require.NoError(t, os.Rename(cc.path+".tmp", cc.path))
	}
	publish(source)
	old := cc.load()
	require.NotNil(t, old)
	assert.Same(t, old, cc.load())
	for _, bad := range []string{
		"{",
		strings.Replace(source, "vendor/one", "vendor/two", 1),
		strings.Replace(source, "prompt", "missing", 1),
		strings.Replace(source, `"pricing":`, `"canonical_slug":false,"pricing":`, 1),
		strings.Replace(source, `"total_count":1`, `"total_count":1.0`, 1),
		strings.Replace(source, `"speech"}]`, `"speech"},{"type":false}]`, 1),
	} {
		publish(bad)
		assert.Same(t, old, cc.load())
		assert.Nil(t, (&catalogCache{path: cc.path}).load())
	}
	publish(strings.ReplaceAll(source, "vendor/one", "vendor/two"))
	next := cc.load()
	require.NotSame(t, old, next)
	assert.Contains(t, next.rates, "vendor/two")
	assert.NotContains(t, next.rates, "vendor/one")
	assert.Contains(t, old.rates, "vendor/one")
}
