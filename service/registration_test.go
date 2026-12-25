package service

import (
	"easytv-api/model"
	"easytv-api/setting"
	"errors"
	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
	"testing"
	"time"
)

func TestRegistrationTransaction(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		count, limit, points int
		oauth, failed        bool
	}{
		{"limit", 2, 2, 13, false, false}, {"last_slot", 1, 2, 13, false, false}, {"unlimited_no_gift", 100, 0, 0, false, false},
		{"oauth_gift", 0, 1, 19, true, false}, {"rollback_gift", 0, 1, 19, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := mediaMockDB(t)
			now := time.Date(2026, 10, 1, 12, 30, 0, 0, model.CheckinLocation)
			cfg := setting.GrowthConfig{SignupDailyIpLimit: tc.limit, SignupPoints: tc.points, SignupValidDays: 3}
			u := &model.User{Username: "test@example.invalid"}
			r := Registration{IP: "192.0.2.1"}
			m.ExpectBegin()
			if tc.limit > 0 {
				m.ExpectQuery("SELECT count.*track_event").WithArgs("register", r.IP, now.Add(-12*time.Hour-30*time.Minute).Unix()).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(tc.count))
			}
			blocked := tc.limit > 0 && tc.count >= tc.limit
			if !blocked {
				m.ExpectExec("INSERT INTO .*user").WillReturnResult(sqlmock.NewResult(7, 1))
				if tc.oauth {
					r.OAuth = &model.UserOAuth{Provider: "github", ProviderUserId: "test"}
					m.ExpectExec("INSERT INTO .*user_oauth").WillReturnResult(sqlmock.NewResult(2, 1))
				}
				m.ExpectExec("INSERT INTO .*track_event").WillReturnResult(sqlmock.NewResult(3, 1))
				if tc.points > 0 {
					if err := model.DB.Callback().Create().Before("gorm:create").Register("test:check_lot", func(tx *gorm.DB) {
						if lot, ok := tx.Statement.Dest.(*model.PointLot); ok && (lot.Points != tc.points || lot.UserId != 7 || lot.ExpiresAt != now.Add(72*time.Hour).Unix()) {
							t.Errorf("wrong lot %+v", lot)
						}
					}); err != nil {
						t.Fatal(err)
					}
					if tc.failed {
						m.ExpectExec("INSERT INTO .*point_lot").WillReturnError(errors.New("lot failed"))
					} else {
						m.ExpectExec("INSERT INTO .*point_lot").WillReturnResult(sqlmock.NewResult(4, 1))
						m.ExpectQuery("SELECT .*point_lot").WillReturnRows(sqlmock.NewRows([]string{"total"}).AddRow(tc.points))
						m.ExpectExec("INSERT INTO .*point_log").WillReturnResult(sqlmock.NewResult(5, 1))
					}
				}
			}
			if blocked || tc.failed {
				m.ExpectRollback()
			} else {
				m.ExpectCommit()
			}
			err := model.DB.Transaction(func(tx *gorm.DB) error { return registerTx(tx, u, r, 0, cfg, now) })
			if errors.Is(err, ErrRegistrationLimit) != blocked || (err != nil) != (blocked || tc.failed) {
				t.Fatal(err)
			}
			if tc.oauth && r.OAuth.UserId != 7 {
				t.Fatal("missing OAuth user")
			}
		})
	}
}
func TestGrowthSummaryConfiguredAndHistorical(t *testing.T) {
	cfg := setting.GrowthConfig{TaskValidDays: 9, TaskPoints: map[string]int{"first_canvas": 5, "first_video": 10, "first_work": 20, "first_invite": 100}}
	if s := taskSummary(cfg, nil); s.TotalPoints != 135 || s.ValidDays != 9 || len(s.Tasks) != 4 {
		t.Fatal(s)
	}
	cfg.TaskPoints["first_video"] = 0
	s := taskSummary(cfg, map[string]*model.UserTask{"first_canvas": {Points: 50}, "bind_wechat": {Points: 10}})
	if s.TotalPoints != 170 || s.EarnedPoints != 50 || s.Done != 1 || len(s.Tasks) != 3 {
		t.Fatal(s)
	}
	if s = taskSummary(setting.GrowthConfig{}, nil); s.Tasks == nil || len(s.Tasks) != 0 {
		t.Fatal(s)
	}
}

func TestRegistrationSerializesSameIP(t *testing.T) {
	m := mediaMockDB(t)
	r := Registration{IP: "192.0.2.7"}
	cfg := setting.GrowthConfig{SignupDailyIpLimit: 1}
	for i := 0; i < 2; i++ {
		m.ExpectQuery("SELECT GET_LOCK").WithArgs("easytv.signup:" + r.IP).WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
		m.ExpectBegin()
		m.ExpectQuery("SELECT count.*track_event").WithArgs("register", r.IP, sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(i))
		if i == 0 {
			m.ExpectExec("INSERT INTO .*user").WillReturnResult(sqlmock.NewResult(7, 1))
			m.ExpectExec("INSERT INTO .*track_event").WillReturnResult(sqlmock.NewResult(3, 1))
			m.ExpectCommit()
		} else {
			m.ExpectRollback()
		}
		m.ExpectExec("SELECT RELEASE_LOCK").WithArgs("easytv.signup:" + r.IP).WillReturnResult(sqlmock.NewResult(0, 0))
		err := createRegistration(&model.User{Username: "test@example.invalid"}, r, 0, cfg)
		if (i == 0 && err != nil) || (i == 1 && !errors.Is(err, ErrRegistrationLimit)) {
			t.Fatal(err)
		}
	}
}

func TestRegistrationClosedBeforeInsert(t *testing.T) {
	old, _ := model.CachedSetting("RegisterEnabled")
	model.SetSettingCache("RegisterEnabled", "false")
	t.Cleanup(func() { model.SetSettingCache("RegisterEnabled", old) })
	for _, r := range []Registration{{}, {OAuth: &model.UserOAuth{Provider: "github"}}} {
		gift, err := RegisterUser(&model.User{}, r)
		if gift != nil || !errors.Is(err, ErrRegistrationClosed) {
			t.Fatal(gift, err)
		}
	}
}

func TestTaskGrantOnce(t *testing.T) {
	m := mediaMockDB(t)
	for i := 0; i < 2; i++ {
		m.ExpectBegin()
		m.ExpectExec("INSERT IGNORE INTO user_task").WithArgs(9, "first_canvas", 5, sqlmock.AnyArg(), sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(1, int64(1-i)))
		if i == 0 {
			m.ExpectExec("INSERT INTO .*point_lot").WillReturnResult(sqlmock.NewResult(1, 1))
			m.ExpectQuery("SELECT .*point_lot").WillReturnRows(sqlmock.NewRows([]string{"total"}).AddRow(5))
			m.ExpectExec("INSERT INTO .*point_log").WillReturnResult(sqlmock.NewResult(1, 1))
		}
		m.ExpectCommit()
		if grantGrowthTaskOnce(9, "first_canvas", 5, 7) != (i == 0) {
			t.Fatal("expected one reward")
		}
	}
}

func TestIndependentInviteLimit(t *testing.T) {
	m := mediaMockDB(t)
	cfg := setting.GrowthConfig{SignupDailyIpLimit: 10, InviteDailyIpLimit: 1}
	r := Registration{IP: "192.0.2.11", Attr: model.Attribution{AffCode: "REF123"}}
	for invited, want := range []int{8, 0} {
		m.ExpectBegin()
		m.ExpectQuery("SELECT count.*track_event.*user_id > 0$").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(6))
		m.ExpectQuery("SELECT count.*track_event.*aff_code <> ''").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(invited))
		m.ExpectExec("INSERT INTO .*user").WillReturnResult(sqlmock.NewResult(20, 1))
		if want != 0 {
			m.ExpectExec("UPDATE .*user.*aff_count").WillReturnResult(sqlmock.NewResult(0, 1))
		}
		m.ExpectExec("INSERT INTO .*track_event").WillReturnResult(sqlmock.NewResult(3, 1))
		m.ExpectCommit()
		u := &model.User{Username: "new@example.invalid"}
		err := model.DB.Transaction(func(tx *gorm.DB) error { return registerTx(tx, u, r, 8, cfg, time.Now()) })
		if err != nil || u.InviterId != want {
			t.Fatalf("invited=%d inviter=%d err=%v", invited, u.InviterId, err)
		}
	}
}
