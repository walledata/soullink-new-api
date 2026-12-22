package router

import (
	"mime"
	"net/http"

	"github.com/QuantumNous/new-api/relay/verse/openrouter"
	"github.com/gin-gonic/gin"
)

func versePrices(c *gin.Context) bool {
	if c.Query("output_modalities") != "speech" {
		return false
	}
	openrouter.Catalog(c)
	return true
}

func registerVerseSpeech(v1 *gin.RouterGroup) {
	v1.GET("/audio/speech/models", openrouter.Catalog)
	v1.GET("/audio/speech/models/:author/:model", openrouter.Catalog)
	v1.GET("/models/:model/:slug/endpoints", openrouter.Endpoints)
	v1.GET("/generation", openrouter.Generation)
	v1.Use(func(c *gin.Context) {
		if c.Request.Method != http.MethodPost || c.FullPath() != "/v1/audio/speech" {
			return
		}
		// Decompression is already installed. Apply before any model selection reads.
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 25<<20)
		if typ, params, err := mime.ParseMediaType(c.GetHeader("Content-Type")); err == nil && typ == "application/json" {
			c.Request.Header.Set("Content-Type", mime.FormatMediaType(typ, params))
		}
	})
}

func verseSpeech(c *gin.Context) bool {
	if !openrouter.Managed(c) {
		return false
	}
	openrouter.Speech(c)
	return true
}
