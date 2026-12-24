package openrouter

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type settlement struct {
	relaycommon.BillingSettler
	hold, refunds int
	totals        []int
	failure       error
}

func (s *settlement) Settle(q int) error { s.totals = append(s.totals, q); return s.failure }

func (s *settlement) Refund(*gin.Context) { s.refunds++ }

func (s *settlement) NeedsRefund() bool { return s.hold > 0 }

func (s *settlement) GetPreConsumedQuota() int { return s.hold }

func TestReservationOutcomes(t *testing.T) {
	for _, h := range []int{0, 30} {
		for _, result := range []outcome{unsent, rejected, uncertain} {
			s := &settlement{hold: h}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			b := bill{info: &relaycommon.RelayInfo{Billing: s, FinalPreConsumedQuota: h}, quota: 30, result: result}
			b.finish(c)
			assert.Empty(t, s.totals)
			if result == uncertain || h == 0 {
				assert.Zero(t, s.refunds)
			} else {
				assert.Equal(t, 1, s.refunds)
			}
		}
	}
}

func TestSettlementFailureStillRecordsEstimateOnce(t *testing.T) {
	redis := common.RedisEnabled
	common.RedisEnabled = false
	defer func() { common.RedisEnabled = redis }()
	primary, logs, export, batch, enabled, remind := model.DB, model.LOG_DB, common.DataExportEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaRemindEnabled
	defer func() {
		model.DB, model.LOG_DB, common.DataExportEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaRemindEnabled = primary, logs, export, batch, enabled, remind
	}()
	common.DataExportEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.QuotaRemindEnabled = false, false, true, false
	for _, failure := range []string{"funding", "token after funding", "log"} {
		t.Run(failure, func(t *testing.T) {
			for _, target := range []**gorm.DB{&model.DB, &model.LOG_DB} {
				db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
				require.NoError(t, err)
				*target = db
				sql, err := db.DB()
				require.NoError(t, err)
				defer sql.Close()
				sql.SetMaxOpenConns(1)
			}
			require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Channel{}))
			require.NoError(t, model.DB.Create(&model.User{Id: 1, Username: "test"}).Error)
			require.NoError(t, model.DB.Create(&model.Channel{Id: 2, Name: "fixture"}).Error)
			require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", speechPath, nil)
			c.Set(common.RequestIdKey, "request")
			c.Set(common.UpstreamRequestIdKey, "gen-case")
			s := &settlement{failure: errors.New(failure)}
			if failure == "log" {
				s.failure = nil
				s.hold = 30
				require.NoError(t, model.LOG_DB.Callback().Create().Before("gorm:create").Register("test:reject", func(tx *gorm.DB) { tx.AddError(errors.New("fixture")) }))
			}
			b := bill{info: &relaycommon.RelayInfo{UserId: 1, TokenId: 4, ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 2}, StartTime: time.Now(), OriginModelName: "a/b", Billing: s, FinalPreConsumedQuota: s.hold}, quota: 30, result: charge}
			b.finish(c)
			assert.Equal(t, []int{30}, s.totals)
			assert.Zero(t, s.refunds)
			var u model.User
			var ch model.Channel
			require.NoError(t, model.DB.First(&u, 1).Error)
			require.NoError(t, model.DB.First(&ch, 2).Error)
			assert.EqualValues(t, 30, ch.UsedQuota)
			assert.EqualValues(t, 30, u.UsedQuota)
			assert.EqualValues(t, 1, u.RequestCount)
			var records []model.Log
			require.NoError(t, model.LOG_DB.Find(&records).Error)
			if failure == "log" {
				assert.Empty(t, records)
				assert.Empty(t, ownedModel(model.LOG_DB, "gen-case", 1, 4, 2))
				return
			}
			require.Len(t, records, 1)
			assert.Equal(t, 30, records[0].Quota)
			var meta document
			require.NoError(t, common.UnmarshalJsonStr(records[0].Other, &meta))
			assert.NotContains(t, meta, "settlement_error")
			assert.Contains(t, string(meta["admin_info"]), "settlement_error")
			assert.Equal(t, "a/b", ownedModel(model.LOG_DB, "gen-case", 1, 4, 2))
		})
	}
}

func TestReserveZeroQuotaEnforcesWalletBalance(t *testing.T) {
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())

	origRedis := common.RedisEnabled
	origPrimary := model.DB
	origLogs := model.LOG_DB
	origExport := common.DataExportEnabled
	origBatch := common.BatchUpdateEnabled
	origLogConsume := common.LogConsumeEnabled
	origQuotaRemind := common.QuotaRemindEnabled
	origFreePreConsume := operation_setting.GetQuotaSetting().EnableFreeModelPreConsume

	t.Cleanup(func() {
		common.RedisEnabled = origRedis
		model.DB = origPrimary
		model.LOG_DB = origLogs
		common.DataExportEnabled = origExport
		common.BatchUpdateEnabled = origBatch
		common.LogConsumeEnabled = origLogConsume
		common.QuotaRemindEnabled = origQuotaRemind
		operation_setting.GetQuotaSetting().EnableFreeModelPreConsume = origFreePreConsume
	})

	common.RedisEnabled = false
	common.DataExportEnabled = false
	common.BatchUpdateEnabled = false
	common.LogConsumeEnabled = true
	common.QuotaRemindEnabled = false

	cases := []struct {
		name              string
		userQuota         int
		enableFreePreCons bool
		est               estimate
		wantAllowed       bool
		wantStatus        int
	}{
		{
			name:              "free model rejected when user quota is zero",
			userQuota:         0,
			enableFreePreCons: true,
			est:               estimate{rule: "free", usd: decimal.Zero},
			wantAllowed:       false,
			wantStatus:        http.StatusForbidden,
		},
		{
			name:              "free model rejected when user quota is negative",
			userQuota:         -10,
			enableFreePreCons: true,
			est:               estimate{rule: "free", usd: decimal.Zero},
			wantAllowed:       false,
			wantStatus:        http.StatusForbidden,
		},
		{
			name:              "tiny positive tariff rounding to zero quota rejected when wallet empty",
			userQuota:         0,
			enableFreePreCons: true,
			est:               estimate{rule: "characters", input: 1, usd: decimal.RequireFromString("0.0000001")},
			wantAllowed:       false,
			wantStatus:        http.StatusForbidden,
		},
		{
			name:              "tiny positive tariff still rejected even when free-model pre-consume disabled",
			userQuota:         0,
			enableFreePreCons: false,
			est:               estimate{rule: "characters", input: 1, usd: decimal.RequireFromString("0.0000001")},
			wantAllowed:       false,
			wantStatus:        http.StatusForbidden,
		},
		{
			name:              "free model allowed when free-model pre-consume explicitly disabled",
			userQuota:         0,
			enableFreePreCons: false,
			est:               estimate{rule: "free", usd: decimal.Zero},
			wantAllowed:       true,
		},
		{
			name:              "zero quota allowed and settles cleanly when user has positive balance",
			userQuota:         50000,
			enableFreePreCons: true,
			est:               estimate{rule: "characters", input: 1, usd: decimal.RequireFromString("0.0000001")},
			wantAllowed:       true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			operation_setting.GetQuotaSetting().EnableFreeModelPreConsume = tc.enableFreePreCons
			for _, target := range []**gorm.DB{&model.DB, &model.LOG_DB} {
				db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
				require.NoError(t, err)
				*target = db
				sqlDB, err := db.DB()
				require.NoError(t, err)
				defer sqlDB.Close()
				sqlDB.SetMaxOpenConns(1)
			}
			require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.UserSubscription{}))
			require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
			require.NoError(t, model.DB.Create(&model.User{Id: 1, Username: "tester", Quota: tc.userQuota, Group: "default"}).Error)
			require.NoError(t, model.DB.Create(&model.Token{Id: 7, UserId: 1, Key: "fixture-tok", Name: "unlimited-tok", UnlimitedQuota: true, RemainQuota: 0, Group: "default"}).Error)
			require.NoError(t, model.DB.Create(&model.Channel{Id: 1, Name: "openrouter", Type: constant.ChannelTypeOpenRouter, Status: common.ChannelStatusEnabled}).Error)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, speechPath, nil)
			c.Set("id", 1)
			c.Set("token_id", 7)
			c.Set("token_name", "unlimited-tok")
			c.Set("token_key", "fixture-tok")
			c.Set("token_unlimited_quota", true)
			c.Set("original_model", "vendor/voice")
			c.Set("channel_id", 1)
			c.Set("channel_type", constant.ChannelTypeOpenRouter)
			c.Set(common.RequestIdKey, "req-zero-quota")
			common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
			common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
			common.SetContextKey(c, constant.ContextKeyUserQuota, tc.userQuota)
			common.SetContextKey(c, constant.ContextKeyRequestStartTime, time.Now())

			b := reserve(c, tc.est)
			if !tc.wantAllowed {
				require.Nil(t, b)
				assert.Equal(t, tc.wantStatus, w.Code)
				return
			}
			require.NotNil(t, b)
			assert.Equal(t, 0, b.quota)
			assert.Equal(t, 0, b.info.FinalPreConsumedQuota)

			b.result = charge
			b.finish(c)
			var u model.User
			require.NoError(t, model.DB.First(&u, 1).Error)
			assert.Equal(t, tc.userQuota, u.Quota)
			assert.Equal(t, 1, u.RequestCount)
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Find(&logs).Error)
			require.Len(t, logs, 1)
			assert.Equal(t, 0, logs[0].Quota)
		})
	}
}
