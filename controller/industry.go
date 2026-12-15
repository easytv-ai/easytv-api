package controller

import (
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"easytv-api/common"
	"easytv-api/model"
	"github.com/gin-gonic/gin"
)

func GetIndustries(c *gin.Context) {
	rows, err := model.Industries(true)
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	common.ApiSuccess(c, rows)
}

func GetIndustrySkills(c *gin.Context) {
	id := paramInt(c, "id")
	if id <= 0 {
		common.ApiErrorMsg(c, "无效的行业")
		return
	}
	row, err := model.ActiveIndustry(id)
	if err != nil {
		respondModelError(c, err, "行业不可用")
		return
	}
	skills, err := row.RecommendedSkills()
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	common.ApiSuccess(c, skills)
}

func AdminGetIndustries(c *gin.Context) {
	rows, err := model.Industries(false)
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	pagedResponse(c, rows, int64(len(rows)))
}

func validateIndustry(row *model.Industry) string {
	row.Name = strings.TrimSpace(row.Name)
	row.Background = strings.TrimSpace(row.Background)
	row.TextModel = strings.TrimSpace(row.TextModel)
	if row.Name == "" || utf8.RuneCountInString(row.Name) > 30 {
		return "请填写行业名称，最多 30 字"
	}
	if row.Status != model.ContentStatusOn && row.Status != model.ContentStatusOff {
		return "无效的状态"
	}
	for _, field := range []struct {
		value string
		limit int
	}{
		{row.Title, 80}, {row.Placeholder, 200}, {row.Guide, 2000}, {row.TextModel, 128}, {row.SkillCategory, 50}, {row.WorkCategory, 50}, {row.Background, 1000},
	} {
		if utf8.RuneCountInString(field.value) > field.limit {
			return "行业配置内容过长"
		}
	}
	if row.Background != "" {
		u, err := url.Parse(row.Background)
		if err != nil || u.User != nil || strings.ContainsAny(row.Background, "\\\"\n\r") || !(strings.HasPrefix(row.Background, "/") && !strings.HasPrefix(row.Background, "//") || (u.Scheme == "https" || u.Scheme == "http") && u.Host != "") {
			return "背景图地址无效"
		}
	}
	if !slices.Contains([]string{"sparkles", "clapperboard", "shopping-bag", "aperture", "music", "gamepad-2", "film", "video", "palette"}, row.Icon) ||
		!slices.Contains([]string{"image", "video", "audio", "script"}, row.InputKind) ||
		!slices.Contains([]string{"", "16:9", "9:16", "1:1", "4:3", "3:4"}, row.Ratio) {
		return "请检查图标、输入类型和画幅"
	}
	if len(row.SkillIDs) > 4 {
		return "最多推荐 4 个技能"
	}
	for i, id := range row.SkillIDs {
		if id <= 0 || slices.Contains(row.SkillIDs[:i], id) {
			return "无效或重复的技能"
		}
	}
	for i, tool := range row.Tools {
		if !slices.Contains([]string{"remake", "canvas", "edit"}, tool) || slices.Contains(row.Tools[:i], tool) {
			return "无效或重复的创作入口"
		}
	}
	return ""
}

// 全量保存。ID 只取自路由，客户端不能通过新建覆盖已有行业。
func AdminSaveIndustry(c *gin.Context) {
	var row model.Industry
	if err := common.DecodeJson(c.Request.Body, &row); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	row.SkillNames = nil
	row.Id = 0
	if c.Request.Method == "PUT" {
		row.Id = paramInt(c, "id")
		if row.Id <= 0 {
			common.ApiErrorMsg(c, "无效的行业")
			return
		}
	}
	if msg := validateIndustry(&row); msg != "" {
		common.ApiErrorMsg(c, msg)
		return
	}
	if err := model.SaveIndustry(&row); err != nil {
		respondModelError(c, err, "保存失败，请检查行业名称是否重复")
		return
	}
	common.ApiSuccess(c, row)
}
