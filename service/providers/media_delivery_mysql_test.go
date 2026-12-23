package providers

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"
)

// 仅在显式指定的本机一次性测试库执行，真实预扣、入库、退款和对账；网关和存储均为测试服务。
func TestDeliveryMySQL(t *testing.T) {
	port := os.Getenv("EASYTV_DELIVERY_TEST_PORT")
	if port == "" {
		t.Skip("requires isolated local easytv_asset_lab")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1024 || n > 65535 {
		t.Fatal("invalid port")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SQL_DSN", "root@tcp(127.0.0.1:"+port+")/easytv_asset_lab?parseTime=true&charset=utf8mb4")
	defer model.SwapDBForTest(model.DB)
	must(model.InitAssetLabDB())
	baseline, err := model.DeliveryTotals()
	must(err)
	db := model.DB
	pre := service.DefaultStorage
	defer func() { service.DefaultStorage = pre }()
	previous := gatewayDeclaredKeys
	defer func() { gatewayDeclaredKeys = previous }()
	gatewayDeclaredKeys = func(string) (map[string]bool, bool) { return nil, false }
	var b bytes.Buffer
	must(png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 4))))
	for _, kind := range []string{"image", "video"} {
		for _, mode := range []string{"recover", "timeout", "bad_output", "rejected", "lost_ack", "storage_down"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				data := b.Bytes()
				if kind == "video" && (mode == "recover" || mode == "storage_down") {
					path := os.Getenv("EASYTV_DELIVERY_TEST_MP4")
					if path == "" {
						t.Skip("requires MP4 fixture")
					}
					var err error
					data, err = os.ReadFile(path)
					must(err)
				}
				if mode == "bad_output" {
					data = []byte("invalid media")
				}
				var posts, queries, puts, reads, bills atomic.Int32
				var srv *httptest.Server
				srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					path := r.URL.Path
					switch {
					case r.Method == "POST":
						posts.Add(1)
						w.Header().Set("X-EasyAPI-Request-Id", "test-request")
						if mode == "lost_ack" {
							w.WriteHeader(503)
							return
						}
						if kind == "image" && path == "/v1/images/tasks" {
							fmt.Fprint(w, `{"code":"success","data":{"task_id":"job","status":"QUEUED"}}`)
							return
						}
						if kind == "video" && path == "/v1/videos" {
							fmt.Fprint(w, `{"id":"job","status":"queued"}`)
							return
						}
						t.Errorf("unexpected create %s", path)
					case path == "/v1/generation":
						if r.URL.Query().Get("id") != "test-request" {
							t.Error("wrong billing reference")
						}
						if bills.Add(1) == 1 {
							w.WriteHeader(404)
							return
						}
						fmt.Fprint(w, `{"data":{"id":"test-request","total_cost":0.125}}`)
					case path == "/v1/images/tasks/job" || path == "/v1/videos/job":
						n := queries.Add(1)
						if mode == "recover" && n == 1 {
							w.WriteHeader(404)
							return
						}
						status := "SUCCESS"
						if mode == "rejected" {
							status = "FAILURE"
						}
						if mode == "timeout" && n == 1 || mode == "recover" && n == 2 {
							status = "IN_PROGRESS"
						}
						if kind == "image" {
							fmt.Fprintf(w, `{"code":"success","data":{"task_id":"job","status":%q,"images":[{"b64_json":%q}]}}`, status, base64.StdEncoding.EncodeToString(data))
						} else {
							fmt.Fprintf(w, `{"id":"job","status":%q,"download_url":%q}`, status, srv.URL+"/clip")
						}
					case path == "/clip":
						w.Header().Set("Content-Type", "video/mp4")
						w.Write(data)
					case r.Method == "PUT":
						actual, err := io.ReadAll(r.Body)
						if err != nil || !bytes.Equal(actual, data) {
							t.Error("corrupt transfer")
						}
						if puts.Add(1) == 1 || mode == "storage_down" {
							w.WriteHeader(503)
							return
						}
						w.WriteHeader(200)
					default:
						if reads.Add(1) == 1 {
							w.WriteHeader(403)
							return
						}
						http.ServeContent(w, r, "out", time.Time{}, bytes.NewReader(data))
					}
				}))
				defer srv.Close()
				service.DefaultStorage = service.NewOSSStorageFromEnv(func(key, fallback string) string {
					switch key {
					case "OSS_BASE_URL":
						return srv.URL
					case "OSS_BUCKET", "OSS_ACCESS_KEY_ID", "OSS_ACCESS_KEY_SECRET":
						return "fixture"
					}
					return fallback
				}, func(_ string, _ bool) bool { return true }).WithAPIBase(srv.URL)
				p := NewEasyAPIProvider(srv.URL, "", nil)
				user := 8881001
				task := &model.GenerationTask{UserId: user, Type: kind, Prompt: "local test", Model: "", Provider: "easyapi"}
				must(task.Insert())
				_, err := model.GrantPoints(db, user, model.LotSourceGift, 10, common.GetTimestamp()+86400, 0, 0, model.PointLogGrant, "system", task.TaskNo, "fixture", 0)
				must(err)
				before := model.GetPointsBalance(db, user)
				must(service.FreezeTaskPoints(task, 10))
				must(model.StartMediaDelivery(task.Id))
				if err := model.StartMediaDelivery(task.Id); !errors.Is(err, model.ErrTaskStatus) {
					t.Fatal("duplicate submit was accepted", err)
				}
				if kind == "image" {
					p.runImage(task)
				} else {
					p.runVideo(task)
				}
				load := func() *model.GenerationTask { v, err := model.GetTaskById(task.Id); must(err); return v }
				row := load()
				if row.DeliveryPoints != 10 || row.ProviderRequestId != "test-request" {
					t.Fatalf("missing receipt: %+v", row)
				}
				if !errors.Is(service.FailTask(task.Id, "stale submitter"), model.ErrTaskStatus) ||
					!errors.Is(service.RejectSubmission(task.Id, "", "late rejection"), model.ErrTaskStatus) {
					t.Fatal("stale failure refunded active task")
				}
				tick := func() {
					v := load()
					must(NewEasyAPIProvider(srv.URL, "", nil).deliver(v, v.DeliveryNext))
					row = load()
				}
				if mode == "recover" {
					// 跨过旧版图片 3 分钟和视频 30 分钟的期限，通用扫描也不能退款。
					must(db.Model(row).Update("started_at", common.GetTimestamp()-1900).Error)
					old, err := model.GetStaleTasks(common.GetTimestamp(), common.GetTimestamp()-1800, 100)
					must(err)
					for _, v := range old {
						if v.Id == row.Id {
							t.Fatal("managed delivery selected for stale refund")
						}
					}
					row = load()
					var wg sync.WaitGroup
					for i := 0; i < 6; i++ {
						v := *row
						wg.Add(1)
						go func() {
							defer wg.Done()
							err := p.deliver(&v, v.DeliveryNext)
							if err != nil && !errors.Is(err, model.ErrTaskStatus) {
								t.Error(err)
							}
						}()
					}
					wg.Wait()
					row = load()
					if row.Status != "running" || queries.Load() != 1 || row.DeliveryState != model.DeliveryConfirming {
						t.Fatal("lost claim or early refund", queries.Load(), row.DeliveryState)
					}
					tick()
					if row.Status != "running" || row.DeliveryState != model.DeliveryConfirming || row.PointsFrozen != 10 {
						t.Fatal("soft timeout refunded active generation")
					}
					tick()
					if row.DeliveryState != model.DeliverySaving || row.ResultAssetId != 0 || puts.Load() != 1 {
						t.Fatal("storage retry", row.DeliveryState, puts.Load())
					}
					tick()
					if row.DeliveryState != model.DeliveryStored || row.ResultAssetId != 0 || puts.Load() != 2 {
						t.Fatal("readability check", row.DeliveryState, puts.Load())
					}
					tick()
					if row.Status != "succeeded" || row.ResultAssetId == 0 || row.CostPoints != 10 || posts.Load() != 1 || puts.Load() != 2 || queries.Load() != 3 {
						t.Fatalf("recovery failed: %+v posts=%d writes=%d", row, posts.Load(), puts.Load())
					}
					if !errors.Is(service.FailTask(row.Id, "stale failure"), model.ErrTaskStatus) {
						t.Fatal("success refunded")
					}
				} else {
					if mode == "timeout" {
						must(db.Model(row).Update("delivery_until", common.GetTimestamp()-1).Error)
					}
					tick()
					if mode == "storage_down" || mode == "bad_output" {
						if row.Status != "running" || row.DeliveryState != model.DeliverySaving {
							t.Fatal("premature terminal state", row.DeliveryState)
						}
						must(db.Model(row).Update("delivery_until", common.GetTimestamp()-1).Error)
						tick()
					}
					if row.Status != "failed" || row.PointsFrozen != 0 || row.CostPoints != 0 || row.ResultAssetId != 0 || model.GetPointsBalance(db, user) != before || strings.Contains(row.ErrorMsg, "http") || posts.Load() != 1 {
						t.Fatalf("refund failed: %+v", row)
					}
					if !errors.Is(service.FailTask(row.Id, "duplicate refund"), model.ErrTaskStatus) {
						t.Fatal("duplicate refund accepted")
					}
					if mode != "rejected" {
						tick()
						if row.DeliveryState == model.DeliveryFree || row.DeliveryNext == 0 {
							t.Fatal("missing invoice treated as zero cost")
						}
						tick()
						if row.DeliveryState != model.DeliveryBilled || row.ProviderCostUSD != 0.125 || row.DeliveryNext != 0 || row.Status != "failed" || model.GetPointsBalance(db, user) != before {
							t.Fatal("bad reconciliation", row.DeliveryState, row.ProviderCostUSD)
						}
					}
				}
				// 按任务单号核验净扣分，首条视频奖励属于另一笔业务。
				var net int64
				must(db.Model(&model.PointLog{}).Where("biz_no=? AND biz_type=?", task.TaskNo, model.PointsBizTask).Select("COALESCE(SUM(amount),0)").Scan(&net).Error)
				if net != -int64(row.CostPoints) {
					t.Fatalf("wallet net=%d, charged=%d", net, row.CostPoints)
				}
				var assets, refunds, settles int64
				must(db.Model(&model.Asset{}).Where("task_id=?", task.Id).Count(&assets).Error)
				must(db.Model(&model.PointLog{}).Where("biz_no=? AND type='unfreeze'", task.TaskNo).Count(&refunds).Error)
				must(db.Model(&model.PointLog{}).Where("biz_no=? AND type='settle'", task.TaskNo).Count(&settles).Error)
				if assets != settles || refunds+settles != 1 || (mode == "recover") != (assets == 1) {
					t.Fatalf("assets=%d settle=%d refund=%d", assets, settles, refunds)
				}
			})
		}
	}
	sums, err := model.DeliveryTotals()
	must(err)
	if sums.Billed-baseline.Billed < 6 || sums.USD-baseline.USD < 0.75 {
		t.Fatalf("missing billed refunds: %+v", sums)
	}
}
