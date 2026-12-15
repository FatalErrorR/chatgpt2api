package compat

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/basketikun/chatgpt2api/internal/logs"
)

// registerLogs is the /api/logs routes of api/system.py.
func registerLogs(admin *gin.RouterGroup, d *Deps) {
	// errors=true: errors only; q: a keyword (account, error, model, prompt…, any case). The newest
	// limit entries at most.
	admin.GET("/api/logs", func(c *gin.Context) {
		errorsOnly, ok := queryBool(c, "errors")
		if !ok {
			return
		}
		keyword := []rune(strings.TrimSpace(c.Query("q")))
		items, err := d.Logs.ListFiltered(logs.Filter{Type: strings.TrimSpace(c.Query("type")), StartDate: strings.TrimSpace(c.Query("start_date")),
			EndDate: strings.TrimSpace(c.Query("end_date")), ErrorOnly: errorsOnly, Keyword: string(keyword[:min(len(keyword), 200)]), Limit: logs.ListLimit})
		if err != nil {
			abortDetail(c, http.StatusInternalServerError, err.Error())
			return
		}
		c.JSON(http.StatusOK, gin.H{"items": items, "limit": logs.ListLimit})
	})
	admin.GET("/api/logs/image-counts", func(c *gin.Context) {
		counts, err := d.Logs.ImageOutputCounts(time.Now())
		if err != nil {
			abortDetail(c, http.StatusInternalServerError, err.Error())
			return
		}
		c.JSON(http.StatusOK, counts)
	})
	admin.POST("/api/logs/delete", func(c *gin.Context) {
		body, ok := bindJSON(c)
		if !ok {
			return
		}
		ids, okIDs := stringList(body, "ids")
		if !okIDs {
			abortValidation(c, "ids", "Input should be a valid list")
			return
		}
		trimmed := make([]string, 0, len(ids))
		for _, id := range ids {
			trimmed = append(trimmed, strings.TrimSpace(id))
		}
		removed, err := d.Logs.Delete(trimmed)
		if err != nil {
			abortDetail(c, http.StatusInternalServerError, err.Error())
			return
		}
		c.JSON(http.StatusOK, gin.H{"removed": removed})
	})
}
