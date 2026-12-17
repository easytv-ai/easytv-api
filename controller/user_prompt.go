package controller

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"easytv-api/common"
	"easytv-api/model"

	"github.com/gin-gonic/gin"
)

// AdminGetUserPrompts 与未投稿的私有 Skill 一致，管理员可查看，不可代用户修改或删除。
func AdminGetUserPrompts(c *gin.Context) {
	userId := queryInt(c, "user_id", 0)
	if c.Query("user_id") != "" && userId <= 0 {
		common.ApiErrorMsg(c, "无效的用户 ID")
		return
	}
	list, total, err := model.AdminListUserPrompts(userId, strings.TrimSpace(c.Query("keyword")), strings.TrimSpace(c.Query("tag")), parsePageInfo(c))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	ids := make([]int, 0, len(list))
	for _, p := range list {
		ids = append(ids, p.UserId)
	}
	names := model.GetUserNicknames(ids)
	items := make([]map[string]any, 0, len(list))
	for _, p := range list {
		item := p.Summary()
		item["user_id"] = p.UserId
		item["author_nickname"] = names[p.UserId]
		items = append(items, item)
	}
	c.Header("Cache-Control", "no-store")
	pagedResponse(c, items, total)
}

func AdminGetUserPrompt(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的提示词 ID")
		return
	}
	p, err := model.AdminGetUserPrompt(id)
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	model.RecordSimpleAudit(c, model.AuditCategoryOperation, "user_prompt.view", "查看用户私有提示词", gin.H{"id": p.Id, "user_id": p.UserId})
	view := p.View(true)
	view["user_id"] = p.UserId
	c.Header("Cache-Control", "no-store")
	common.ApiSuccess(c, view)
}

func GetMyPrompts(c *gin.Context) {
	list, total, err := model.GetUserPrompts(c.GetInt("id"), strings.TrimSpace(c.Query("keyword")), strings.TrimSpace(c.Query("tag")), strings.TrimSpace(c.Query("category")), parsePageInfo(c))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	items := make([]map[string]any, 0, len(list))
	for i := range list {
		items = append(items, list[i].View(false))
	}
	pagedResponse(c, items, total)
}

func GetMyPromptTags(c *gin.Context) {
	tags, err := model.GetUserPromptTags(c.GetInt("id"))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	common.ApiSuccess(c, tags)
}

func GetMyPrompt(c *gin.Context) {
	p, err := model.GetUserPrompt(c.GetInt("id"), paramInt(c, "id"))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	common.ApiSuccess(c, p.View(true))
}

func readUserPrompt(c *gin.Context, p *model.UserPrompt) bool {
	var req struct {
		Title        string   `json:"title"`
		Content      string   `json:"content"`
		Tags         []string `json:"tags"`
		Category     *string  `json:"category"`
		CoverUrl     *string  `json:"cover_url"`
		ResultUrl    *string  `json:"result_url"`
		FromPromptId int      `json:"from_prompt_id"`
	}
	if err := common.DecodeJson(http.MaxBytesReader(c.Writer, c.Request.Body, 3<<20), &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return false
	}
	p.Title, p.Content = strings.TrimSpace(req.Title), strings.TrimSpace(req.Content)
	if p.Title == "" || p.Content == "" {
		common.ApiErrorMsg(c, "标题和正文必填")
		return false
	}
	if utf8.RuneCountInString(p.Title) > model.PromptTitleMax || utf8.RuneCountInString(p.Content) > model.PromptContentMax {
		common.ApiErrorMsg(c, "标题或提示词正文过长")
		return false
	}
	seen := make(map[string]bool)
	var tags []string
	for _, raw := range req.Tags {
		tag := strings.TrimSpace(raw)
		if tag == "" || seen[tag] {
			continue
		}
		if strings.ContainsAny(tag, ",，") || utf8.RuneCountInString(tag) > 30 {
			common.ApiErrorMsg(c, "标签不能包含逗号或超过 30 个字")
			return false
		}
		seen[tag] = true
		tags = append(tags, tag)
	}
	p.Tags = strings.Join(tags, ",")
	if utf8.RuneCountInString(p.Tags) > 255 {
		common.ApiErrorMsg(c, "标签总长度超过限制")
		return false
	}
	if req.Category != nil {
		p.Category = strings.TrimSpace(*req.Category)
		if utf8.RuneCountInString(p.Category) > 50 {
			common.ApiErrorMsg(c, "分类不能超过 50 个字")
			return false
		}
	}
	if err := setPersonalPromptImages(p, req.FromPromptId, req.CoverUrl, req.ResultUrl); err != nil {
		common.ApiErrorMsg(c, err.Error())
		return false
	}
	return true
}

func CreateMyPrompt(c *gin.Context) {
	p := &model.UserPrompt{UserId: c.GetInt("id")}
	if !readUserPrompt(c, p) {
		return
	}
	if err := p.Insert(); err != nil {
		respondModelError(c, err, "创建失败")
		return
	}
	common.ApiSuccess(c, p.View(true))
}

func UpdateMyPrompt(c *gin.Context) {
	p, err := model.GetUserPrompt(c.GetInt("id"), paramInt(c, "id"))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	if !readUserPrompt(c, p) {
		return
	}
	if err = p.Update(); err != nil {
		respondModelError(c, err, "更新失败")
		return
	}
	common.ApiSuccess(c, p.View(true))
}

func DeleteMyPrompt(c *gin.Context) {
	if err := model.DeleteUserPrompt(c.GetInt("id"), paramInt(c, "id")); err != nil {
		respondModelError(c, err, "删除失败")
		return
	}
	common.ApiSuccess(c, nil)
}
