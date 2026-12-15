package model

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// 同一地址的副本在回收站里也算引用：它还能恢复，文件不能删。
// 查询里不能带 deleted_at IS NULL，否则只数得到没删的行。
func TestAssetUrlStillReferencedCountsTrashedCopies(t *testing.T) {
	sqlDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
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

	query := "SELECT count(*) FROM `asset` WHERE url = ? AND id <> ?"
	mock.ExpectQuery(query).WithArgs("https://cdn.example/a.png", 5).
		WillReturnRows(sqlmock.NewRows([]string{"count(*)"}).AddRow(1))
	if !assetUrlStillReferenced("https://cdn.example/a.png", 5) {
		t.Fatal("a trashed copy must keep the file")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if assetUrlStillReferenced("", 5) {
		t.Fatal("empty url is never referenced")
	}
}
