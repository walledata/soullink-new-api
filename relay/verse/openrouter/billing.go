package openrouter

import (
	"math"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

const speechPath = "/v1/audio/speech"
const billingMode = "verse_speech_estimate"

type outcome uint8

const (
	unsent outcome = iota
	uncertain
	rejected
	charge
)

type bill struct {
	info *relaycommon.RelayInfo
	estimate
	quota  int
	result outcome
}

func reserve(c *gin.Context, e estimate) *bill {
	info := relaycommon.GenRelayInfoOpenAIAudio(c, nil)
	info.InitChannelMeta(c)
	ratio := helper.HandleGroupRatio(c, info)
	info.PriceData.GroupRatioInfo = ratio
	if math.IsInf(ratio.GroupRatio, 0) || math.IsNaN(ratio.GroupRatio) || ratio.GroupRatio < 0 ||
		common.QuotaPerUnit <= 0 || math.IsInf(common.QuotaPerUnit, 0) || math.IsNaN(common.QuotaPerUnit) ||
		e.input < 0 || e.usd.IsNegative() {
		fail(c, 503, "Invalid speech rate")
		return nil
	}
	total := e.usd.Mul(decimal.NewFromFloat(common.QuotaPerUnit)).Mul(decimal.NewFromFloat(ratio.GroupRatio))
	q, clamp := common.QuotaFromDecimalChecked(total)
	if clamp != nil || q < 0 {
		info.QuotaClamp = clamp
		logger.LogWarn(c, common.LogText("Verse speech quota overflow"))
		fail(c, 400, "Speech quota out of range")
		return nil
	}
	info.PriceData.QuotaToPreConsume = q
	info.PriceData.FreeModel = !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume &&
		(ratio.GroupRatio == 0 || e.usd.IsZero())
	if !info.PriceData.FreeModel {
		if err := service.PreConsumeBilling(c, q, info); err != nil {
			fail(c, err.StatusCode, "Speech billing authorization failed")
			return nil
		}
	}
	return &bill{info: info, estimate: e, quota: q}
}

// Called exactly once after streaming, including on cancellation. Quota is the
// immutable full estimate, not the difference from the native reservation.
func (b *bill) finish(c *gin.Context) {
	i := b.info
	h := i.FinalPreConsumedQuota
	switch b.result {
	case unsent, rejected:
		if i.Billing != nil && i.Billing.NeedsRefund() {
			i.Billing.Refund(c)
		}
		return
	case uncertain:
		logger.LogWarn(c, common.LogText("Verse speech result unknown, retaining reservation %d", h))
		return
	}
	other := model.NewLogOther()
	other.MergePublic(map[string]any{
		"request_path":       speechPath,
		"billing_mode":       billingMode,
		"estimated":          true,
		"rule":               b.rule,
		"estimated_input":    b.input,
		"estimated_output":   b.output,
		"estimated_quota":    b.quota,
		"pre_consumed_quota": h,
		"group_ratio":        i.PriceData.GroupRatioInfo.GroupRatio,
	})
	if id := c.GetString(common.UpstreamRequestIdKey); id != "" {
		other.SetPublic("generation_id", id)
	}
	if service.SettleBilling(c, i, b.quota) != nil {
		logger.LogWarn(c, common.LogText("Verse speech settlement failed, actual debit unconfirmed"))
		other.SetAdmin("settlement_error", true)
	}
	model.UpdateUserUsedQuotaAndRequestCount(i.UserId, b.quota)
	model.UpdateChannelUsedQuota(i.ChannelId, b.quota)
	log := model.RecordConsumeLogParams{
		ChannelId:      i.ChannelId,
		ModelName:      i.OriginModelName,
		TokenName:      c.GetString("token_name"),
		TokenId:        i.TokenId,
		Quota:          b.quota,
		Group:          i.UsingGroup,
		UseTimeSeconds: int(time.Since(i.StartTime).Seconds()),
		IsStream:       i.IsStream,
		Content:        []*common.Message{},
		Other:          other,
	}
	if b.rule == "tokens" {
		log.PromptTokens = b.input
		log.CompletionTokens = b.output
	}
	model.RecordConsumeLog(c, i.UserId, log)
}
