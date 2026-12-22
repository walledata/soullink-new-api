package openrouter

import (
	"errors"
	"io"
	"maps"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

const egress = "http://caddy:18443/api"

var catalogFile = catalogCache{path: "/tts/catalog/speech.json"}
var slug = regexp.MustCompile(`^[a-zA-Z0-9._-]+/[a-zA-Z0-9._:-]+$`)
var invalidCatalog = errors.New("invalid speech catalog")

type document map[string]common.RawMessage
type snapshot struct {
	speech, prices document
	voices, offers map[string]document
	rates          map[string]tariff
	ids            []string
	aliases        map[string][]string
}

type catalogCache struct {
	path   string
	mu     sync.Mutex
	file   os.FileInfo
	pinned *os.File
	last   *snapshot
}

func validID(id string) bool {
	return len(id) <= 128 && slug.MatchString(id) && !strings.Contains(id, "..") && !strings.HasPrefix(id, "./") && !strings.HasSuffix(id, "/.")
}

func parseCatalog(b []byte) (*snapshot, error) {
	var src struct{ Speech, Prices document }
	if common.Unmarshal(b, &src) != nil {
		return nil, invalidCatalog
	}
	s := &snapshot{
		speech: src.Speech, prices: src.Prices,
		voices: map[string]document{}, offers: map[string]document{},
		rates: map[string]tariff{}, aliases: map[string][]string{},
	}
	for i, doc := range []document{s.speech, s.prices} {
		var rows []document
		if common.Unmarshal(doc["data"], &rows) != nil || len(rows) == 0 {
			return nil, invalidCatalog
		}
		if raw, ok := doc["total_count"]; ok {
			var count int
			if common.Unmarshal(raw, &count) != nil || count != len(rows) {
				return nil, invalidCatalog
			}
		}
		for _, row := range rows {
			var id string
			if common.Unmarshal(row["id"], &id) != nil || !validID(id) {
				return nil, invalidCatalog
			}
			if i == 0 {
				if s.voices[id] != nil {
					return nil, invalidCatalog
				}
				var outputs []struct{ Type string }
				if common.Unmarshal(row["output_modalities"], &outputs) != nil {
					return nil, invalidCatalog
				}
				speech := false
				for _, o := range outputs {
					speech = speech || o.Type == "speech"
				}
				if !speech {
					return nil, invalidCatalog
				}
				s.voices[id] = row
				s.ids = append(s.ids, id)
				continue
			}
			if s.voices[id] == nil || s.offers[id] != nil {
				return nil, invalidCatalog
			}
			rate, err := parseTariff(row["pricing"])
			if err != nil {
				return nil, err
			}
			s.rates[id] = rate
			var alias string
			if raw, ok := row["canonical_slug"]; ok && common.Unmarshal(raw, &alias) != nil {
				return nil, invalidCatalog
			}
			if alias != "" && alias != id {
				if !validID(alias) {
					return nil, invalidCatalog
				}
				s.aliases[alias] = append(s.aliases[alias], id)
			}
			var links document
			if raw := row["links"]; raw != nil && common.Unmarshal(raw, &links) != nil {
				return nil, invalidCatalog
			}
			if links == nil {
				links = document{}
			}
			links["details"], _ = common.Marshal("/v1/models/" + id + "/endpoints")
			row["links"], _ = common.Marshal(links)
			row["endpoints"] = common.RawMessage(`["/v1/audio/speech"]`)
			s.offers[id] = row
		}
	}
	if len(s.voices) != len(s.rates) {
		return nil, invalidCatalog
	}
	return s, nil
}

// The publisher uses atomic rename. Only cache a fully parsed, matching pair.
func (cc *catalogCache) load() *snapshot {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	info, err := os.Stat(cc.path)
	if err == nil && cc.file != nil && os.SameFile(info, cc.file) && info.Size() == cc.file.Size() && info.ModTime().Equal(cc.file.ModTime()) {
		return cc.last
	}
	if err != nil {
		common.SysError(common.LogText("Verse speech catalog unavailable"))
		return cc.last
	}
	f, err := os.Open(cc.path)
	if err != nil {
		common.SysError(common.LogText("Verse speech catalog open failed"))
		return cc.last
	}
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		common.SysError(common.LogText("Verse speech catalog stat failed"))
		return cc.last
	}
	data, err := io.ReadAll(f)
	if err != nil {
		f.Close()
		common.SysError(common.LogText("Verse speech catalog read failed"))
		return cc.last
	}
	next, err := parseCatalog(data)
	if err != nil {
		f.Close()
		common.SysError(common.LogText("Verse speech catalog invalid"))
		return cc.last
	}
	// Keep one descriptor open so the inode cannot be reused between two
	// observations of equally sized replacements with the same timestamp.
	if cc.pinned != nil {
		cc.pinned.Close()
	}
	cc.pinned, cc.file, cc.last = f, info, next
	return next
}

func channelID() int {
	id, err := strconv.Atoi(os.Getenv("VERSE_OPENROUTER_CHANNEL_ID"))
	if err != nil || id < 1 {
		return 0
	}
	return id
}

func Managed(c *gin.Context) bool {
	id := channelID()
	if id == 0 {
		return c.GetInt("channel_type") == constant.ChannelTypeOpenRouter || c.GetString("base_url") == egress
	}
	return c.GetInt("channel_id") == id
}

func fail(c *gin.Context, status int, msg string) {
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"message": i18n.T(c, msg), "type": "speech_error"}})
}

type access struct {
	*snapshot
	channel *model.Channel
}

func authorize(c *gin.Context) *access {
	c.Header("Cache-Control", "private, no-store")
	id := channelID()
	if pin, ok, conflicts := service.GetChannelConstraints(c).ResolvedPin(); len(conflicts) > 0 || ok && pin.ChannelId != id {
		fail(c, 403, "Channel not allowed")
		return nil
	}
	if id < 1 {
		logger.LogWarn(c, common.LogText("Verse speech channel not configured"))
		fail(c, 503, "Channel unavailable")
		return nil
	}
	ch, err := model.CacheGetChannel(id)
	if err != nil || ch == nil || ch.Id != id ||
		ch.Status != common.ChannelStatusEnabled || ch.Type != constant.ChannelTypeOpenRouter || ch.GetBaseURL() != egress {
		logger.LogWarn(c, common.LogText("Verse speech channel mismatch"))
		fail(c, 503, "Channel unavailable")
		return nil
	}
	s := catalogFile.load()
	if s == nil {
		fail(c, 503, "Speech catalog unavailable")
		return nil
	}
	return &access{s, ch}
}

func (a *access) allows(c *gin.Context, id string) bool {
	if a.voices[id] == nil {
		return false
	}
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		limit, ok := common.GetContextKeyType[map[string]bool](c, constant.ContextKeyTokenModelLimit)
		if !ok || !middleware.TokenModelLimitAllows(limit, id) {
			return false
		}
	}
	group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	if selected := c.GetString("auto_group"); selected != "" {
		group = selected
	}
	if group == "auto" {
		groups := service.GetRequestAutoGroups(c, common.GetContextKeyString(c, constant.ContextKeyUserGroup))
		return model.IsChannelEnabledForAnyGroupModel(groups, id, a.channel.Id)
	}
	return model.IsChannelEnabledForGroupModel(group, id, a.channel.Id)
}

func Catalog(c *gin.Context) {
	a := authorize(c)
	if a == nil {
		return
	}
	if c.Param("author") != "" {
		id := c.Param("author") + "/" + c.Param("model")
		if !a.allows(c, id) {
			fail(c, 404, "Speech model not found")
			return
		}
		c.JSON(200, a.voices[id])
		return
	}
	src, rows := a.speech, a.voices
	if c.FullPath() == "/v1/models" {
		src, rows = a.prices, a.offers
	}
	out := maps.Clone(src)
	visible := make([]document, 0, len(rows))
	for _, id := range a.ids {
		if a.allows(c, id) {
			visible = append(visible, rows[id])
		}
	}
	out["data"], _ = common.Marshal(visible)
	if _, ok := out["total_count"]; ok {
		out["total_count"], _ = common.Marshal(len(visible))
	}
	c.JSON(200, out)
}

func Endpoints(c *gin.Context) {
	a := authorize(c)
	if a == nil {
		return
	}
	id := c.Param("model") + "/" + c.Param("slug")
	ok := a.allows(c, id)
	if a.voices[id] == nil {
		for _, base := range a.aliases[id] {
			if a.allows(c, base) {
				ok = true
				break
			}
		}
	}
	if !ok {
		fail(c, 404, "Speech model not found")
		return
	}
	data, err := lookup(c, a.channel.GetBaseURL()+"/v1/models/"+id+"/endpoints")
	if err != nil {
		fail(c, 502, "Endpoints unavailable")
		return
	}
	c.Data(200, "application/json", data)
}
