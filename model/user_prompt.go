package model

import (
	"encoding/base64"
	"errors"

	"easytv-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// UserPrompt 独立存储，避免个人内容进入公开搜索或来源同步。管理端仅提供只读查询。
type UserPrompt struct {
	Id       int
	UserId   int    `gorm:"not null;index:idx_user_prompt_recent,priority:1"`
	Title    string `gorm:"type:varchar(200)"`
	Content  string `gorm:"type:text"`
	Tags     string `gorm:"type:varchar(255)"`
	Category string `gorm:"type:varchar(50);default:''"`
	// 只有从已上架公共提示词另存的图片才引用外部地址。个人上传的图片不经过公开存储。
	CoverUrl    string `gorm:"type:varchar(1000);default:''"`
	ResultUrl   string `gorm:"type:varchar(1000);default:''"`
	CoverImage  []byte `gorm:"type:mediumblob" json:"-"`
	ResultImage []byte `gorm:"type:mediumblob" json:"-"`
	Thumbnail   []byte `gorm:"type:mediumblob" json:"-"`
	ImageBytes  int64  `gorm:"default:0"`
	CreatedAt   int64
	UpdatedAt   int64 `gorm:"index:idx_user_prompt_recent,priority:2"`
	DeletedAt   gorm.DeletedAt
}

func (UserPrompt) TableName() string { return "user_prompt" }

func (p *UserPrompt) Summary() map[string]any {
	return map[string]any{
		"id": p.Id, "title": p.Title, "tags": splitCsv(p.Tags),
		"created_at": p.CreatedAt, "updated_at": p.UpdatedAt,
	}
}

func promptImageURL(data []byte, publicURL string) string {
	if len(data) == 0 {
		return publicURL
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(data)
}

func (p *UserPrompt) View(detail bool) map[string]any {
	view := p.Summary()
	view["category"] = p.Category
	if detail {
		view["content"] = p.Content
		view["cover_url"] = promptImageURL(p.CoverImage, p.CoverUrl)
		view["result_url"] = promptImageURL(p.ResultImage, p.ResultUrl)
	} else {
		view["preview"] = p.Content
		publicURL := p.CoverUrl
		if publicURL == "" {
			publicURL = p.ResultUrl
		}
		view["thumbnail_url"] = promptImageURL(p.Thumbnail, publicURL)
	}
	return view
}

func userPrompts(userId int) *gorm.DB {
	return DB.Model(&UserPrompt{}).Where("user_id = ?", userId)
}

func GetUserPromptTags(userId int) ([]string, error) {
	return promptTags(userPrompts(userId))
}

func GetUserPrompts(userId int, keyword, tag, category string, page *common.PageInfo) (list []UserPrompt, total int64, err error) {
	q := userPrompts(userId)
	if category != "" {
		q = q.Where("category = ?", category)
	}
	if keyword != "" {
		like := "%" + keyword + "%"
		q = q.Where("(title LIKE ? OR content LIKE ?)", like, like)
	}
	return listUserPrompts(q, "id, title, tags, category, cover_url, result_url, thumbnail, created_at, updated_at, LEFT(content, 160) AS content", tag, page)
}

// AdminListUserPrompts 管理端仅查元信息，查看正文单独记录审计。
func AdminListUserPrompts(userId int, keyword, tag string, page *common.PageInfo) ([]UserPrompt, int64, error) {
	q := DB.Model(&UserPrompt{})
	if userId > 0 {
		q = userPrompts(userId)
	}
	// 未经详情审计的搜索只能匹配列表可见的字段。
	if keyword != "" {
		q = q.Where("title LIKE ?", "%"+keyword+"%")
	}
	return listUserPrompts(q, "id, user_id, title, tags, created_at, updated_at", tag, page)
}

func listUserPrompts(q *gorm.DB, columns, tag string, page *common.PageInfo) (list []UserPrompt, total int64, err error) {
	if tag != "" {
		q = q.Where("FIND_IN_SET(?, tags)", tag)
	}
	// 关键词可能包含私人正文，避免在慢查询和调试日志中打印参数。
	q = q.Session(&gorm.Session{Logger: logger.Discard})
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
	// 避免慢查询、调试日志记录私人正文和图片参数。
	return DB.Session(&gorm.Session{Logger: logger.Discard}).Create(p).Error
}

func (p *UserPrompt) Update() error {
	p.UpdatedAt = common.GetTimestamp()
	return userPrompts(p.UserId).Session(&gorm.Session{Logger: logger.Discard}).Where("id = ?", p.Id).
		Select("title", "content", "tags", "category", "cover_url", "result_url", "cover_image", "result_image", "thumbnail", "image_bytes", "updated_at").Updates(p).Error
}

func UserPromptImageBytes(userId int) (int64, error) {
	var used int64
	err := userPrompts(userId).Select("COALESCE(SUM(image_bytes), 0)").Scan(&used).Error
	return used, err
}

func DeleteUserPrompt(userId, id int) error {
	result := userPrompts(userId).Where("id = ?", id).Delete(&UserPrompt{})
	if result.Error == nil && result.RowsAffected == 0 {
		return ErrNotFound
	}
	return result.Error
}
