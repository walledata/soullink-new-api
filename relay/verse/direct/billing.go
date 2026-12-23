package direct

import (
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

type outcome uint8

const (
	unsent outcome = iota
	uncertain
	rejected
	charge
)

type bill struct {
	info        *relaycommon.RelayInfo
	requestPath string
	modelPrice  float64
	quota       int
	result      outcome
}

// reserve enforces explicit per-call ModelPrice configuration (e.g. 0) and
// never falls back to SelfUseModeEnabled or AcceptUnsetRatioModel.
func reserve(c *gin.Context, info *relaycommon.RelayInfo, requestPath string) *bill {
	ratio := helper.HandleGroupRatio(c, info)
	info.PriceData.GroupRatioInfo = ratio

	modelPrice, usePrice := ratio_setting.GetModelPrice(info.OriginModelName, false)
	if !usePrice {
		fail(c, http.StatusBadRequest, "Model price not configured")
		return nil
	}
	if math.IsNaN(modelPrice) || math.IsInf(modelPrice, 0) || modelPrice < 0 ||
		math.IsNaN(ratio.GroupRatio) || math.IsInf(ratio.GroupRatio, 0) || ratio.GroupRatio < 0 ||
		common.QuotaPerUnit <= 0 || math.IsNaN(common.QuotaPerUnit) || math.IsInf(common.QuotaPerUnit, 0) {
		fail(c, http.StatusServiceUnavailable, "Invalid model price")
		return nil
	}

	total := decimal.NewFromFloat(modelPrice).
		Mul(decimal.NewFromFloat(common.QuotaPerUnit)).
		Mul(decimal.NewFromFloat(ratio.GroupRatio))
	q, clamp := common.QuotaFromDecimalChecked(total)
	if clamp != nil || q < 0 {
		info.QuotaClamp = clamp
		logger.LogWarn(c, common.LogText("Verse direct quota overflow"))
		fail(c, http.StatusBadRequest, "Model quota out of range")
		return nil
	}

	info.UsePrice = true
	info.PriceData.UsePrice = true
	info.PriceData.ModelPrice = modelPrice
	info.PriceData.QuotaToPreConsume = q
	info.PriceData.FreeModel = !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume &&
		(ratio.GroupRatio == 0 || modelPrice == 0)

	if !info.PriceData.FreeModel {
		if err := service.PreConsumeBilling(c, q, info); err != nil {
			fail(c, err.StatusCode, "Billing authorization failed")
			return nil
		}
	}

	return &bill{
		info:        info,
		requestPath: requestPath,
		modelPrice:  modelPrice,
		quota:       q,
	}
}

// finish settles billing and records exactly one native consume log on success.
// For ModelPrice=0 models, it still records one zero-quota consume log and
// increments the user's request count for observability and auditing.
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
		logger.LogWarn(c, common.LogText("Verse direct result unknown, retaining reservation %d", h))
		return
	}

	other := model.NewLogOther()
	other.MergePublic(map[string]any{
		"request_path":       b.requestPath,
		"billing_mode":       billingMode,
		"use_price":          true,
		"model_price":        b.modelPrice,
		"group_ratio":        i.PriceData.GroupRatioInfo.GroupRatio,
		"pre_consumed_quota": h,
		"upstream_model":     i.UpstreamModelName,
	})
	if err := service.SettleBilling(c, i, b.quota); err != nil {
		logger.LogWarn(c, common.LogText("Verse direct settlement failed, actual debit unconfirmed"))
		other.SetAdmin("settlement_error", true)
	}
	model.UpdateUserUsedQuotaAndRequestCount(i.UserId, b.quota)
	model.UpdateChannelUsedQuota(i.ChannelId, b.quota)

	logContent := []*common.Message{
		common.NewMessage("Model price {{model_price}}, group ratio {{group_ratio}}", map[string]any{
			"model_price": fmt.Sprintf("%.2f", b.modelPrice),
			"group_ratio": fmt.Sprintf("%.2f", i.PriceData.GroupRatioInfo.GroupRatio),
		}),
	}
	model.RecordConsumeLog(c, i.UserId, model.RecordConsumeLogParams{
		ChannelId:      i.ChannelId,
		ModelName:      i.OriginModelName,
		TokenName:      c.GetString("token_name"),
		TokenId:        i.TokenId,
		Quota:          b.quota,
		Group:          i.UsingGroup,
		UseTimeSeconds: int(time.Since(i.StartTime).Seconds()),
		IsStream:       i.IsStream,
		Content:        logContent,
		Other:          other,
	})
}
