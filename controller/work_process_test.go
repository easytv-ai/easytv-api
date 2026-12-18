package controller

import (
	"testing"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestLegacyProcessReadChecksLiveGrant(t *testing.T) {
	mock := publicationMock(t)
	w := &model.Work{Id: 9, UserId: 2, CanvasId: 7, Status: model.WorkStatusPublished, ShowProcess: true}
	mock.ExpectQuery("SELECT .* FROM .canvas. .*EXISTS .*snapshot_id.*").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "name", "graph"}).AddRow(7, 2, "published", model.EmptyCanvasGraph))
	result, err := readWorkProcess(w)
	if err != nil || result.Canvas["name"] != "published" {
		t.Fatalf("process=%v err=%v", result, err)
	}
	mock.ExpectQuery("SELECT .* FROM .canvas. .*EXISTS .*snapshot_id.*").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	if _, err = readWorkProcess(w); err == nil {
		t.Fatal("旧链接在冻结后不得另查私有画布")
	}
}
