package service

import (
	"errors"
	"strings"
	"testing"
	"time"

	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func reservationDB(t *testing.T, tracked bool) sqlmock.Sqlmock {
	t.Helper()
	old := model.DB
	m := mockDB(t)
	t.Cleanup(func() {
		model.SwapDBForTest(old)
		if err := m.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
	})
	if tracked {
		if err := model.RegisterStorageTracking(model.DB); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

func TestUploadReservationKeyAndPayload(t *testing.T) {
	a := &model.Asset{UserId: 4, TeamId: 9, StorageKey: "first", Size: 3, Name: "a.png"}
	reader := strings.NewReader("abc")
	first, err := uploadReservationRow(a, "retry", reader)
	if err != nil || reader.Len() != 3 {
		t.Fatalf("应重新定位到文件开头: %v", err)
	}
	a.StorageKey = "second"
	second, _ := uploadReservationRow(a, "retry", strings.NewReader("abc"))
	changed, _ := uploadReservationRow(a, "retry", strings.NewReader("abd"))
	a.TeamId = 0
	personal, _ := uploadReservationRow(a, "retry", strings.NewReader("abc"))
	if first.RequestHash != second.RequestHash || first.Attempt == second.Attempt || first.PayloadHash != second.PayloadHash ||
		first.PayloadHash == changed.PayloadHash || first.RequestHash == personal.RequestHash {
		t.Fatal("请求范围、文件或尝试代次未区分")
	}
}

func TestUploadReservationProjectAccess(t *testing.T) {
	p := &model.Project{Id: 5, UserId: 2, TeamId: 9}
	viewer := &model.TeamMember{TeamId: 9, Role: model.TeamRoleMember, Permission: model.TeamPermViewer}
	editor := &model.TeamMember{TeamId: 9, Role: model.TeamRoleMember, Permission: model.TeamPermEditor}
	if uploadProjectWritable(4, p, viewer) || !uploadProjectWritable(4, p, editor) ||
		!uploadProjectWritable(2, p, viewer) || uploadProjectWritable(2, p, nil) {
		t.Fatal("项目上传必须遵循当前团队成员和项目编辑权限")
	}
	asset := &model.Asset{UserId: 2, ProjectId: 5, TeamId: 9, StorageKey: "new", Size: 3}
	first, _ := uploadReservationRow(asset, "retry", strings.NewReader("abc"))
	asset.TeamId = 0
	retry, _ := uploadReservationRow(asset, "retry", strings.NewReader("abc"))
	if first.RequestHash != retry.RequestHash || first.TeamId == retry.TeamId {
		t.Fatal("跨空间移动后的重试应命中并校验原请求，而非发起新上传")
	}
}

func TestUploadReservationProjectRecheckedAtCommit(t *testing.T) {
	for _, mode := range []string{"recycled", "viewer", "moved"} {
		t.Run(mode, func(t *testing.T) {
			m := reservationDB(t, false)
			r := UploadReservation{row: &model.StorageReservation{RequestHash: "request", UserId: 4, TeamId: 9, ProjectId: 5, Attempt: uploadDigest("obj"), State: "held", Bytes: 20, ExpiresAt: time.Now().Unix() + 120}}
			asset := &model.Asset{StorageKey: "obj", Size: 20, UserId: 4, TeamId: 9, ProjectId: 5}
			permission := model.TeamPermEditor
			if mode == "viewer" {
				permission = model.TeamPermViewer
			}
			m.ExpectBegin()
			m.ExpectQuery("SELECT .* FROM .team_member. WHERE .*FOR UPDATE").WithArgs(9, 4).
				WillReturnRows(sqlmock.NewRows([]string{"user_id", "team_id", "role", "permission"}).AddRow(4, 9, model.TeamRoleMember, permission))
			rows := sqlmock.NewRows([]string{"id", "user_id", "team_id"})
			switch mode {
			case "viewer":
				rows.AddRow(5, 2, 9)
			case "moved":
				rows.AddRow(5, 4, 0)
			}
			m.ExpectQuery("SELECT .* FROM .project. WHERE .*id = .*team_id = .*deleted_at.*IS NULL.*FOR UPDATE").WithArgs(5, 9).WillReturnRows(rows)
			m.ExpectRollback()
			if err := r.Commit(asset); !errors.Is(err, model.ErrNotFound) {
				t.Fatalf("失去项目权限后不应入库: %v", err)
			}
			m.ExpectBegin()
			m.ExpectExec("UPDATE .storage_reservation. SET .*WHERE request_hash = .*attempt = .*state = ").
				WithArgs("released", sqlmock.AnyArg(), "request", uploadDigest("obj"), "held").WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectCommit()
			r.Release()
		})
	}
}

func TestUploadReservationFresh(t *testing.T) {
	m := reservationDB(t, true)
	r := &model.StorageReservation{UserId: 4, RequestHash: "new", Attempt: "attempt", State: model.ReservationHeld, Bytes: 20}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .user. WHERE .*FOR UPDATE").WithArgs(4).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(4))
	m.ExpectQuery("SELECT .* FROM .storage_reservation. WHERE request_hash = .*").WithArgs("new").
		WillReturnRows(sqlmock.NewRows([]string{"request_hash"}))
	m.ExpectQuery("SELECT COALESCE.* FROM .asset. WHERE ").WithArgs(4).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(65))
	m.ExpectQuery("SELECT COALESCE.* FROM .user_prompt. WHERE ").WithArgs(4).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(10))
	m.ExpectQuery("SELECT COALESCE.* FROM .storage_reservation. WHERE .*expires_at > ").WithArgs(4, "held", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(5))
	m.ExpectExec("INSERT INTO .storage_reservation. ").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		_, err := reserveUploadTx(tx, Quota{StorageBytes: 100, userIds: []int{4}}, r)
		return err
	})
	if err != nil || r.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("有效期错误或满额边界失败: %+v %v", r, err)
	}
}

func TestUploadReservationTeamLimitIncludesOtherMembers(t *testing.T) {
	m := reservationDB(t, true)
	q := Quota{userIds: []int{4, 7}, StorageBytes: 100}
	r := &model.StorageReservation{RequestHash: "request", UserId: 4, TeamId: 9, Bytes: 20}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .team_member. WHERE .*FOR UPDATE").WithArgs(9, 4).
		WillReturnRows(sqlmock.NewRows([]string{"user_id", "team_id"}).AddRow(4, 9))
	m.ExpectQuery("SELECT .* FROM .user. WHERE .*id IN .*ORDER BY id FOR UPDATE").WithArgs(4, 7).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(4).AddRow(7))
	m.ExpectQuery("SELECT .* FROM .storage_reservation. WHERE request_hash = .*").WithArgs("request").
		WillReturnRows(sqlmock.NewRows([]string{"request_hash"}))
	m.ExpectQuery("SELECT COALESCE.* FROM .asset. WHERE .*user_id IN ").WithArgs(4, 7).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(70))
	m.ExpectQuery("SELECT COALESCE.* FROM .storage_reservation. WHERE .*user_id IN .*state = .*expires_at > ").WithArgs(4, 7, "held", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(11))
	m.ExpectRollback()
	err := model.DB.Transaction(func(tx *gorm.DB) error { _, err := reserveUploadTx(tx, q, r); return err })
	if err == nil || !strings.Contains(err.Error(), "空间不足") {
		t.Fatalf("其他成员的预占也应计入: %v", err)
	}
}

func TestUploadReservationRetryAndStaleRelease(t *testing.T) {
	m := reservationDB(t, true)
	q := Quota{userIds: []int{4}, StorageBytes: 100}
	r := &model.StorageReservation{RequestHash: "request", UserId: 4, Attempt: "new", State: "held", Bytes: 20}
	lock := func(state string, expires int64, id int) {
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .user. WHERE .*FOR UPDATE").WithArgs(4).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(4))
		m.ExpectQuery("SELECT .* FROM .storage_reservation. WHERE request_hash = .*").WithArgs("request").
			WillReturnRows(sqlmock.NewRows([]string{"request_hash", "user_id", "state", "expires_at", "asset_id", "bytes"}).AddRow("request", 4, state, expires, id, 20))
	}
	lock("held", time.Now().Unix()+120, 0)
	m.ExpectRollback()
	err := model.DB.Transaction(func(tx *gorm.DB) error { _, err := reserveUploadTx(tx, q, r); return err })
	if err == nil || !strings.Contains(err.Error(), "正在上传") {
		t.Fatalf("不能重复占用: %v", err)
	}
	lock("held", 1, 0)
	m.ExpectQuery("SELECT COALESCE.* FROM .asset. WHERE ").WithArgs(4).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(70))
	m.ExpectQuery("SELECT COALESCE.* FROM .user_prompt. WHERE ").WithArgs(4).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(10))
	m.ExpectQuery("SELECT COALESCE.* FROM .storage_reservation. WHERE .*expires_at > ").WithArgs(4, "held", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(0))
	m.ExpectExec("UPDATE .storage_reservation. SET .*attempt.*expires_at.*state.*WHERE .*request_hash").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	if err := model.DB.Transaction(func(tx *gorm.DB) error { _, err := reserveUploadTx(tx, q, r); return err }); err != nil {
		t.Fatal(err)
	}
	stale := UploadReservation{row: &model.StorageReservation{RequestHash: "request", Attempt: "old", State: "held"}}
	m.ExpectBegin()
	m.ExpectExec("UPDATE .storage_reservation. SET .*WHERE request_hash = .*attempt = .*state = ").
		WithArgs("released", sqlmock.AnyArg(), "request", "old", "held").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectCommit()
	stale.Release()
	lock("committed", 1, 33)
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*id = .*user_id = .*team_id = ").WithArgs(33, 4, 0).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(33))
	m.ExpectCommit()
	var existing *model.Asset
	err = model.DB.Transaction(func(tx *gorm.DB) error { var err error; existing, err = reserveUploadTx(tx, q, r); return err })
	if err != nil || existing == nil || existing.Id != 33 {
		t.Fatalf("已成功的重试应复用资产: %+v %v", existing, err)
	}
}

func TestUploadReservationAtomicCommit(t *testing.T) {
	for _, ok := range []bool{false, true} {
		m := reservationDB(t, false)
		r := UploadReservation{row: &model.StorageReservation{RequestHash: "request", UserId: 4, Attempt: uploadDigest("obj"), State: "held", Bytes: 20, ExpiresAt: time.Now().Unix() + 120}}
		asset := &model.Asset{StorageKey: "obj", Size: 20, UserId: 4}
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .user. WHERE .*FOR UPDATE").WithArgs(4).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(4))
		m.ExpectExec("INSERT INTO .asset. ").WillReturnResult(sqlmock.NewResult(23, 1))
		var affected int64
		if ok {
			affected = 1
		}
		m.ExpectExec("UPDATE .storage_reservation. SET .*WHERE .*request_hash = .*attempt = .*state = .*expires_at > ").WillReturnResult(sqlmock.NewResult(0, affected))
		if ok {
			m.ExpectCommit()
		} else {
			m.ExpectRollback()
		}
		err := r.Commit(asset)
		if ok && err != nil || !ok && !errors.Is(err, errUploadExpired) {
			t.Fatalf("失去预占必须同步回滚资产: %v", err)
		}
		if ok {
			r.Release()
		}
	}
}
