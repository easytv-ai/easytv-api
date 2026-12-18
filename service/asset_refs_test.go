package service

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestAssetRefsTeamProjectScope(t *testing.T) {
	mock := agentTestDB(t)
	mock.ExpectQuery("FROM .canvas. WHERE .*user_id = .* OR project_id IN .*FROM .project. WHERE team_id = .*deleted_at.* IS NULL.*graph LIKE .*deleted_at.* IS NULL").
		WithArgs(2, 6, "%:35%").
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "graph"}).
			AddRow(24, "团队成员的画布", `{"nodes":[{"id":"voice","data":{"assetId":35}},{"id":"other","data":{"assetId":350}}]}`))
	mock.ExpectQuery("FROM .subject. WHERE team_id = .*voice_asset_id").
		WithArgs(6, 35, 35, "%:35%", "%:35%").
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "voice_asset_id"}).AddRow(12, "配音", 35))
	mock.ExpectQuery("FROM .work. WHERE .*user_id = .*asset_id = ").
		WithArgs(2, 35).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery("FROM .canvas_timeline. WHERE .*user_id = .*data LIKE ").
		WithArgs(2, "%:35%").
		WillReturnRows(sqlmock.NewRows([]string{"canvas_id", "data"}).AddRow(7, `{"bgm_asset_id":35}`))
	refs, err := FindAssetRefs(2, 6, 35)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 3 || refs[0].Id != 24 || len(refs[0].NodeIds) != 1 || refs[0].NodeIds[0] != "voice" ||
		refs[1].Type != "subject" || refs[2].Type != "timeline" {
		t.Fatalf("unexpected references %+v", refs)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAssetRefsPersonalLookupFailure(t *testing.T) {
	mock := agentTestDB(t)
	failure := errors.New("read failed")
	mock.ExpectQuery("FROM .canvas. WHERE user_id = .* AND graph LIKE ").
		WithArgs(2, "%:35%").WillReturnError(failure)
	if refs, err := FindAssetRefs(2, 0, 35); !errors.Is(err, failure) || refs != nil {
		t.Fatalf("expected lookup failure, got refs=%v err=%v", refs, err)
	}
}
