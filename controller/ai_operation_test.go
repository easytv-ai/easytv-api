package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	mysqlDriver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestAIOperationCompatibility(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/user/subject/describe", nil)
	work := func(context.Context) (any, error) { return gin.H{"value": 42}, nil }
	runAI(c, nil, work)
	if rec.Code != 200 || rec.Body.String() != aiResponse(work) {
		t.Fatalf("unexpected legacy response %s", rec.Body.String())
	}
	raw := aiResponse(func(context.Context) (any, error) { return nil, model.ErrNotTeamMember })
	var reply struct {
		Success bool
		Data    struct{ Reason string }
	}
	if json.Unmarshal([]byte(raw), &reply) != nil || reply.Success || reply.Data.Reason != "team_forbidden" {
		t.Fatal(raw)
	}
	raw = aiResponse(func(context.Context) (any, error) { panic("unexpected") })
	if json.Unmarshal([]byte(raw), &reply) != nil || reply.Success {
		t.Fatal(raw)
	}
}

func TestAIOperationIsolationAndReplay(t *testing.T) {
	const key = "0123456789abcdef"
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/user/screenplay?operation_id="+key, nil)
	c.Set("id", 1)
	id := scopedOperationID(c, key)
	c.Set("id", 2)
	if scopedOperationID(c, key) == id {
		t.Fatal("shared between users")
	}
	c.Set("id", 1)
	c.Set("team_id", 3)
	if scopedOperationID(c, key) == id {
		t.Fatal("shared between workspaces")
	}
	c.Set("team_id", 0)

	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: sqlDB, SkipInitializeWithVersion: true}), &gorm.Config{SkipDefaultTransaction: true})
	if err != nil {
		t.Fatal(err)
	}
	old := model.DB
	model.DB = db
	defer func() { model.DB = old }()
	mock.ExpectExec("INSERT INTO .*ai_operation").WillReturnResult(sqlmock.NewResult(0, 1))
	claimed, err := model.ClaimAIOperation(&model.AIOperation{Id: id, Fingerprint: "test"})
	if err != nil || !claimed {
		t.Fatalf("first claim: %v %v", claimed, err)
	}
	for _, input := range []string{"test", "different"} {
		mock.ExpectExec("INSERT INTO .*ai_operation").WillReturnError(&mysqlDriver.MySQLError{Number: 1062})
		mock.ExpectQuery("SELECT .*ai_operation").WithArgs(id).WillReturnRows(sqlmock.NewRows([]string{"id", "fingerprint", "response"}).AddRow(id, "test", "saved"))
		op := &model.AIOperation{Id: id, Fingerprint: input}
		claimed, err = model.ClaimAIOperation(op)
		if claimed || (input == "test" && (err != nil || op.Response != "saved")) || (input != "test" && err == nil) {
			t.Fatalf("replay %s: %v %v", input, claimed, err)
		}
	}
	mock.ExpectQuery("SELECT .*ai_operation").WithArgs(id).WillReturnRows(sqlmock.NewRows([]string{"id", "created_at"}).AddRow(id, time.Now().Unix()))
	c.Params = gin.Params{{Key: "key", Value: key}}
	GetMyAIOperation(c)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), key) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(rec.Code, rec.Body.String())
	}
	mock.ExpectExec("UPDATE .*ai_operation").WillReturnResult(sqlmock.NewResult(0, 1))
	calls := 0
	finishAI(id, func(context.Context) (any, error) { calls++; return nil, errors.New("failed") })
	if calls != 1 {
		t.Fatal("unexpected execution count")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
