package model

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestMediaPoolHeartbeat(t *testing.T) {
	mock := mockMediaDB(t)
	t.Setenv("WORKER_TAG", "blue")
	mock.ExpectExec("INSERT INTO media_worker_pool").WithArgs("blue").WillReturnResult(sqlmock.NewResult(0, 1))
	if err := TouchMediaWorkerPool(); err != nil {
		t.Fatal(err)
	}
	for _, count := range []int{1, 0} {
		mock.ExpectQuery("SELECT count.*media_worker_pool.*tag = .*last_seen >= UNIX_TIMESTAMP").WithArgs("blue", MediaWorkerTTL).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(count))
		if MediaWorkerOnline() != (count > 0) {
			t.Fatal("wrong pool state")
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestClaimPipelineJobOnce(t *testing.T) {
	mock := mockMediaDB(t)
	t.Setenv("WORKER_TAG", "blue")
	for _, affected := range []int64{1, 0} {
		mock.ExpectBegin()
		mock.ExpectExec("UPDATE .*media_job.*WHERE id = .*task_id = .*engine = .*status = .*worker_tag = ").
			WithArgs(sqlmock.AnyArg(), MediaStatusRunning, 7, 8, MediaEnginePipeline, MediaStatusQueued, "blue").WillReturnResult(sqlmock.NewResult(0, affected))
		mock.ExpectCommit()
		if ClaimPipelineJob(7, 8) != (affected == 1) {
			t.Fatal("wrong claim result")
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
