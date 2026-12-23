// 默认预览原项目已彻删的旧素材。未关联项目的旧素材须显式选择。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func main() {
	user := flag.Int("user-id", 0, "素材作者编号")
	team := flag.Int("team-id", -1, "空间编号，个人空间填 0")
	after := flag.Int("after-id", 0, "预览起始游标")
	unassigned := flag.Bool("unassigned", false, "仅核验没有来源项目的历史素材")
	revision := flag.Int64("revision", 0, "写入时指定预览返回的策略版本")
	selected := flag.String("apply-ids", "", "写入已复核的素材编号，逗号分隔，最多 50 条")
	flag.Parse()
	if flag.NArg() != 0 || *user <= 0 || *team < 0 || *after < 0 || *revision < 0 ||
		(*selected != "") != (*revision > 0) || (*after != 0 && *selected != "") {
		flag.Usage()
		os.Exit(2)
	}
	var ids []int
	if *selected != "" {
		for _, part := range strings.Split(*selected, ",") {
			id, err := strconv.Atoi(part)
			if err != nil || id <= 0 {
				flag.Usage()
				os.Exit(2)
			}
			ids = append(ids, id)
		}
	}
	if err := run(*user, *team, *after, *revision, ids, *unassigned); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(user, team, after int, revision int64, ids []int, unassigned bool) error {
	if common.LoadEnvFile() != nil || model.InitWorkerDB() != nil {
		return errors.New("数据库连接或文件跟踪初始化失败")
	}
	pool, err := model.DB.DB()
	if err != nil {
		return errors.New("数据库不可用")
	}
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db := model.DB.Session(&gorm.Session{Context: ctx, Logger: logger.Default.LogMode(logger.Silent)})
	backfill := model.BackfillRetiredSources
	if unassigned {
		backfill = model.BackfillUnassignedSources
	}
	report, err := backfill(db, user, team, after, revision, ids)
	if err != nil {
		if errors.Is(err, model.ErrPurgePaused) || errors.Is(err, model.ErrRetentionConflict) {
			return err
		}
		return errors.New("核验或提交未确认，请重新只读预览")
	}
	return json.NewEncoder(os.Stdout).Encode(report)
}
