package model

import (
	"errors"

	"easytv-api/common"

	"gorm.io/gorm"
)

// UserPrompt 独立存储，避免个人内容进入公开搜索或来源同步。管理端仅提供只读查询。
type UserPrompt struct {
	Id        int
	UserId    int    `gorm:"not null;index:idx_user_prompt_recent,priority:1"`
	Title     string `gorm:"type:varchar(200)"`
	Content   string `gorm:"type:text"`
	Tags      string `gorm:"type:varchar(255)"`
	CreatedAt int64
	UpdatedAt int64 `gorm:"index:idx_user_prompt_recent,priority:2"`
	DeletedAt gorm.DeletedAt
}

func (UserPrompt) TableName() string { return "user_prompt" }

func (p *UserPrompt) Summary() map[string]any {
	return map[string]any{
		"id": p.Id, "title": p.Title, "tags": splitCsv(p.Tags),
		"created_at": p.CreatedAt, "updated_at": p.UpdatedAt,
	}
}

func (p *UserPrompt) View(detail bool) map[string]any {
	view := p.Summary()
	if detail {
		view["content"] = p.Content
	} else {
		view["preview"] = p.Content
	}
	return view
}

func userPrompts(userId int) *gorm.DB {
	return DB.Model(&UserPrompt{}).Where("user_id = ?", userId)
}

func GetUserPromptTags(userId int) ([]string, error) {
	return promptTags(userPrompts(userId))
}

func GetUserPrompts(userId int, keyword, tag string, page *common.PageInfo) (list []UserPrompt, total int64, err error) {
	return listUserPrompts(userPrompts(userId), "id, title, tags, created_at, updated_at, LEFT(content, 160) AS content", keyword, tag, page)
}

// AdminListUserPrompts 管理端仅查元信息，查看正文单独记录审计。
func AdminListUserPrompts(userId int, keyword, tag string, page *common.PageInfo) ([]UserPrompt, int64, error) {
	q := DB.Model(&UserPrompt{})
	if userId > 0 {
		q = userPrompts(userId)
	}
	return listUserPrompts(q, "id, user_id, title, tags, created_at, updated_at", keyword, tag, page)
}

func listUserPrompts(q *gorm.DB, columns, keyword, tag string, page *common.PageInfo) (list []UserPrompt, total int64, err error) {
	if keyword != "" {
		like := "%" + keyword + "%"
		q = q.Where("(title LIKE ? OR content LIKE ?)", like, like)
	}
	if tag != "" {
		q = q.Where("FIND_IN_SET(?, tags)", tag)
	}
	if err = q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = q.Select(columns).
		Order("updated_at DESC, id DESC").Offset(page.GetStartIdx()).Limit(page.GetPageSize()).Find(&list).Error
	return
}

func GetUserPrompt(userId, id int) (*UserPrompt, error) {
	return findUserPrompt(userPrompts(userId), id)
}

func AdminGetUserPrompt(id int) (*UserPrompt, error) {
	return findUserPrompt(DB.Model(&UserPrompt{}), id)
}

func findUserPrompt(q *gorm.DB, id int) (*UserPrompt, error) {
	var p UserPrompt
	err := q.Where("id = ?", id).First(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &p, err
}

func (p *UserPrompt) Insert() error {
	p.CreatedAt = common.GetTimestamp()
	p.UpdatedAt = p.CreatedAt
	return DB.Create(p).Error
}

func (p *UserPrompt) Update() error {
	p.UpdatedAt = common.GetTimestamp()
	return userPrompts(p.UserId).Where("id = ?", p.Id).
		Select("title", "content", "tags", "updated_at").Updates(p).Error
}

func DeleteUserPrompt(userId, id int) error {
	result := userPrompts(userId).Where("id = ?", id).Delete(&UserPrompt{})
	if result.Error == nil && result.RowsAffected == 0 {
		return ErrNotFound
	}
	return result.Error
}
