package router

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestVideoConfigRootRoutes(t *testing.T) {
	old := model.DB
	defer model.SwapDBForTest(old)
	restore := model.ReplaceAuditLogWriter(func([]*model.AuditLog) error { return nil })
	defer restore()
	defer model.FlushAuditLogs(time.Second)
	t.Setenv("IMS_ACCESS_KEY_ID", "fixture-ims-id")
	t.Setenv("IMS_ACCESS_KEY_SECRET", "fixture-ims-secret")
	t.Setenv("OSS_BUCKET", "examplebucket")
	t.Setenv("IMS_REGION", "cn-hangzhou")
	r, mock := newAuthedEngine(t)
	SetAdminRouter(r)
	const path = "/admin/media/video-config"
	do := func(method, url, body string) string {
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("EasyTV-User", "8")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Body.String()
	}
	asRole := func(role int) {
		mock.ExpectQuery("SELECT .* FROM `user` WHERE access_token").
			WillReturnRows(sqlmock.NewRows([]string{"id", "username", "role", "status", "group", "access_token"}).
				AddRow(8, "u8", role, 1, "default", "tok"))
	}
	if !strings.Contains(do("GET", path, ""), "insufficient_role") {
		t.Fatal("ordinary user could read video settings")
	}
	asRole(10)
	if !strings.Contains(do("PUT", path, "{}"), "insufficient_role") {
		t.Fatal("operator could write video settings")
	}
	asRole(100)
	body := do("GET", path, "")
	if !strings.Contains(body, `"has_keys":true`) || strings.Contains(body, "fixture-ims") {
		t.Fatal("root view must show presence only")
	}
	asRole(100)
	if !strings.Contains(do("PUT", "/admin/setting/VideoDeliverySecret", `{"value":"invalid"}`), `"success":false`) {
		t.Fatal("generic settings route must not write video configuration")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
