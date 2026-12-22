package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

// 跨空间引入的判定（API.md 36.1）：same / copy / missing
func TestAssetImportDecision(t *testing.T) {
	deleted := gorm.DeletedAt{Time: time.Now(), Valid: true}
	cases := []struct {
		name                   string
		asset                  *model.Asset
		userId, teamId, member int
		want                   string
	}{
		{"个人空间里自己的个人资产", &model.Asset{UserId: 8, TeamId: 0}, 8, 0, 0, AssetImportSame},
		{"个人空间里自己在团队传的资产要复制", &model.Asset{UserId: 8, TeamId: 1}, 8, 0, 1, "copy"},
		{"团队空间里该团队的资产（队友的）", &model.Asset{UserId: 9, TeamId: 1}, 8, 1, 1, AssetImportSame},
		{"团队空间里自己的个人资产要复制", &model.Asset{UserId: 8, TeamId: 0}, 8, 1, 1, "copy"},
		{"个人空间里自己所在团队的队友资产要复制", &model.Asset{UserId: 9, TeamId: 1}, 8, 0, 1, "copy"},
		{"别的团队的资产无权", &model.Asset{UserId: 9, TeamId: 2}, 8, 1, 1, AssetImportMissing},
		{"前成员不能复制原团队素材", &model.Asset{UserId: 8, TeamId: 2}, 8, 0, 0, AssetImportMissing},
		{"本人上传也不能跨团队复制", &model.Asset{UserId: 8, TeamId: 2}, 8, 1, 1, AssetImportMissing},
		{"伪造目标团队不能写入", &model.Asset{UserId: 8, TeamId: 0}, 8, 2, 1, AssetImportMissing},
		{"别人的个人资产无权", &model.Asset{UserId: 9, TeamId: 0}, 8, 0, 0, AssetImportMissing},
		{"已删除", &model.Asset{UserId: 8, TeamId: 0, DeletedAt: deleted}, 8, 0, 0, AssetImportMissing},
		{"不存在", nil, 8, 0, 0, AssetImportMissing},
	}
	for _, c := range cases {
		if got := assetImportDecision(c.asset, c.userId, c.teamId, c.member); got != c.want {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
	}
}

func TestAtomicImportDoesNotWritePartialCopies(t *testing.T) {
	old := model.DB
	m := mockDB(t)
	t.Cleanup(func() { model.SwapDBForTest(old) })
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .team. WHERE id = .*FOR UPDATE").WithArgs(3).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(3))
	m.ExpectQuery("SELECT .* FROM .team_member. WHERE team_id = .*user_id = .*FOR UPDATE").WithArgs(3, 8).
		WillReturnRows(sqlmock.NewRows([]string{"id", "team_id", "user_id"}).AddRow(22, 3, 8))
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*FOR UPDATE").WithArgs(6, 7, 8, 3).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "url"}).AddRow(6, 8, 0, "/upload/a"))
	m.ExpectCommit()
	got, err := ImportCanvasAssets(context.Background(), 8, 3, []int{6, 7}, true, 0)
	if err != nil || got.Copied != 0 || got.Missing != 1 || len(got.Items) != 1 || got.Items[0].From != 7 || got.Items[0].Status != AssetImportMissing {
		t.Fatalf("partial import: %+v, %v", got, err)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAssetImportSerializedByDestinationAndRoot(t *testing.T) {
	old := model.DB
	m := mockDB(t)
	t.Cleanup(func() { model.SwapDBForTest(old) })
	for attempt := 0; attempt < 2; attempt++ {
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .team. WHERE id = .*FOR UPDATE").WithArgs(3).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(3))
		m.ExpectQuery("SELECT .* FROM .team_member. WHERE team_id = .*user_id = .*FOR UPDATE").WithArgs(3, 8).
			WillReturnRows(sqlmock.NewRows([]string{"id", "team_id", "user_id"}).AddRow(22, 3, 8))
		m.ExpectQuery("SELECT .* FROM .asset. WHERE .*id IN .*user_id = .*team_id = 0.*team_id = .*ORDER BY id FOR UPDATE").WithArgs(7, 6, 9, 8, 3).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "import_from", "url"}).
				AddRow(6, 8, 0, 5, "/upload/a").AddRow(7, 8, 0, 5, "/upload/a"))
		rows := sqlmock.NewRows([]string{"id", "import_from", "source_removed_at"})
		if attempt == 1 {
			rows.AddRow(88, 5, 123).AddRow(89, 5, 123)
		}
		m.ExpectQuery("SELECT .* FROM .asset. WHERE .*source = .*import_from IN .*team_id = .*ORDER BY id FOR UPDATE").WithArgs("import", 5, 5, 3).
			WillReturnRows(rows)
		if attempt == 0 {
			m.ExpectExec("INSERT INTO .asset.").WillReturnResult(sqlmock.NewResult(88, 1))
		} else {
			m.ExpectExec("UPDATE .asset. SET .recycle_after.=GREATEST.*WHERE .*id IN .*source_removed_at > 0").
				WithArgs(sqlmock.AnyArg(), 88).WillReturnResult(sqlmock.NewResult(0, 1))
		}
		m.ExpectCommit()
		res, err := ImportAssets(8, 3, []int{7, 6, 7, 9})
		if err != nil || res.Copied != 1-attempt || res.Missing != 1 || len(res.Items) != 3 ||
			res.Items[0].From != 7 || res.Items[0].To != 88 || res.Items[1].To != 88 || res.Items[2].Status != AssetImportMissing {
			t.Fatalf("重试或同源副本不能重复写入: %+v %v", res, err)
		}
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAssetImportLookupErrorDoesNotCreateDuplicate(t *testing.T) {
	old := model.DB
	m := mockDB(t)
	t.Cleanup(func() { model.SwapDBForTest(old) })
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .team_member. JOIN team .* WHERE team_member.user_id = .*FOR UPDATE").WithArgs(8).
		WillReturnRows(sqlmock.NewRows([]string{"team_id"}).AddRow(3))
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*FOR UPDATE").WithArgs(7, 8, 3).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id"}).AddRow(7, 19, 3))
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*source = .*team_id = .*user_id = ").WithArgs("import", 7, 0, 8).
		WillReturnError(errors.New("lookup failure"))
	m.ExpectRollback()
	if res, err := ImportAssets(8, 0, []int{7}); err == nil || res != nil {
		t.Fatalf("副本核验失败必须回滚: %+v", res)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAssetImportMembershipRevoked(t *testing.T) {
	old := model.DB
	m := mockDB(t)
	t.Cleanup(func() { model.SwapDBForTest(old) })
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .team. WHERE id = .*FOR UPDATE").WithArgs(3).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(3))
	m.ExpectQuery("SELECT .* FROM .team_member. WHERE .*FOR UPDATE").WithArgs(3, 8).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectRollback()
	if _, err := ImportAssets(8, 3, []int{7}); !errors.Is(err, model.ErrNotTeamMember) {
		t.Fatalf("退出后不能引入: %v", err)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
