package openrouter

import (
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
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
	primary, logs, export, batch, enabled := model.DB, model.LOG_DB, common.DataExportEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled
	defer func() {
		model.DB, model.LOG_DB, common.DataExportEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled = primary, logs, export, batch, enabled
	}()
	common.DataExportEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled = false, false, true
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
