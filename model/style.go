package model

import (
	"encoding/json"
	"errors"
	"strings"

	"easytv-api/common"

	"gorm.io/gorm"
)

// ===== 风格库（运营手工录入，见 API.md 34）=====

// Style 视觉风格模板：封面用来展示，参考图在模型能接收参考图时作为参考图提交。
// 提示词和负向提示词是补充。user_id = 0 表示官方。
type Style struct {
	Id       int    `json:"id" gorm:"comment:风格ID"`
	UserId   int    `json:"user_id" gorm:"index;default:0;comment:0 官方，>0 用户自定义"`
	Name     string `json:"name" gorm:"type:varchar(50);comment:风格名"`
	CoverUrl string `json:"cover_url" gorm:"type:varchar(1000);default:'';comment:封面图"`
	// Models 适用的图片模型标识，逗号分隔；空 = 全部图片模型。
	Models string `json:"-" gorm:"type:varchar(500);default:'';comment:适用图片模型，逗号分隔，空=全部"`
	// RefUrls 参考图地址，JSON 数组，最多 20 张。封面只负责展示，不代替参考图。
	RefUrls string `json:"-" gorm:"type:text;comment:参考图地址 JSON 数组"`
	// Prompt 模型吃不了参考图时追加到节点提示词末尾；能吃参考图时仍作为文字补充。
	Prompt   string `json:"prompt" gorm:"type:text;comment:风格提示词片段"`
	Negative string `json:"negative" gorm:"type:varchar(500);default:'';comment:负向提示词（可选）"`
	Tags     string `json:"tags" gorm:"type:varchar(255);default:'';comment:标签，逗号分隔"`
	Category string `json:"category" gorm:"type:varchar(50);default:'';index;comment:分类"`
	// Kinds 适用节点类型，逗号分隔的 image / video 子集；空 = 都适用
	Kinds     string `json:"kinds" gorm:"type:varchar(50);default:'';comment:适用类型 image,video，空为都可"`
	Uses      int    `json:"uses" gorm:"default:0;comment:套用次数"`
	SortOrder int    `json:"sort_order" gorm:"default:0;index;comment:越大越靠前"`
	// Status 四态（API.md 34.5）：1 可用（官方=已上架 / 用户=私有）、2 下架（官方）、3 待审核（用户投稿）、4 已收录（用户投稿通过，公开可见）
	Status int `json:"status" gorm:"index;default:1;comment:1 可用 2 下架 3 待审核 4 已收录"`
	// SourceAssetId 「定风格」时的来源图资产 ID，只留痕
	SourceAssetId int            `json:"source_asset_id" gorm:"default:0;comment:定风格时的来源图资产ID"`
	CreatedAt     int64          `json:"created_at" gorm:"bigint"`
	UpdatedAt     int64          `json:"updated_at" gorm:"bigint"`
	DeletedAt     gorm.DeletedAt `json:"-" gorm:"index"`
}

func (Style) TableName() string { return "style" }

const (
	StyleStatusOn       = 1
	StyleStatusOff      = 2
	StyleStatusPending  = 3 // 用户投稿待审核
	StyleStatusAccepted = 4 // 用户投稿已收录，公开可见

	// UserStyleMax 每个用户最多保存的自定义风格数
	UserStyleMax = 100

	StyleNameMax     = 50
	StylePromptMax   = 2000
	StyleNegativeMax = 500
	StyleRefMax      = 20
	StyleModelMax    = 30

	StyleKindImage = "image"
	StyleKindVideo = "video"
)

// StyleCategories 风格库固定场景分类。推荐是前台的全部流，不入库。
var StyleCategories = []string{
	"摄影写真",
	"电商营销",
	"动漫游戏",
	"风格插画",
	"平面设计",
	"建筑及室内设计",
	"创意玩法",
	"文创周边",
}

// IsStyleCategory 空字符串表示不分类；非空必须落在固定分类里。
func IsStyleCategory(v string) bool {
	if v == "" {
		return true
	}
	for _, item := range StyleCategories {
		if item == v {
			return true
		}
	}
	return false
}

// IsValidStyleKind 校验适用类型。
func IsValidStyleKind(k string) bool {
	return k == StyleKindImage || k == StyleKindVideo
}

// IsValidStyleStatus 状态是否在四态之内。
func IsValidStyleStatus(s int) bool {
	return s >= StyleStatusOn && s <= StyleStatusAccepted
}

// IsPublicStyle 是否对所有人可见：官方上架，或用户投稿已收录。
func IsPublicStyle(s *Style) bool {
	if s == nil {
		return false
	}
	return (s.UserId == 0 && s.Status == StyleStatusOn) || s.Status == StyleStatusAccepted
}

// IsOfficialStyle 是否官方风格。
func (s *Style) IsOfficialStyle() bool { return s.UserId == 0 }

// CanUseStyle 套用计数口径：公开可见，或本人的私有风格（任意状态）。
func CanUseStyle(s *Style, userId int) bool {
	if IsPublicStyle(s) {
		return true
	}
	return s != nil && userId > 0 && s.UserId == userId
}

// publicStyleClause 公开列表 / 分类的可见性 SQL。
const publicStyleClause = "(user_id = 0 AND status = ?) OR status = ?"

func applyPublicStyleFilter(query *gorm.DB) *gorm.DB {
	return query.Where(publicStyleClause, StyleStatusOn, StyleStatusAccepted)
}

// splitCsv 逗号分隔字段拆成数组，去空白去空项。
func splitCsv(s string) []string {
	out := []string{}
	for _, item := range strings.Split(s, ",") {
		if v := strings.TrimSpace(item); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// TagList 拆成数组给前端。
func (s *Style) TagList() []string { return splitCsv(s.Tags) }

// KindList 拆成数组给前端；空数组表示图片 / 视频都适用。
func (s *Style) KindList() []string { return splitCsv(s.Kinds) }

// ModelList 适用图片模型；空数组表示全部图片模型。
func (s *Style) ModelList() []string { return splitCsv(s.Models) }

// RefURLList 参考图地址。存的是 JSON 数组，解析失败按没有参考图处理。
func (s *Style) RefURLList() []string {
	raw := strings.TrimSpace(s.RefUrls)
	if raw == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return []string{}
	}
	cleaned := make([]string, 0, len(out))
	for _, item := range out {
		if v := strings.TrimSpace(item); v != "" {
			cleaned = append(cleaned, v)
		}
	}
	return cleaned
}

// View 列表 / 详情响应；admin 为 true 时附带状态、排序与时间。
func (s *Style) View(admin bool) map[string]any {
	view := map[string]any{
		"id":        s.Id,
		"name":      s.Name,
		"cover_url": s.CoverUrl,
		"prompt":    s.Prompt,
		"negative":  s.Negative,
		"tags":      s.TagList(),
		"category":  s.Category,
		"kinds":     s.KindList(),
		"models":    s.ModelList(),
		"ref_urls":  s.RefURLList(),
		"uses":      s.Uses,
	}
	if admin {
		view["user_id"] = s.UserId
		view["sort_order"] = s.SortOrder
		view["status"] = s.Status
		view["source_asset_id"] = s.SourceAssetId
		view["created_at"] = s.CreatedAt
		view["updated_at"] = s.UpdatedAt
	}
	return view
}

// OwnerView 「我的风格」视图：公开视图 + 状态、来源图与时间。
func (s *Style) OwnerView() map[string]any {
	view := s.View(false)
	view["status"] = s.Status
	view["source_asset_id"] = s.SourceAssetId
	view["created_at"] = s.CreatedAt
	view["updated_at"] = s.UpdatedAt
	return view
}

// CountUserStyles 用户名下（未软删）的风格数，用于 100 条上限。
func CountUserStyles(userId int) (int64, error) {
	var n int64
	err := DB.Model(&Style{}).Where("user_id = ?", userId).Count(&n).Error
	return n, err
}

// UpdateStyleFields 按 ID 更新若干字段，自动补 updated_at。
func UpdateStyleFields(id int, fields map[string]any) error {
	fields["updated_at"] = common.GetTimestamp()
	return DB.Model(&Style{}).Where("id = ?", id).Updates(fields).Error
}

func (s *Style) Insert() error {
	now := common.GetTimestamp()
	s.CreatedAt, s.UpdatedAt = now, now
	if s.Status == 0 {
		s.Status = StyleStatusOn
	}
	return DB.Create(s).Error
}

// GetStyleById 按 ID 查询。
func GetStyleById(id int) (*Style, error) {
	s := &Style{}
	if err := DB.Where("id = ?", id).First(s).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s, nil
}

// StyleFilter 列表过滤条件。
type StyleFilter struct {
	Keyword  string
	Tag      string
	Category string
	// Kind image / video：命中 kinds 为空（都可）或包含该类型的行
	Kind string
	// Model 图片模型标识：命中 models 为空（全部模型）或包含该模型的行
	Model string
	// Status 为 nil 不按状态过滤
	Status *int
	// UserId 为 nil 不按归属过滤；「我的列表」传本人 ID
	UserId *int
	// Source official（user_id = 0）/ user（user_id > 0）/ 空不限
	Source string
	// Public 为 true 叠加公开可见口径：(user_id = 0 AND status = 1) OR status = 4
	Public bool
}

const (
	StyleSourceOfficial = "official"
	StyleSourceUser     = "user"
)

// applyStyleFilter 把过滤条件拼到查询上（列表与计数共用）。
func applyStyleFilter(query *gorm.DB, f StyleFilter) *gorm.DB {
	if f.Keyword != "" {
		like := "%" + f.Keyword + "%"
		query = query.Where("name LIKE ? OR prompt LIKE ?", like, like)
	}
	if f.Tag != "" {
		query = query.Where("tags LIKE ?", "%"+f.Tag+"%")
	}
	if f.Category != "" {
		query = query.Where("category = ?", f.Category)
	}
	query = applyStyleKindFilter(query, f.Kind)
	if f.Model != "" {
		query = query.Where("models = '' OR FIND_IN_SET(?, models)", f.Model)
	}
	if f.Status != nil {
		query = query.Where("status = ?", *f.Status)
	}
	if f.UserId != nil {
		query = query.Where("user_id = ?", *f.UserId)
	}
	switch f.Source {
	case StyleSourceOfficial:
		query = query.Where("user_id = 0")
	case StyleSourceUser:
		query = query.Where("user_id > 0")
	}
	if f.Public {
		query = applyPublicStyleFilter(query)
	}
	return query
}

// applyStyleKindFilter 把 kind 过滤拼到查询上：空 kinds 表示都适用。
func applyStyleKindFilter(query *gorm.DB, kind string) *gorm.DB {
	if kind == "" {
		return query
	}
	return query.Where("kinds = '' OR kinds LIKE ?", "%"+kind+"%")
}

// GetStyles 分页列表，按 sort_order 降序、id 降序。
func GetStyles(f StyleFilter, page *common.PageInfo) (list []*Style, total int64, err error) {
	query := applyStyleFilter(DB.Model(&Style{}), f)
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = query.Order("sort_order desc, id desc").
		Offset(page.GetStartIdx()).Limit(page.GetPageSize()).Find(&list).Error
	return list, total, err
}

// GetStyleCategories 固定场景分类。推荐不在这里，由前台自己放在分类前面。
func GetStyleCategories() ([]string, error) {
	out := make([]string, len(StyleCategories))
	copy(out, StyleCategories)
	return out, nil
}

// IncreaseStyleUses 套用风格时 +1。
func IncreaseStyleUses(id int) {
	DB.Model(&Style{}).Where("id = ?", id).Update("uses", gorm.Expr("uses + 1"))
}

// SeedStyles 不再回灌旧的提示词种子。
// 官方风格改由管理端录入（固定分类、适用模型、参考图）。空表重启如果再插入旧分类，会把删掉的风格补回来。
func SeedStyles() (created int, err error) {
	return 0, nil
}

// StyleRecent 用户最近套用过的风格，按人记，和全库套用次数分开。
type StyleRecent struct {
	Id      int   `json:"id" gorm:"comment:最近使用ID"`
	UserId  int   `json:"user_id" gorm:"uniqueIndex:idx_style_recent_user_style,priority:1;index;comment:用户ID"`
	StyleId int   `json:"style_id" gorm:"uniqueIndex:idx_style_recent_user_style,priority:2;index;comment:风格ID"`
	UsedAt  int64 `json:"used_at" gorm:"bigint;index;comment:最近套用时间"`
}

func (StyleRecent) TableName() string { return "style_recent" }

// TouchStyleRecent 套用时记下最近使用。同一用户同一风格只留一行。
func TouchStyleRecent(userId, styleId int) error {
	if userId <= 0 || styleId <= 0 {
		return nil
	}
	now := common.GetTimestamp()
	var row StyleRecent
	err := DB.Where("user_id = ? AND style_id = ?", userId, styleId).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return DB.Create(&StyleRecent{UserId: userId, StyleId: styleId, UsedAt: now}).Error
	}
	if err != nil {
		return err
	}
	return DB.Model(&StyleRecent{}).Where("id = ?", row.Id).Update("used_at", now).Error
}

// ListRecentStyles 最近套用，按使用时间倒序。只返回仍可见的行：公开风格，或本人的风格。
func ListRecentStyles(userId int, kind string, limit int) ([]*Style, error) {
	if userId <= 0 {
		return []*Style{}, nil
	}
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	var recents []StyleRecent
	if err := DB.Where("user_id = ?", userId).Order("used_at desc, id desc").Limit(limit).Find(&recents).Error; err != nil {
		return nil, err
	}
	if len(recents) == 0 {
		return []*Style{}, nil
	}
	ids := make([]int, 0, len(recents))
	for _, row := range recents {
		ids = append(ids, row.StyleId)
	}
	var found []*Style
	query := DB.Where("id IN ?", ids).
		Where("(user_id = ?) OR "+publicStyleClause, userId, StyleStatusOn, StyleStatusAccepted)
	if err := applyStyleKindFilter(query, kind).Find(&found).Error; err != nil {
		return nil, err
	}
	byID := map[int]*Style{}
	for _, item := range found {
		byID[item.Id] = item
	}
	out := make([]*Style, 0, len(found))
	for _, id := range ids {
		if item := byID[id]; item != nil {
			out = append(out, item)
		}
	}
	return out, nil
}
