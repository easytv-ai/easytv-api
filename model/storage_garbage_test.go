package model

import (
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// 同一个 key 重复记账不能报唯一键冲突；失败原因截到列宽以内。
func TestAddStorageGarbageIgnoresDuplicateAndTruncates(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: sqlDB, SkipInitializeWithVersion: true}), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	old := DB
	SwapDBForTest(db)
	t.Cleanup(func() { DB = old })

	long := strings.Repeat("错", 400)
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `storage_garbage`")+".*ON DUPLICATE KEY UPDATE").
		WithArgs("2026/12/13/a.mp4", 0, strings.Repeat("错", 255), int64(1800000000), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	if err := AddStorageGarbage("2026/12/13/a.mp4", long, 1800000000); err != nil {
		t.Fatal(err)
	}
	if err := AddStorageGarbage("", "x", 1); err != nil {
		t.Fatal("空 key 应直接忽略")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
