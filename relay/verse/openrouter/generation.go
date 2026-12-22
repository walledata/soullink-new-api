package openrouter

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var generationID = regexp.MustCompile(`^gen-[A-Za-z0-9._:-]{1,120}$`)

func lookup(c *gin.Context, endpoint string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := transport.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	const maxSize = 8 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
	if err != nil || len(b) > maxSize || resp.StatusCode != 200 {
		return nil, errors.New("speech lookup failed")
	}
	return b, nil
}

func ownedModel(db *gorm.DB, id string, uid, tid, channel int) string {
	if !generationID.MatchString(id) || uid <= 0 || tid <= 0 || channel <= 0 || db == nil {
		return ""
	}
	var rows []model.Log
	// Check across all owners before testing the supplied identity.
	err := db.Where("upstream_request_id = ? AND type = ?", id, model.LogTypeConsume).Limit(2).Find(&rows).Error
	if err != nil || len(rows) != 1 {
		return ""
	}
	row := rows[0]
	if row.UpstreamRequestId != id || row.RequestId == "" || row.UserId != uid || row.TokenId != tid || row.ChannelId != channel {
		return ""
	}
	var meta struct {
		Path      string            `json:"request_path"`
		Mode      string            `json:"billing_mode"`
		Estimated bool              `json:"estimated"`
		ID        common.RawMessage `json:"generation_id"`
	}
	if common.UnmarshalJsonStr(row.Other, &meta) != nil || meta.Path != speechPath || meta.Mode != billingMode || !meta.Estimated {
		return ""
	}
	if meta.ID != nil && common.JsonRawMessageToString(meta.ID) != id {
		return ""
	}
	return row.ModelName
}

func Generation(c *gin.Context) {
	a := authorize(c)
	if a == nil {
		return
	}
	ids := c.QueryArray("id")
	if len(ids) != 1 {
		fail(c, 404, "Generation not found")
		return
	}
	name := ownedModel(model.LOG_DB, ids[0], c.GetInt("id"), c.GetInt("token_id"), a.channel.Id)
	if !a.allows(c, name) {
		fail(c, 404, "Generation not found")
		return
	}
	raw, err := lookup(c, a.channel.GetBaseURL()+"/v1/generation?id="+url.QueryEscape(ids[0]))
	var resp struct {
		Data document `json:"data"`
	}
	if err != nil || common.Unmarshal(raw, &resp) != nil || common.JsonRawMessageToString(resp.Data["id"]) != ids[0] {
		fail(c, 502, "Generation unavailable")
		return
	}
	// Return usage facts only. Future account, routing and key fields are private by default.
	data := document{}
	for _, key := range []string{
		"id", "model", "total_cost", "usage", "created_at", "finish_reason",
		"native_finish_reason", "streamed", "cancelled", "provider_name", "latency",
		"generation_time", "moderation_latency", "tokens_prompt", "tokens_completion",
		"native_tokens_prompt", "native_tokens_completion", "native_tokens_reasoning", "native_tokens_cached",
		"num_media_prompt", "num_media_completion", "num_input_audio_prompt", "num_search_results",
		"upstream_inference_cost", "is_byok",
	} {
		if v, ok := resp.Data[key]; ok && len(v) > 0 && v[0] != '{' && v[0] != '[' {
			data[key] = v
		}
	}
	c.JSON(200, gin.H{"data": data})
}
