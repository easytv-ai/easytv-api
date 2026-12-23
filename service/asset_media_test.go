package service

import (
	"easytv-api/model"
	"errors"
	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"testing"
)

func mediaMockDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	conn, m, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: conn, SkipInitializeWithVersion: true}), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	old := model.DB
	model.DB = db
	t.Cleanup(func() {
		model.DB = old
		if err := m.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		conn.Close()
	})
	return m
}

func TestMediaOldAndNewSelections(t *testing.T) {
	m := mediaMockDB(t)
	raw := "/upload/old.png"
	id := 0
	row := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"id", "url"}).AddRow(9, raw) }
	m.ExpectQuery("SELECT .*FROM .asset. WHERE .*team_id = .*user_id = .*BINARY url = .*deleted_at.*").WithArgs(0, "image", 7, raw).WillReturnRows(row())
	got, err := ResolveAssetMedia(7, 0, &id, "image", &raw)
	if err != nil || id != 9 || got == nil || *got != raw {
		t.Fatalf("legacy %v %v", id, err)
	}
	m.ExpectQuery("SELECT .*FROM .asset. WHERE .*team_id = .*user_id = .*id = .*deleted_at.*").WithArgs(0, "image", 7, 9).WillReturnRows(row())
	changed := "/upload/different.png"
	if _, err = ResolveAssetMedia(7, 0, &id, "image", &changed); err == nil {
		t.Fatal("conflicting URL accepted")
	}
	id = 0
	m.ExpectQuery("SELECT .*FROM .asset. WHERE .*team_id = .*BINARY url = .*deleted_at.*").WithArgs(12, "image", raw).WillReturnRows(row().AddRow(12, raw))
	if _, err = ResolveAssetMedia(7, 12, &id, "image", &raw); err == nil {
		t.Fatal("ambiguous URL accepted")
	}
	if _, err = ResolveAssetMedia(7, 0, &id, "image", nil); err != nil {
		t.Fatal(err)
	}
}

func TestSkillReviewRetainsLegacyMediaIDs(t *testing.T) {
	m := mediaMockDB(t)
	current := model.Skill{UserId: 7, CoverUrl: "/upload/c.png", VideoUrl: "/upload/v.mp4"}
	candidate := current
	for _, item := range []struct {
		kind, url string
		id        int
	}{{"image", current.CoverUrl, 9}, {"video", current.VideoUrl, 12}} {
		m.ExpectQuery("SELECT .*FROM .asset. WHERE .*BINARY url = .*user_id = .*deleted_at.*").WithArgs(item.kind, item.url, 7).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}).AddRow(item.id, 7))
	}
	if err := ValidateSkillMedia(&candidate); err != nil {
		t.Fatal(err)
	}
	if current.CoverAssetId != 0 || current.VideoAssetId != 0 || candidate.CoverAssetId != 9 || candidate.VideoAssetId != 12 {
		t.Fatal("旧地址仅在送审临时对象固定为 ID")
	}
}

func TestSkillReviewChecksExampleImages(t *testing.T) {
	m := mediaMockDB(t)
	s := &model.Skill{UserId: 7, CoverAssetId: 9, CoverUrl: "/upload/c.png", ReviewStatus: model.SkillReviewPending,
		ExampleAssets: `[{"id":12,"url":"/upload/example.png"}]`}
	for _, owner := range []int{7, 8} {
		m.ExpectQuery("SELECT .*FROM .asset. WHERE .*BINARY url = .*id = . LIMIT").WithArgs("image", s.CoverUrl, 9).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}).AddRow(9, 7))
		m.ExpectQuery("SELECT .*FROM .asset. WHERE .*BINARY url = .*id = . LIMIT").WithArgs("image", "/upload/example.png", 12).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}).AddRow(12, owner))
		if err := ValidateSkillMedia(s); (err == nil) != (owner == s.UserId) {
			t.Fatalf("示例图归属核验失败 owner=%d: %v", owner, err)
		}
	}
	s.ExampleAssets = "["
	if err := ValidateSkillMedia(s); err == nil {
		t.Fatal("示例图无法解析时不能上架")
	}
}

func TestSkillReviewRetainsSubmittedCover(t *testing.T) {
	m := mediaMockDB(t)
	skill := &model.Skill{UserId: 7, CoverAssetId: 9, CoverUrl: "/upload/c.png", ReviewStatus: model.SkillReviewPending}
	m.ExpectQuery("SELECT .*FROM .asset. WHERE .*BINARY url = .*id = . LIMIT").WithArgs("image", skill.CoverUrl, 9).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "deleted_at"}).AddRow(9, 7, model.DB.NowFunc()))
	if err := ValidateSkillMedia(skill); err != nil {
		t.Fatal(err)
	}
	skill.CoverAssetId = 0
	m.ExpectQuery("SELECT .*FROM .asset. WHERE .*BINARY url = .*user_id = . LIMIT").WithArgs("image", skill.CoverUrl, 7).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "deleted_at"}).AddRow(9, 7, model.DB.NowFunc()))
	if err := ValidateSkillMedia(skill); err != nil {
		t.Fatal(err)
	}
	skill.ReviewStatus = model.SkillReviewPrivate
	m.ExpectQuery("SELECT .*FROM .asset. WHERE .*BINARY url = .*deleted_at.*").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	if err := ValidateSkillMedia(skill); err == nil {
		t.Fatal("new submission used trashed asset")
	}
	m.ExpectQuery("SELECT .*FROM .asset. WHERE .*").WillReturnError(errors.New("offline"))
	if err := ValidateSkillMedia(skill); err == nil {
		t.Fatal("query failed open")
	}
}

func TestValidateSkillSubmissionVideoCover(t *testing.T) {
	m := mediaMockDB(t)
	s := model.Skill{Id: 1, UserId: 7, VideoAssetId: 10, VideoUrl: "/upload/v.mp4"}
	m.ExpectQuery("SELECT .*FROM .asset. WHERE .*BINARY url = .*id = .*LIMIT").WithArgs("video", s.VideoUrl, 10).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}).AddRow(10, 7))
	if err := ValidateSkillSubmission(&s, nil); err != nil {
		t.Fatal(err)
	}
}

func TestSkillReviewReusesOnlyPublishedMedia(t *testing.T) {
	m := mediaMockDB(t)
	live := model.Skill{Id: 3, UserId: 7, CoverAssetId: 9, CoverUrl: "/upload/c.png", VideoUrl: "/upload/v.mp4", Status: 1, ReviewStatus: 2}
	candidate := live
	candidate.Title = "edited"
	m.ExpectQuery("SELECT .*FROM .asset. WHERE .*BINARY url = .*id = . LIMIT").WithArgs("image", live.CoverUrl, 9).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "deleted_at"}).AddRow(9, 7, model.DB.NowFunc()))
	m.ExpectQuery("SELECT .*FROM .asset. WHERE .*BINARY url = .*user_id = . LIMIT").WithArgs("video", live.VideoUrl, 7).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "deleted_at"}).AddRow(10, 7, model.DB.NowFunc()))
	if err := ValidateSkillSubmission(&candidate, &live); err != nil || candidate.VideoAssetId != 10 || live.VideoAssetId != 0 {
		t.Fatal(err, candidate.VideoAssetId, live.VideoAssetId)
	}
	candidate.CoverAssetId = 8
	m.ExpectQuery("SELECT .*FROM .asset. WHERE .*BINARY url = .*id = .*deleted_at.*").WithArgs("image", live.CoverUrl, 8).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	if err := ValidateSkillSubmission(&candidate, &live); err == nil {
		t.Fatal("different trashed asset sharing the URL must not be accepted")
	}
}
