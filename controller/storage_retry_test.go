package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestAdminStorageRetryPausedAndEmpty(t *testing.T) {
	t.Setenv("ASSET_AUTO_PURGE_DISABLED", "true")
	for _, body := range []string{`{"items":[]}`, `{"items":[{"status":"purge_hold","id":12,"occurred_at":100,"reason":"delete_failed"}]}`} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/admin/asset/storage-activity/retry", strings.NewReader(body))
		AdminRetryStorageActivity(c)
		var result struct {
			Success bool `json:"success"`
			Data    struct {
				Paused          bool
				Queued, Skipped int
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(body, "[]") {
			if result.Success {
				t.Fatal("accepted empty request")
			}
		} else if !result.Success || !result.Data.Paused || result.Data.Queued != 0 || result.Data.Skipped != 1 {
			t.Fatal(w.Body.String())
		}
	}
}
