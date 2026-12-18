// purge-user 资产保护期只允许 --dry-run 统计历史资源。
package main

import (
	"flag"
	"fmt"
	"os"

	"easytv-api/common"
	"easytv-api/model"
)

func main() {
	userId := flag.Int("user", 0, "用户 ID")
	dryRun := flag.Bool("dry-run", false, "只统计不删除")
	envFile := flag.String("env-file", "", "环境变量文件路径（默认 .env）")
	flag.Parse()
	if *userId <= 0 {
		fmt.Println("usage: purge-user --user <id> --dry-run")
		os.Exit(2)
	}
	if !*dryRun {
		fmt.Println(model.ErrPurgePaused)
		os.Exit(2)
	}
	if *envFile != "" {
		common.EnvFile = *envFile
	}
	if err := common.LoadEnvFile(); err != nil {
		fmt.Println("load env failed:", err)
	}
	common.InitEnv()
	// 统计使用不执行自动建表和迁移的连接。
	if err := model.InitWorkerDB(); err != nil {
		panic(err)
	}

	var u model.User
	if err := model.DB.Unscoped().Where("id = ?", *userId).First(&u).Error; err != nil {
		fmt.Println("user not found:", err)
		os.Exit(1)
	}
	if u.DeletedAt.Valid {
		fmt.Printf("user %d (%s) is deactivated\n", u.Id, u.Username)
	} else {
		fmt.Printf("warning: user %d (%s) is ACTIVE\n", u.Id, u.Username)
	}

	type job struct {
		name  string
		model any
		where string
	}
	jobs := []job{
		{"work_like", &model.WorkLike{}, "user_id = ?"},
		{"work_comment", &model.WorkComment{}, "user_id = ?"},
		{"work_report", &model.WorkReport{}, "user_id = ?"},
		{"work", &model.Work{}, "user_id = ?"},
		{"canvas_version", &model.CanvasVersion{}, "user_id = ?"},
		{"canvas", &model.Canvas{}, "user_id = ?"},
		{"project", &model.Project{}, "user_id = ?"},
		{"generation_task", &model.GenerationTask{}, "user_id = ?"},
		{"notification", &model.Notification{}, "user_id = ?"},
		{"user_notification_pref", &model.UserNotificationPref{}, "user_id = ?"},
		{"skill_favorite", &model.SkillFavorite{}, "user_id = ?"},
		{"asset_favorite", &model.AssetFavorite{}, "user_id = ?"},
		{"skill", &model.Skill{}, "user_id = ?"},
		{"user_prompt", &model.UserPrompt{}, "user_id = ?"},
		{"team_member", &model.TeamMember{}, "user_id = ?"},
	}

	jobs = append(jobs, job{"asset", &model.Asset{}, "user_id = ?"})
	for _, j := range jobs {
		var n int64
		if err := model.DB.Unscoped().Model(j.model).Where(j.where, *userId).Count(&n).Error; err != nil {
			fmt.Printf("%s: count failed: %v\n", j.name, err)
			os.Exit(1)
		}
		fmt.Printf("%s: %d rows\n", j.name, n)
	}
	fmt.Println("dry-run: nothing deleted")
}
