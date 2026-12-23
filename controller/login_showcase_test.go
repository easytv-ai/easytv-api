package controller

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
)

func TestLoginShowcasePublic(t *testing.T) {
	mock := publicationMock(t)
	mock.ExpectQuery("SELECT id, cover_url, video_url FROM .banner. WHERE placement = .*status = .*starts_at.*ends_at.*locale = '' OR locale = .*deleted_at.*ORDER BY sort_order desc, id desc LIMIT 10").
		WithArgs("login", 1, sqlmock.AnyArg(), sqlmock.AnyArg(), "zh-tw").
		WillReturnRows(sqlmock.NewRows([]string{"id", "cover_url", "video_url"}).AddRow(12, "/upload/art.webp", ""))
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/login-showcase?locale=zh-TW", nil)
	GetPublicLoginShowcase(c)
	var body struct {
		Success bool
		Data    []map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || !body.Success || len(body.Data) != 1 || len(body.Data[0]) != 3 || body.Data[0]["cover_url"] != "/upload/art.webp" {
		t.Fatal(w.Body.String())
	}
}

func TestLoginShowcaseCreate(t *testing.T) {
	mock := publicationMock(t)
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO .banner. .*placement.*locale").WillReturnResult(sqlmock.NewResult(22, 1))
	mock.ExpectCommit()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/admin/login-showcase", strings.NewReader(`{"title":"内部名称","placement":"home","locale":"JA","video_url":"/upload/clip.mp4"}`))
	LoginShowcase.Create(c)
	var body struct {
		Success bool
		Data    model.Banner
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || !body.Success || body.Data.Placement != model.BannerLogin || body.Data.Locale != "ja" || body.Data.VideoUrl != "/upload/clip.mp4" {
		t.Fatal(w.Body.String())
	}
}

func TestLoginShowcaseValidation(t *testing.T) {
	for _, raw := range []string{
		`{}`, `{"cover_url":"  "}`, `{"video_url":"relative"}`,
		`{"cover_url":"/art.jpg","locale":"invalid"}`,
		`{"cover_url":"/art.jpg","link_url":"/watch/3"}`,
		`{"cover_url":"/art.jpg","starts_at":100,"ends_at":90}`,
	} {
		var p bannerPayload
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatal(err)
		}
		if _, msg := p.fields(LoginShowcase, true); msg == "" {
			t.Errorf("accepted %s", raw)
		}
	}
	off := model.ContentStatusOff
	if _, msg := (&bannerPayload{Status: &off}).fields(LoginShowcase, false); msg != "" {
		t.Fatal(msg)
	}
}

func TestLoginShowcasePlacementGuard(t *testing.T) {
	mock := publicationMock(t)
	for _, placement := range []string{model.BannerHome, model.BannerLogin} {
		mock.ExpectBegin()
		mock.ExpectExec("UPDATE .banner. SET .*status.* WHERE .*id = .* AND placement = ").
			WithArgs(2, sqlmock.AnyArg(), 11, placement).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectCommit()
		if err := model.UpdateBannerFields(placement, 11, map[string]any{"status": 2}); !errors.Is(err, model.ErrNotFound) {
			t.Fatal(err)
		}
		mock.ExpectBegin()
		mock.ExpectExec("UPDATE .banner. SET .*deleted_at.* WHERE .*id = .* AND placement = ").
			WithArgs(sqlmock.AnyArg(), 11, placement).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectCommit()
		if err := model.DeleteBanner(placement, 11); !errors.Is(err, model.ErrNotFound) {
			t.Fatal(err)
		}
	}
}
