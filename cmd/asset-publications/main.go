// asset-publications 核对官方封面登记，冻结现有公开用户技能和作品。
// 在 API 仓库运行 go run ./cmd/asset-publications 只读预览，增加 -apply 才写入。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"easytv-api/common"
	"easytv-api/model"

	"github.com/joho/godotenv"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func main() {
	envFile := flag.String("env-file", "", "明确指定数据库配置文件（忽略父进程 SQL_DSN）")
	apply := flag.Bool("apply", false, "写入公开版本；默认只读预览")
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*envFile, *apply); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(envFile string, apply bool) error {
	if envFile == "" {
		if err := common.LoadEnvFile(); err != nil {
			return errors.New("读取默认配置失败")
		}
	} else {
		// 显式配置不能降级回默认库，尤其是本机演练。
		values, err := godotenv.Read(envFile)
		if err != nil || values["SQL_DSN"] == "" || os.Setenv("SQL_DSN", values["SQL_DSN"]) != nil {
			return errors.New("指定文件没有可用的数据库配置")
		}
	}
	if err := model.InitWorkerDB(); err != nil {
		return errors.New("数据库连接或文件跟踪初始化失败")
	}
	pool, err := model.DB.DB()
	if err != nil {
		return errors.New("无法获取数据库连接")
	}
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := model.DB.Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent), Context: ctx})
	report, err := model.MigratePublications(db, apply)
	if err != nil {
		// 数据库错误原文可能含媒体地址或正文，不打印原始 SQL。
		var item *model.PublicationMigrationError
		if errors.As(err, &item) {
			return fmt.Errorf("本次提交未确认，请复查只读预览。%s", item.Error())
		}
		return errors.New("本次提交未确认，请检查表结构和连接后重新预览")
	}
	return json.NewEncoder(os.Stdout).Encode(report)
}
