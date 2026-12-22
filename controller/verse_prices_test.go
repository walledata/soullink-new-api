package controller

import (
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVersePriceUpdatesPreserveConcurrentAdminEdit(t *testing.T) {
	db := modelManagementDB(t, "sqlite", "")
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}))
	const path = "/api/option/"
	const key = "ModelRatio"
	require.NoError(t, model.UpdateOption(key, `{"v/chat":1,"v/remove":3,"cerebras-direct/other":1.25}`))
	var snapshot struct {
		Supported bool `json:"verse_prices"`
	}
	modelManagementRequest(t, GetOptions, http.MethodGet, path, nil, &snapshot)
	require.True(t, snapshot.Supported)

	// The normal administrator saves after the sync's last GET but before its PUT.
	var admin struct{ Success bool }
	modelManagementRequest(t, UpdateOption, http.MethodPut, path, OptionUpdateRequest{
		Key: key, Value: `{"v/chat":1,"v/remove":3,"cerebras-direct/other":2.5,"new":4}`,
	}, &admin)
	require.True(t, admin.Success)
	before, err := model.GetLatestSyncRevisions()
	require.NoError(t, err)
	var result struct{ Success bool }
	modelManagementRequest(t, UpdateOption, http.MethodPut, path, map[string]any{
		"key": key, "verse_prices": map[string]any{"v/chat": 2, "v/remove": nil, "v/free": 0},
	}, &result)
	require.True(t, result.Success)
	after, err := model.GetLatestSyncRevisions()
	require.NoError(t, err)
	assert.Greater(t, after[model.SyncTopicOptions], before[model.SyncTopicOptions])
	want := map[string]float64{"v/chat": 2, "v/free": 0, "cerebras-direct/other": 2.5, "new": 4}
	var live map[string]float64
	require.NoError(t, common.UnmarshalJsonStr(common.OptionMap[key], &live))
	assert.Equal(t, want, live)

	for _, body := range []map[string]any{
		{"key": key, "verse_prices": map[string]any{"v/chat": 7, "v/bad": -1}},
		{"key": key, "verse_prices": map[string]any{"v/chat": false}},
		{"key": key, "verse_prices": map[string]any{}},
		{"key": key, "value": "{}", "verse_prices": map[string]any{"v/chat": 7}},
		{"key": "GroupRatio", "verse_prices": map[string]any{"default": 7}},
	} {
		var denied struct{ Success bool }
		modelManagementRequest(t, UpdateOption, http.MethodPut, path, body, &denied)
		assert.False(t, denied.Success)
	}
	var saved model.Option
	require.NoError(t, db.Where(&model.Option{Key: key}).First(&saved).Error)
	var prices map[string]float64
	require.NoError(t, common.UnmarshalJsonStr(saved.Value, &prices))
	assert.Equal(t, want, prices)
	assert.NotContains(t, common.OptionMap, "GroupRatio")
}
