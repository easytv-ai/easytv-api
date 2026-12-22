package service

import (
	"testing"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestUploadBurstIgnoresHistoricalStorage(t *testing.T) {
	m := reservationDB(t, true)
	t.Setenv("UPLOAD_BURST_MB", "1")
	for _, size := range []int64{7, 8} {
		m.ExpectQuery("SELECT COALESCE.* FROM .storage_reservation. WHERE user_id = .*updated_at > ").WithArgs(4, 100).
			WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow((1 << 20) - 7))
		if err := checkUploadBurst(model.DB, 4, size, 400); (err == nil) != (size == 7) {
			t.Fatalf("size=%d err=%v", size, err)
		}
	}
}
