package service

import (
	"io"
	"testing"

	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

type heldStorage struct{ removed int }

func (*heldStorage) Save(string, io.Reader) (string, error) { return "", nil }
func (s *heldStorage) Remove(string) error                  { s.removed++; return nil }

func TestStorageCleanupHoldsKeysAndNeverRunsOldQueue(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: sqlDB, SkipInitializeWithVersion: true}), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	oldDB, oldStorage := model.DB, DefaultStorage
	s := &heldStorage{}
	model.SwapDBForTest(db)
	DefaultStorage = s
	t.Cleanup(func() { model.SwapDBForTest(oldDB); DefaultStorage = oldStorage })
	if RemoveStored("") {
		t.Fatal("空 key 不应清理")
	}
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO `storage_garbage`.*ON DUPLICATE KEY UPDATE").
		WithArgs("pending-file", 0, sqlmock.AnyArg(), int64(0), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	if RemoveStored("pending-file") {
		t.Fatal("只能登记待核对，不能声称已经删除")
	}
	if removed, failed := RunStorageGarbageSweep(); removed != 0 || failed != 0 || s.removed != 0 {
		t.Fatalf("保护期不能执行文件删除: %d %d %d", removed, failed, s.removed)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestStorageBackendsRefuseDirectRemove(t *testing.T) {
	for _, s := range []Storage{&LocalStorage{}, &QiniuStorage{}, &OSSStorage{}} {
		if err := s.Remove(""); err != model.ErrPurgePaused {
			t.Fatalf("%T: %v", s, err)
		}
	}
}
