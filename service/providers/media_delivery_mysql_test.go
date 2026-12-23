package providers

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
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
	"gorm.io/gorm"
)

// 仅在显式指定的本机一次性测试库执行，真实预扣、入库、退款和对账；网关和存储均为测试服务。
func TestDeliveryMySQL(t *testing.T) {
	t.Setenv("TASK_GATEWAY_ACTIVE_MINUTES", "4320")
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
	var b, cover bytes.Buffer
	must(jpeg.Encode(&cover, image.NewRGBA(image.Rect(0, 0, 4, 4)), nil))
	must(png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 4))))
	for _, kind := range []string{"image", "video"} {
		for _, mode := range []string{"recover", "timeout", "bad_output", "rejected", "lost_ack", "storage_down", "partial", "free", "over_quote", "no_bill", "no_id", "rollback", "live"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				data := b.Bytes()
				delivered := mode == "recover" || mode == "partial" || mode == "free" || mode == "over_quote" || mode == "no_bill" || mode == "no_id" || mode == "rollback" || mode == "live"
				if kind == "video" && (delivered || mode == "storage_down") {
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
						if mode != "no_id" {
							w.Header().Set("X-EasyAPI-Request-Id", "test-request")
						}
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
						n := bills.Add(1)
						if mode == "no_bill" || n == 1 && (mode == "recover" || mode == "rollback" || !delivered) {
							w.WriteHeader(404)
							return
						}
						switch mode {
						case "partial", "recover", "rollback", "live":
							fmt.Fprint(w, `{"data":{"id":"test-request","quota":10000,"total_cost":0.02}}`)
						case "free":
							fmt.Fprint(w, `{"data":{"id":"test-request","quota":0,"total_cost":0}}`)
						default:
							fmt.Fprint(w, `{"data":{"id":"test-request","quota":62500,"total_cost":0.125}}`)
						}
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
						if (mode == "timeout" || mode == "live") && n == 1 || mode == "recover" && n == 2 {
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
					case r.URL.Query().Get("x-oss-process") != "":
						w.Header().Set("Content-Type", "image/jpeg")
						w.Write(cover.Bytes())
					case r.Method == "PUT":
						actual, err := io.ReadAll(r.Body)
						if err == nil && bytes.Equal(actual, cover.Bytes()) {
							w.WriteHeader(http.StatusOK)
							return
						}
						if err != nil || !bytes.Equal(actual, data) {
							t.Error("corrupt transfer")
						}
						if puts.Add(1) == 1 && mode == "recover" || mode == "storage_down" {
							w.WriteHeader(503)
							return
						}
						w.WriteHeader(200)
					default:
						if reads.Add(1) == 1 && mode == "recover" {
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
				must(model.StartMediaDelivery(task.Id, 7.3))
				if err := model.StartMediaDelivery(task.Id, 7.3); !errors.Is(err, model.ErrTaskStatus) {
					t.Fatal("duplicate submit was accepted", err)
				}
				if kind == "image" {
					p.runImage(task)
				} else {
					p.runVideo(task)
				}
				load := func() *model.GenerationTask { v, err := model.GetTaskById(task.Id); must(err); return v }
				row := load()
				if row.DeliveryPoints != 10 || row.DeliveryUSDRate != 7.3 || (mode != "no_id" && row.ProviderRequestId != "test-request") {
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
					if row.DeliveryState != model.DeliveryAccounting || row.ResultAssetId == 0 || row.CostPoints != 0 || posts.Load() != 1 || puts.Load() != 2 || queries.Load() != 3 {
						t.Fatalf("recovery failed: %+v posts=%d writes=%d", row, posts.Load(), puts.Load())
					}
					if !errors.Is(service.FailTask(row.Id, "stale failure"), model.ErrTaskStatus) {
						t.Fatal("success refunded")
					}
				} else if delivered {
					if mode == "live" {
						now := common.GetTimestamp()
						must(db.Model(row).Updates(map[string]any{"started_at": now - 7500, "delivery_until": now - 1}).Error)
						tick()
						if row.DeliveryState != model.DeliveryConfirming || row.Status != "running" || row.DeliveryUntil <= now || row.PointsFrozen != 10 {
							t.Fatal("confirmed active task was refunded")
						}
					}
					tick()
				} else {
					if mode == "timeout" {
						must(db.Model(row).Updates(map[string]any{"delivery_until": common.GetTimestamp() - 1, "started_at": common.GetTimestamp() - 73*3600}).Error)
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
					tick()
					if row.DeliveryState == model.DeliveryFree || row.DeliveryNext == 0 {
						t.Fatal("missing invoice treated as zero cost")
					}
					tick()
					if row.DeliveryState != model.DeliveryBilled || row.ProviderCostUSD != 0.125 || row.DeliveryNext != 0 || row.Status != "failed" || model.GetPointsBalance(db, user) != before {
						t.Fatal("bad reconciliation", row.DeliveryState, row.ProviderCostUSD)
					}
				}
				if delivered {
					if mode == "recover" || mode == "no_bill" || mode == "rollback" {
						if row.Status != "succeeded" || row.DeliveryState != model.DeliveryAccounting || row.PointsFrozen != 10 || row.CostPoints != 0 || row.ResultAssetId == 0 {
							t.Fatalf("missing bill must preserve hold and deliver: %+v", row)
						}
						var count int64
						must(db.Model(&model.PointLog{}).Where("biz_no=? AND type IN ?", task.TaskNo, []string{"unfreeze", "settle"}).Count(&count).Error)
						if count != 0 {
							t.Fatal("accounted before receipt")
						}
						if mode == "no_bill" {
							must(db.Model(row).Update("finished_at", common.GetTimestamp()-74*3600).Error)
						}
						if mode == "rollback" {
							// 制造结算流水失败，验证差额批次、任务状态和退款流水随事务回滚。
							key := "fixture:reject_settlement"
							must(db.Callback().Create().Before("gorm:create").Register(key, func(tx *gorm.DB) {
								if l, ok := tx.Statement.Dest.(*model.PointLog); ok && l.BizNo == task.TaskNo && l.Type == model.PointLogSettle {
									tx.AddError(errors.New("fixture settlement failure"))
								}
							}))
							v := load()
							err := p.deliver(v, v.DeliveryNext)
							must(db.Callback().Create().Remove(key))
							if err == nil || load().PointsFrozen != 10 || load().DeliveryState != model.DeliveryAccounting {
								t.Fatal("refund escaped rollback", err)
							}
						}
						var wg sync.WaitGroup
						pending := load()
						for i := 0; i < 6; i++ {
							v := *pending
							wg.Add(1)
							go func() {
								defer wg.Done()
								if err := p.deliver(&v, v.DeliveryNext); err != nil && !errors.Is(err, model.ErrTaskStatus) {
									t.Error(err)
								}
							}()
						}
						wg.Wait()
						row = load()
						if !errors.Is(service.SettleDelivered(pending, nil), model.ErrTaskStatus) {
							t.Fatal("duplicate settlement")
						}
					}
					want, state := 4, model.DeliveryMatched
					switch mode {
					case "free":
						want = 0
					case "over_quote":
						want, state = 10, model.DeliveryOverQuote
						if row.ProviderPoints != 23 {
							t.Fatal("expected provider equivalent", row.ProviderPoints)
						}
					case "no_bill", "no_id":
						want, state = 10, model.DeliveryUnverified
					}
					if row.Status != "succeeded" || row.DeliveryNext != 0 || row.CostPoints != want || row.PointsFrozen != want || row.DeliveryState != state || posts.Load() != 1 || row.ResultAssetId == 0 {
						t.Fatalf("delivery settlement incorrect: %+v", row)
					}
					if kind == "video" {
						// 异步抽帧写回后再关闭本轮的模拟 OSS，不能让它误用下一轮的存储实例。
						deadline := time.Now().Add(10 * time.Second)
						for {
							var asset model.Asset
							must(db.Select("cover_url").First(&asset, row.ResultAssetId).Error)
							if asset.CoverUrl != "" {
								break
							}
							if time.Now().After(deadline) {
								t.Fatal("cover processing did not finish")
							}
							time.Sleep(25 * time.Millisecond)
						}
					}
					var usage model.TaskUsage
					must(db.Where("task_id=?", task.Id).First(&usage).Error)
					if usage.Frozen != 10 || usage.Settled != want || usage.SettledAt == 0 {
						t.Fatalf("usage mismatch %+v", usage)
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
				if assets != settles || assets > 1 || refunds > 1 || (row.CostPoints < 10) != (refunds == 1) || delivered != (assets == 1) {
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
