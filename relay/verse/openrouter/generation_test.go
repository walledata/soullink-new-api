package openrouter

import (
	"os"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestGenerationOwnership(t *testing.T) {
	engines := []gorm.Dialector{sqlite.Open(":memory:")}
	if os.Getenv("VERSE_TEST_ISOLATED_DB") == "1" {
		engines = append(engines, postgres.Open("host=127.0.0.1 user=newapi dbname=speechlog sslmode=disable"), mysql.Open("root@tcp(127.0.0.1:3306)/speech?parseTime=true"))
	}
	for _, engine := range engines {
		t.Run(engine.Name(), func(t *testing.T) {
			db, err := gorm.Open(engine, &gorm.Config{})
			require.NoError(t, err)
			sql, err := db.DB()
			require.NoError(t, err)
			defer sql.Close()
			sql.SetMaxOpenConns(1)
			var version string
			query := "SELECT VERSION()"
			if engine.Name() == "sqlite" {
				query = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(query).Scan(&version).Error)
			t.Logf("database %s", version)
			require.NoError(t, db.AutoMigrate(&model.Log{}))
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			id := "gen-fixture"
			fetch := func() string { return ownedModel(tx, id, 3, 7, 42) }
			assert.Empty(t, fetch())
			row := model.Log{Type: model.LogTypeConsume, UserId: 3, TokenId: 7, ChannelId: 42, RequestId: "speech", UpstreamRequestId: id, ModelName: "a/b", Other: `{"billing_mode":"verse_speech_estimate","request_path":"/v1/audio/speech","estimated":true}`}
			require.NoError(t, tx.Create(&row).Error)
			assert.Equal(t, "a/b", fetch())
			assert.Empty(t, ownedModel(tx, id, 3, 8, 42))
			assert.Empty(t, ownedModel(tx, id, 4, 7, 42))
			assert.Empty(t, ownedModel(tx, id, 3, 7, 43))
			valid := row.Other
			for _, bad := range []string{`{}`, `{"billing_mode":"verse_speech_estimate","request_path":"/v1/audio/speech","estimated":true,"generation_id":"gen-other"}`} {
				require.NoError(t, tx.Model(&row).Update("other", bad).Error)
				assert.Empty(t, fetch())
			}
			require.NoError(t, tx.Model(&row).Update("other", valid).Error)
			assert.Equal(t, "a/b", fetch())
			row.Id = 0
			row.UserId = 5
			row.TokenId = 4
			require.NoError(t, tx.Create(&row).Error)
			assert.Empty(t, fetch())
		})
	}
}
