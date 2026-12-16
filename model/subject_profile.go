package model

import (
	"encoding/json"
	"sort"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SubjectProfile 为每个造型保留自己的参考图。旧版本没有这些字段时不覆盖当前造型。
type SubjectProfile struct {
	Folder       string          `json:"folder" gorm:"type:varchar(50);default:''"`
	Tags         json.RawMessage `json:"tags,omitempty" gorm:"type:text;serializer:json"`
	Looks        json.RawMessage `json:"looks,omitempty" gorm:"type:longtext;serializer:json"`
	VoiceAssetId int             `json:"voice_asset_id" gorm:"default:0"`
	VoiceUrl     string          `json:"voice_url" gorm:"type:varchar(1000);default:''"`
}

type SubjectLook struct {
	Name string       `json:"name"`
	Look string       `json:"look"`
	Refs []SubjectRef `json:"refs"`
}

func (p SubjectProfile) Variants() []SubjectLook {
	var rows []SubjectLook
	_ = json.Unmarshal(p.Looks, &rows)
	return rows
}

type SubjectFavorite struct {
	UserId    int `gorm:"primaryKey;autoIncrement:false"`
	SubjectId int `gorm:"primaryKey;autoIncrement:false;index"`
}

func MatchingSubjects(userId, teamId int, names []string) ([]Subject, error) {
	var rows []Subject
	err := subjectLibrary(userId, teamId).Select("id", "kind", "name").Where("name IN ?", names).Order("id desc").Find(&rows).Error
	return rows, err
}
func (SubjectFavorite) TableName() string { return "subject_favorite" }

func subjectLibrary(userId, teamId int) *gorm.DB {
	q := DB.Model(&Subject{})
	if teamId == 0 {
		return q.Where("user_id = ? AND team_id = 0", userId)
	}
	return q.Where("team_id = ?", teamId)
}

func SetSubjectFavorite(userId, teamId, id int, on bool) error {
	var row Subject
	if err := subjectLibrary(userId, teamId).Select("id").Where("id = ?", id).First(&row).Error; err != nil {
		return wrapNotFound(err)
	}
	item := SubjectFavorite{UserId: userId, SubjectId: id}
	if on {
		return DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&item).Error
	}
	return DB.Where("user_id = ? AND subject_id = ?", userId, id).Delete(&SubjectFavorite{}).Error
}

// 分类筛选选项需涵盖完整空间，不能只从已加载的一页取。
func SubjectFilters(userId, teamId int) (folders, tags []string, err error) {
	var rows []Subject
	err = subjectLibrary(userId, teamId).Select("folder", "tags").Where("folder <> '' OR tags IS NOT NULL").Find(&rows).Error
	folders, tags = []string{}, []string{}
	seenFolders, seenTags := map[string]bool{}, map[string]bool{}
	for _, row := range rows {
		if row.Folder != "" && !seenFolders[row.Folder] {
			folders = append(folders, row.Folder)
			seenFolders[row.Folder] = true
		}
		var list []string
		_ = json.Unmarshal(row.Tags, &list)
		for _, tag := range list {
			if !seenTags[tag] {
				tags = append(tags, tag)
				seenTags[tag] = true
			}
		}
	}
	sort.Strings(folders)
	sort.Strings(tags)
	return
}
