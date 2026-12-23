package providers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestImageTaskTimeout(t *testing.T) {
	for value, want := range map[string]time.Duration{"": 180, "0": 180, "-1": 180, "181": 180, "90": 90} {
		t.Setenv("TASK_IMAGE_TIMEOUT_SECONDS", value)
		if got := imageTaskTimeout(); got != want*time.Second {
			t.Fatalf("timeout %q: %v", value, got)
		}
	}
}

// 模拟网关要求等 10 秒再试，但本次任务只剩 1 秒。到时要走失败和退款事务，不能重发。
func TestImageTimeoutDuringRetryRefunds(t *testing.T) {
	t.Setenv("TASK_IMAGE_TIMEOUT_SECONDS", "1")
	// 全局审计协程使用真实时钟，在模拟时钟之外初始化和恢复。
	defer model.SwapDBForTest(model.DB)
	model.FlushAuditLogs(time.Second)
	previous := gatewayDeclaredKeys
	defer func() { gatewayDeclaredKeys = previous }()
	gatewayDeclaredKeys = func(string) (map[string]bool, bool) { return nil, false }
	synctest.Test(t, func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		db, err := gorm.Open(mysql.New(mysql.Config{Conn: sqlDB, SkipInitializeWithVersion: true}), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		model.DB = db
		mock.ExpectQuery("SELECT .* FROM .model_price.").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1))
		mock.ExpectBegin()
		mock.ExpectExec("UPDATE .generation_task. SET .*WHERE id = ").
			WithArgs(0, "rejected", "图片提交超时，预扣积分已退回，请稍后重试", sqlmock.AnyArg(), "", "failed", 41, "running", "submitting").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery("SELECT .* FROM .generation_task. WHERE id = ").WillReturnRows(
			sqlmock.NewRows([]string{"id", "user_id", "payer_id", "points_frozen", "task_no", "type"}).
				AddRow(41, 8, 8, 5, "GT-041", "image"))
		mock.ExpectExec("UPDATE .generation_task. SET .points_frozen.=.* AND points_frozen > 0").
			WithArgs(0, 41).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO .point_lot.").WillReturnResult(sqlmock.NewResult(8, 1))
		mock.ExpectQuery("SELECT COALESCE.*FROM .point_lot.").WillReturnRows(sqlmock.NewRows([]string{"Total"}).AddRow(100))
		mock.ExpectExec("INSERT INTO .point_log.").WillReturnResult(sqlmock.NewResult(2, 1))
		mock.ExpectCommit()
		mock.ExpectQuery("SELECT .* FROM .generation_task. WHERE id = ").WillReturnRows(sqlmock.NewRows([]string{"id"}))

		p := NewEasyAPIProvider("https://gateway.test", "", nil)
		attempts := 0
		p.client.Transport = streamTransport(func(req *http.Request) (*http.Response, error) {
			attempts++
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"10"}},
				Body:       io.NopCloser(strings.NewReader("{}")),
			}, nil
		})
		start := time.Now()
		p.runImage(&model.GenerationTask{Id: 41, Model: "gpt-image-2", Type: model.TaskTypeImage, Prompt: "test"})
		synctest.Wait()
		if attempts != 1 || time.Since(start) != time.Second {
			t.Fatalf("attempts=%d elapsed=%v", attempts, time.Since(start))
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestImageDownloadUsesRemainingTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		original := resultHTTP
		defer func() { resultHTTP = original }()
		resultHTTP = &http.Client{Timeout: 10 * time.Minute, Transport: streamTransport(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}
		ctx, cancel := context.WithTimeout(context.Background(), imageTaskTimeout())
		defer cancel()
		deadline, _ := ctx.Deadline()
		time.Sleep(time.Until(deadline) - time.Second)
		_, err := openResultContext(ctx, "https://cdn.test/result.png")
		if !errors.Is(err, context.DeadlineExceeded) || !time.Now().Equal(deadline) {
			t.Fatalf("download: err=%v, elapsed past deadline=%v", err, time.Since(deadline))
		}
	})
}
