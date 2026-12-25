package service

import (
	"context"
	"errors"
	"testing"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func freeUsageMock(t *testing.T) sqlmock.Sqlmock {
	old := model.DB
	m := chatQuotaTestDB(t)
	t.Cleanup(func() {
		if err := m.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		model.SwapDBForTest(old)
	})
	return m
}

func expectAllowance(m sqlmock.Sqlmock, units int, rows int64) {
	m.ExpectBegin()
	m.ExpectExec("INSERT INTO .model_free_usage.*ON DUPLICATE KEY UPDATE").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectExec("UPDATE .model_free_usage.*used.*used . .*WHERE .*user_id.*day.*price_id.*unit.*used <= ").
		WithArgs(units, 12, sqlmock.AnyArg(), 8, "call", 30-units).WillReturnResult(sqlmock.NewResult(0, rows))
	if rows > 0 {
		m.ExpectQuery("SELECT .id. FROM .model_free_usage.*WHERE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(26))
	}
}

func freeTestPrice() *model.ModelPrice {
	return &model.ModelPrice{Id: 8, Type: "text", Model: "chat", FreeEnabled: true, DailyFreeQuota: 30, PointsPerUnit: 5}
}

func TestModelFreeNoSilentCharge(t *testing.T) {
	m := freeUsageMock(t)
	p := freeTestPrice()
	task := &model.GenerationTask{UserId: 12, Type: p.Type, Model: p.Model}
	for _, limit := range []*int{nil, new(int)} {
		expectAllowance(m, 1, 0)
		m.ExpectCommit()
		task.ModelPaidLimit = limit
		var quote *ModelPaymentRequired
		if err := insertPricedTask(task, p, 5); !errors.As(err, &quote) || quote.Points != 5 || task.Id != 0 {
			t.Fatalf("invalid quote %v", err)
		}
	}
	p.FreeEnabled = false
	var quote *ModelPaymentRequired
	if err := insertPricedTask(task, p, 5); !errors.As(err, &quote) {
		t.Fatalf("stale free quote: %v", err)
	}
}

func TestModelFreeInsertRollback(t *testing.T) {
	m := freeUsageMock(t)
	expectAllowance(m, 1, 1)
	failed := errors.New("task rejected")
	m.ExpectExec("INSERT INTO .generation_task").WillReturnError(failed)
	m.ExpectRollback()
	if err := insertPricedTask(&model.GenerationTask{UserId: 12, Type: "text", Model: "chat"}, freeTestPrice(), 5); !errors.Is(err, failed) {
		t.Fatal(err)
	}
}

func TestModelFreeReturnOnce(t *testing.T) {
	m := freeUsageMock(t)
	for _, affected := range []int64{1, 0} {
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .generation_task").WillReturnRows(sqlmock.NewRows([]string{"id", "free_usage_id", "free_units"}).AddRow(4, 26, 8))
		m.ExpectExec("UPDATE .generation_task.*free_units > 0").WithArgs(0, 4).WillReturnResult(sqlmock.NewResult(0, affected))
		if affected > 0 {
			m.ExpectExec("UPDATE .model_free_usage.*used >= ").WithArgs(8, 26, 8).WillReturnResult(sqlmock.NewResult(0, 1))
		}
		m.ExpectCommit()
		if err := model.DB.Transaction(func(tx *gorm.DB) error { _, err := refundTaskPointsTx(tx, 4, "failed"); return err }); err != nil {
			t.Fatal(err)
		}
	}
}

func TestModelFreeTextAndConfirmation(t *testing.T) {
	m := freeUsageMock(t)
	ctx := context.Background()
	p := freeTestPrice()
	points := 5
	expectAllowance(m, 1, 1)
	m.ExpectCommit()
	reservation, err := reserveTextFree(ctx, 12, p, &points)
	if err != nil || points != 0 || reservation.id != 26 {
		t.Fatalf("%v %d %+v", err, points, reservation)
	}
	m.ExpectBegin()
	m.ExpectExec("UPDATE .model_free_usage.*used >= ").WithArgs(1, 26, 1).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	reservation.refund()
	reservation.refund()
	limit := 5
	for _, cost := range []int{5, 6} {
		expectAllowance(m, 1, 0)
		m.ExpectCommit()
		_, err := reserveTextFree(WithModelPaidLimit(ctx, &limit), 12, p, &cost)
		if (err == nil) != (cost == 5) {
			t.Fatalf("limit %d, cost %d, err %v", limit, cost, err)
		}
	}
}

func TestModelFreeUsageUnits(t *testing.T) {
	tts := &model.ModelPrice{Type: "audio", Model: "qwen-audio-3.0-tts-plus", FreeEnabled: true, DailyFreeQuota: 2}
	asr := &model.ModelPrice{Type: "audio", Model: "whisper-1", Unit: "second", Abilities: "transcribe"}
	if got := freeTaskUnits(tts, WithAudioDuration(`{"audio_characters":1}`, "你好啊")); got != 3 {
		t.Fatal(got)
	}
	if got := freeTaskUnits(asr, `{"duration":8}`); got != 8 {
		t.Fatal(got)
	}
	tts.Id = 9
	if id, err := model.ReserveModelFree(nil, tts, 12, "2026-12-25", 3); err != nil || id != 0 {
		t.Fatal(id, err)
	}
	m := freeUsageMock(t)
	m.ExpectQuery("SELECT .* FROM .model_free_usage.*user_id.*day").WithArgs(12, "2026-12-25").WillReturnRows(sqlmock.NewRows([]string{"price_id", "used", "unit"}).AddRow(8, 31, "call").AddRow(9, 1, "character"))
	left, err := model.ModelFreeRemaining(12, "2026-12-25", []*model.ModelPrice{freeTestPrice(), tts})
	if err != nil || left[8] != 0 || left[9] != 1 {
		t.Fatal(left, err)
	}
}

func TestModelFreeTranscribeActualSeconds(t *testing.T) {
	m := freeUsageMock(t)
	for _, rows := range []int64{1, 0} {
		m.ExpectBegin()
		m.ExpectExec("UPDATE .generation_task.*free_units = .*free_usage_id > 0").WithArgs(8, 4, model.TaskStatusRunning, 60).WillReturnResult(sqlmock.NewResult(0, rows))
		if rows == 1 {
			m.ExpectQuery("SELECT .free_usage_id. FROM .generation_task").WillReturnRows(sqlmock.NewRows([]string{"free_usage_id"}).AddRow(26))
			m.ExpectExec("UPDATE .model_free_usage.*used >= ").WithArgs(52, 26, 52).WillReturnResult(sqlmock.NewResult(0, 1))
		}
		m.ExpectCommit()
		settleTranscribePoints(&model.MediaJob{TaskId: 4}, &transcribeSpec{FreeSeconds: 60, Duration: 60}, nil, 7.8)
	}
}

func TestModelFreeTaskSuccess(t *testing.T) {
	m := freeUsageMock(t)
	expectAllowance(m, 1, 1)
	m.ExpectExec("INSERT INTO .generation_task").WillReturnResult(sqlmock.NewResult(11, 1))
	m.ExpectCommit()
	m.ExpectQuery("SELECT count.*FROM .*").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	task := &model.GenerationTask{UserId: 12, Type: "text", Model: "chat"}
	if err := insertPricedTask(task, freeTestPrice(), 5); err != nil || task.Id != 11 || task.PointsFrozen != 0 || task.FreeUsageId != 26 || task.FreeUnits != 1 {
		t.Fatal(task, err)
	}
}

func TestModelFreeGatewayWriteIsolation(t *testing.T) {
	m := freeUsageMock(t)
	p := freeTestPrice()
	for _, write := range []func(*model.ModelPrice, map[string]any) error{model.UpdateGatewayPriceFields, model.UpdateGatewayParams} {
		m.ExpectBegin()
		m.ExpectExec("UPDATE .model_price. SET .points_per_unit.=.,.updated_at.=. WHERE").WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectCommit()
		err := write(p, map[string]any{"points_per_unit": 7, "free_enabled": false, "daily_free_quota": 0})
		if err != nil {
			t.Fatal(err)
		}
	}
}
