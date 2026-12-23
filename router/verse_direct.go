package router

import (
	"mime"
	"net/http"

	"github.com/QuantumNous/new-api/relay/verse/direct"
	"github.com/gin-gonic/gin"
)

func registerVerseDirectPre(v1 *gin.RouterGroup) {
	v1.Use(func(c *gin.Context) {
		if c.Request.Method != http.MethodPost || c.FullPath() != "/v1/audio/alignments" {
			return
		}
		// Decompression is already installed. Apply before Distribute reads JSON.
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, direct.MaxBodyBytes)
		if typ, params, err := mime.ParseMediaType(c.GetHeader("Content-Type")); err == nil && typ == "application/json" {
			c.Request.Header.Set("Content-Type", mime.FormatMediaType(typ, params))
		}
	})
}

func registerVerseDirect(httpRouter *gin.RouterGroup) {
	httpRouter.POST("/audio/alignments", direct.Align)
}

func verseDirectSpeech(c *gin.Context) bool {
	if !direct.Managed(c) {
		return false
	}
	direct.Speech(c)
	return true
}
