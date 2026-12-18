package model

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestPublicationMigrationDryRun(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .*cover_url.* FROM .skill. .*user_id = .*status = .*deleted_at.* IS NULL$").
		WithArgs(0, SkillStatusOn).WillReturnRows(sqlmock.NewRows([]string{"cover_url"}).AddRow("").AddRow("/upload/official"))
	m.ExpectQuery("SELECT count.* FROM .storage_file. WHERE url_hash = .* AND state = ").
		WithArgs(digest("/upload/official"), FileReady).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	m.ExpectQuery("SELECT .* FROM .skill. .*user_id > 0.*review_status.*COALESCE.*published_version_id.*deleted_at.* IS NULL ORDER BY id$").
		WithArgs(SkillStatusOn, SkillReviewPublished).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "graph"}).AddRow(8, 2, "{}"))
	m.ExpectQuery("SELECT .* FROM .work. .*user_id > 0.*status.*COALESCE.*snapshot_id.*deleted_at.* IS NULL ORDER BY id$").
		WithArgs(WorkStatusPublished).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "asset_id", "video_url", "show_process", "canvas_id"}).
		AddRow(1, 2, 3, "film", true, 0).AddRow(4, 2, 3, "film", true, 11))
	for i := 0; i < 2; i++ {
		m.ExpectQuery("SELECT .* FROM .asset. .*id=.*user_id=.*deleted_at.* IS NULL ORDER BY .* LIMIT 1$").
			WithArgs(3, 2).WillReturnRows(sqlmock.NewRows([]string{"id", "url"}).AddRow(3, "film"))
	}
	m.ExpectQuery("SELECT .* FROM .canvas. .*user_id=.*id IN .*deleted_at.* IS NULL$").
		WithArgs(2, 11).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "graph"}).AddRow(11, 2, "{}"))
	m.ExpectCommit()
	got, err := MigratePublications(db, false)
	expected := PublicationMigrationReport{DryRun: true, Skills: 1, Works: 2, WithoutProcessCanvas: 1, OfficialSkills: 2, OfficialMissingCover: 1, OfficialUnboundCovers: 1}
	if err != nil || got != expected {
		t.Fatalf("preview: %+v, %v", got, err)
	}
}

func TestPublicationMigrationAlreadyFrozen(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .*cover_url.* FROM .skill.").WillReturnRows(sqlmock.NewRows([]string{"cover_url"}))
	m.ExpectQuery("SELECT .* FROM .skill. .*COALESCE.*published_version_id.*= 0.*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectQuery("SELECT .* FROM .work. .*COALESCE.*snapshot_id.*= 0.*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectCommit()
	if got, err := MigratePublications(db, true); err != nil || got != (PublicationMigrationReport{}) {
		t.Fatalf("expected no writes, got %+v, %v", got, err)
	}
}

func TestPublicationMigrationRollbackOnMismatchedMedia(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .*cover_url.* FROM .skill.").WillReturnRows(sqlmock.NewRows([]string{"cover_url"}))
	m.ExpectQuery("SELECT .* FROM .skill. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectQuery("SELECT .* FROM .work. .*FOR UPDATE").
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "asset_id", "video_url"}).AddRow(1, 2, 3, "original"))
	m.ExpectQuery("SELECT .* FROM .asset. .*id=.*user_id=.*FOR UPDATE").
		WithArgs(3, 2).WillReturnRows(sqlmock.NewRows([]string{"id", "url"}).AddRow(3, "replacement"))
	m.ExpectRollback()
	if got, err := MigratePublications(db, true); !errors.Is(err, ErrPublicationChanged) || got.Works != 0 {
		t.Fatalf("mismatched media: %+v, %v", got, err)
	}
}

func TestPublicationMigrationPreservesScope(t *testing.T) {
	original := Work{Id: 33, UserId: 7, ShowProcess: true, SourceCanvasId: 17, AssetId: 9, VideoUrl: "film", CoverUrl: "poster"}
	next := legacyPublicationScope(original)
	v, _, err := FreezeWorkVersion(nil, &original, &next, true)
	if err != nil || !original.ShowProcess || next.ShowProcess || v.CanvasId != 0 || v.SourceCanvasId != 0 || v.Graph != "" || v.Data != "" || v.VideoUrl != "film" || v.CoverUrl != "poster" || v.AssetId != 9 {
		t.Fatalf("private graph or changed film: %+v, %v", v, err)
	}
	original.OpenSource = 1
	if got := legacyPublicationScope(original); !got.ShowProcess || !got.CanClone() || got.ProcessCanvasId() != 17 {
		t.Fatal("cloneable work lost its public process")
	}
}
