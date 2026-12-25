package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"easytv-api/common"
	"easytv-api/constant"
	"easytv-api/logger"
	"easytv-api/middleware"
	"easytv-api/model"
	"easytv-api/router"
	"easytv-api/service"
	"easytv-api/service/providers"
	"easytv-api/setting"

	"github.com/gin-gonic/gin"
)

func main() {
	startTime := time.Now()
	port := flag.Int("port", 0, "服务端口（覆盖 PORT 环境变量）")
	assetLab := flag.Bool("asset-lab", false, "仅监听本机，使用隔离资产测试库，关闭旧回填和后台工作进程")
	envFile := flag.String("env-file", "", "环境变量文件路径（默认 .env）")
	logDir := flag.String("log-dir", "./logs", "日志目录（默认 ./logs）")
	flag.Parse()

	if *envFile != "" {
		common.EnvFile = *envFile
	}
	common.LogDir = *logDir
	if err := common.LoadEnvFile(); err != nil {
		common.SysError("load env file failed: " + err.Error())
	}
	common.InitEnv()
	logger.SetupLogger()
	if *port != 0 {
		common.Port = *port
	}

	// ===== 基础设施 =====
	concurrency, err := common.MediaConcurrency()
	if err != nil {
		common.FatalLog(err.Error())
	}
	workerOnly := common.ProcessRole() == common.RoleMediaWorker
	initDB := model.InitDB
	if workerOnly {
		initDB = model.InitWorkerDB
	}
	if *assetLab {
		if *envFile == "" || workerOnly {
			common.FatalLog("资产联调需要单独的环境文件和 API 进程")
		}
		initDB = model.InitAssetLabDB
	}
	if err := initDB(); err != nil {
		common.FatalLog("init db failed: " + err.Error())
	}
	defer closeDB()

	if !*assetLab {
		if err := common.InitRedisClient(); err != nil {
			// Redis 不可用时降级运行（验证码走内存兜底，限流放行）
			logger.LogWarn(nil, "init redis failed, fallback to in-memory mode: "+err.Error())
		}
	}

	if err := model.InitSettingMap(); err != nil {
		common.FatalLog("init setting map failed: " + err.Error())
	}
	if workerOnly {
		if err := runStandaloneMedia(concurrency); err != nil {
			common.FatalLog(err.Error())
		}
		return
	}
	setting.LoadSmsConfigFromDB()
	setting.LoadEmailConfigFromDB()

	// ===== 初始化 root 账号（首个管理员，供管理端登录）=====
	if err := ensureRootUser(); err != nil {
		common.FatalLog(err.Error())
	}

	// ===== 文件存储（本地磁盘；UPLOAD_DIR / UPLOAD_MAX_MB，对外前缀 UPLOAD_BASE_URL 见 setting）=====
	if err := service.InitStorage(); err != nil {
		common.FatalLog("init storage failed: " + err.Error())
	}

	// ===== 媒体处理（ffmpeg / ffprobe 路径，API.md 23）=====
	service.ApplyMediaConfig()

	// 在任何新任务启动之前处理上次中断的图片。拿不到独占锁时不接管其他进程。
	if !*assetLab {
		if release, err := service.InitImageRunner(); err != nil {
			common.SysError("图片生成重启恢复未启用，沿用全局超时处理: " + err.Error())
		} else {
			defer release()
		}

		// ===== 生成网关（配置经 DB setting，管理端 /admin/gateway/config 热更新）=====
		providers.RegisterProviderFromSettings()
	}

	// ===== 风格库（API.md 34）：表为空时写入官方内置风格，已有数据不动 =====
	if n, err := model.SeedStyles(); err != nil {
		common.SysError("seed styles failed: " + err.Error())
	} else if n > 0 {
		common.SysLog(fmt.Sprintf("seeded official styles: %d", n))
	}

	// ===== 后台任务 =====
	if !*assetLab {
		if concurrency > 0 {
			go service.ServeMediaQueue(context.Background(), concurrency)
		}
		go startBackgroundTasks()
		go service.ServeVideoChecks(context.Background())
		go service.ServePlaybackQueue(context.Background())
		go monitorAssetStorage()
	}

	// ===== HTTP 服务 =====
	gin.SetMode(gin.ReleaseMode)
	if common.DebugEnabled {
		gin.SetMode(gin.DebugMode)
	}
	server := gin.New()
	server.Use(middleware.CustomRecovery())
	server.Use(middleware.RequestId())
	server.Use(middleware.CORS())
	middleware.SetUpLogger(server)
	// 本地上传文件静态服务（换 OSS 后可去掉）
	server.Static("/upload", service.UploadDir)
	router.SetRouter(server)

	addr := fmt.Sprintf(":%d", common.Port)
	if *assetLab {
		addr = "127.0.0.1" + addr
		// The integration harness must positively identify the isolated server
		// before sending its fixture credentials or creating test assets.
		server.GET("/__asset-lab", func(c *gin.Context) {
			c.Header("X-EasyTV-Lab", "isolated")
			c.Status(http.StatusNoContent)
		})
	}
	common.SysLog(common.SystemName + " " + common.Version + " started")
	if common.DebugEnabled {
		common.SysLog("running in debug mode")
	}
	common.LogStartupSuccess(startTime, fmt.Sprintf("%d", common.Port))
	srv := &http.Server{
		Addr:              addr,
		Handler:           server,
		ReadHeaderTimeout: 10 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		common.SysError("server stopped: " + err.Error())
	}
}

// ensureRootUser 若不存在管理员则创建 root 账号（环境变量 ROOT_USERNAME/ROOT_PASSWORD）。
// 系统无管理员且未设置 ROOT_PASSWORD 时拒绝启动，避免默认弱口令后门。
func ensureRootUser() error {
	var count int64
	model.DB.Model(&model.User{}).Where("role >= ?", constant.RoleAdminUser).Count(&count)
	if count > 0 {
		return nil
	}
	username := common.GetEnvOrDefaultString("ROOT_USERNAME", "admin")
	password := os.Getenv("ROOT_PASSWORD")
	if password == "" {
		return fmt.Errorf("系统中无管理员且未设置 ROOT_PASSWORD：请在 .env 配置初始密码（参考 .env.example）")
	}
	if len(password) < 8 {
		return fmt.Errorf("ROOT_PASSWORD 长度不足 8 位，请设置更强的初始密码")
	}
	hashed, err := common.Password2Hash(password)
	if err != nil {
		return fmt.Errorf("hash root password failed: %w", err)
	}
	user := &model.User{
		Username: username,
		Password: hashed,
		Nickname: "Root",
		Role:     constant.RoleRootUser,
		Status:   constant.UserStatusEnabled,
		Group:    "default",
	}
	if err := user.Insert(); err != nil {
		return fmt.Errorf("create root user failed: %w", err)
	}
	common.SysLog(fmt.Sprintf("root user created: %s (please change password after first login)", username))
	return nil
}

// 首轮先刷新计价倍率。之后每分钟读取内存设置，按各任务上次启动时间判断是否到期。
func runGatewaySync(ctx context.Context, prices, params func()) {
	prices()
	go params()
	start := time.Now()
	lastPrice, lastParams := 0, 0
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			// 按整分钟计数，避免两次 tick 相差几微秒就把任务推迟一整分钟。
			minute := int(now.Sub(start).Round(time.Minute) / time.Minute)
			intervals := setting.GetGatewaySyncIntervals()
			if minute-lastPrice >= intervals.PriceMinutes {
				lastPrice = minute
				prices()
			}
			if minute-lastParams >= intervals.ParamsMinutes {
				lastParams = minute
				// 参数逐个查详情，独立执行。RefreshGatewayParams 会跳过尚未结束的轮次。
				go params()
			}
		}
	}
}

// startBackgroundTasks 后台任务：setting 热同步、充值订单过期。
// 联调实例（WORKER_TAG 非空）只跑配置同步与三个 worker（各自只领同标签作业），全局维护任务交给生产进程。
func startBackgroundTasks() {
	// 仅更新本进程的推荐快照，不修改作品或运营排序。
	go func() {
		for {
			if err := model.RefreshWorkScores(); err != nil {
				common.SysError("refresh work feed: " + err.Error())
			}
			time.Sleep(15 * time.Minute)
		}
	}()
	dev := common.IsDevInstance()
	if dev {
		common.SysLog("WORKER_TAG=" + common.WorkerTag() + "：联调实例，只处理同标签的媒体 / 合成 / 批量作业，不跑账单 / 超时退分 / 触达 / 清理等全局任务")
	}
	// setting 热同步（每 60 秒）；同步后重建网关 provider 与存储（配置热更新生效）
	go func() {
		for {
			time.Sleep(60 * time.Second)
			if err := model.SyncSettings(); err != nil {
				common.SysError("sync settings failed: " + err.Error())
			}
			// 联调实例不运行过期巡检，仍要同步其他实例保存的素材期限。
			if dev {
				if _, err := model.ReadRetentionPolicy(); err != nil {
					common.SysError("同步素材保留规则失败，继续使用上次读取的规则")
				}
			}
			setting.LoadSmsConfigFromDB()
			setting.LoadEmailConfigFromDB()
			providers.RefreshProviderFromSettings()
			service.ApplyStorageConfig()
			service.ApplyMediaConfig()
		}
	}()
	if !dev {
		go runGatewaySync(context.Background(), providers.RefreshGatewayPrices, providers.RefreshGatewayParams)
		// 充值订单过期（每 5 分钟，pending 超过 30 分钟置 expired）
		go func() {
			for {
				time.Sleep(5 * time.Minute)
				expirePendingRecharges()
			}
		}()
		// 付费域：关单 / 会员月发积分 / 会员过期 / 积分批次过期（每 10 分钟；启动 30 秒后先跑一次）
		go func() {
			time.Sleep(30 * time.Second)
			for {
				service.RunBillingJobs()
				time.Sleep(10 * time.Minute)
			}
		}()
		// 生成任务超时兜底（每 2 分钟）：pending / running 超过阈值的任务标失败并退积分
		go func() {
			time.Sleep(45 * time.Second)
			for {
				service.ExpireStaleTasks()
				time.Sleep(2 * time.Minute)
			}
		}()
		// 模型健康 + 网关余额提醒（每 6 小时；启动 5 分钟后先跑一次）：建议下架的模型、余额低于阈值都通知管理员（API.md 37.3 / 38）
		go func() {
			time.Sleep(5 * time.Minute)
			for {
				service.RunModelHealthAlerts()
				service.RunGatewayBalanceAlert()
				time.Sleep(6 * time.Hour)
			}
		}()
		// 生命周期触达（每 6 小时；启动 3 分钟后先跑一次）：回归礼、会员续费提醒、积分过期提醒
		go func() {
			time.Sleep(3 * time.Minute)
			for {
				service.RunLifecycleJobs()
				time.Sleep(6 * time.Hour)
			}
		}()
	}
	// 服务端批量生成编排（API.md 13）：每 5 秒推进一轮
	go func() {
		time.Sleep(20 * time.Second)
		for {
			service.RunBatchWorker()
			time.Sleep(5 * time.Second)
		}
	}()
	if dev {
		return
	}
	// 提示词远程源同步（每 12 小时；启动 5 分钟后先跑一次，避开启动高峰）
	go func() {
		time.Sleep(5 * time.Minute)
		for {
			service.RunPromptSyncJob()
			time.Sleep(12 * time.Hour)
		}
	}()
	// 审计日志保留期清理（每 24 小时；启动 10 分钟后先跑一次）：AuditLogRetentionDays 天前的记录分批删除，0 = 永久保留
	go func() {
		time.Sleep(10 * time.Minute)
		for {
			purgeAuditLogs()
			time.Sleep(24 * time.Hour)
		}
	}()
	// 主动删除和加工文件各自核验凭证。旧 storage_garbage 队列不能作为对象回收授权。
	go service.RunAssetExpiry(context.Background())
}

// purgeAuditLogs 按 AuditLogRetentionDays 删除过期审计日志（每批 5000 条）。
func purgeAuditLogs() {
	days := setting.GetAuditLogRetentionDays()
	if days <= 0 {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -days).Unix()
	count, err := model.PurgeAuditLogsBefore(cutoff, model.AuditLogPurgeBatchSize)
	if err != nil {
		common.SysError(fmt.Sprintf("purge audit logs failed after %d rows: %v", count, err))
		return
	}
	if count > 0 {
		common.SysLog(fmt.Sprintf("purged %d audit logs older than %d days", count, days))
	}
}

// expirePendingRecharges 将超过 30 分钟的 pending 充值订单置为 expired。
func expirePendingRecharges() {
	cutoff := time.Now().Add(-30 * time.Minute).Unix()
	err := model.DB.Model(&model.Recharge{}).
		Where("status = ? AND create_time < ?", common.RechargeStatusPending, cutoff).
		Update("status", common.RechargeStatusExpired).Error
	if err != nil {
		common.SysError("expire pending recharges failed: " + err.Error())
	}
}

func closeDB() {
	// 先把队列里还没落库的审计日志写完（最多等 5 秒）
	model.FlushAuditLogs(5 * time.Second)
	if sqlDB, err := model.DB.DB(); err == nil {
		_ = sqlDB.Close()
	}
}
