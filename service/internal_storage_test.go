package service

import (
	"testing"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestInternalStorageQuotaIncludesOnlyInternalHolds(t *testing.T) {
	m := reservationDB(t, true)
	t.Setenv("INTERNAL_UPLOAD_GB", "1")
	for _, size := range []int64{7, 8} {
		m.ExpectQuery("SELECT COALESCE.* FROM .asset. WHERE .*user_id = .*auxiliary.*media.*library_category").WithArgs(4).
			WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow((1 << 30) - 10))
		m.ExpectQuery("SELECT COALESCE.* FROM .storage_reservation. WHERE user_id = .*internal = 1.*expires_at > ").WithArgs(4, "held", 100).
			WillReturnRows(sqlmock.NewRows([]string{"held"}).AddRow(3))
		err := checkAssetStorage(model.DB, Quota{StorageBytes: 0}, 4, 0, size, true, 100)
		if (err == nil) != (size == 7) {
			t.Fatalf("size=%d err=%v", size, err)
		}
	}
}
