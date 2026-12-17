package model

import (
	"errors"
	"time"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// AIOperation 只保留请求摘要和短期结果。相同用户、空间、请求号只能抢到一次执行权。
type AIOperation struct {
	Id          string `gorm:"primaryKey;type:char(64)"`
	Fingerprint string `gorm:"type:char(64);not null"`
	Response    string `gorm:"type:longtext"`
	CreatedAt   int64  `gorm:"index"`
}

func (AIOperation) TableName() string { return "ai_operation" }

func FindAIOperation(id string) (*AIOperation, error) {
	var op AIOperation
	err := DB.Where("id = ?", id).Take(&op).Error
	return &op, err
}

// 使用唯一键而非先查后写，跨进程重试也不会重复发起模型调用。
func ClaimAIOperation(op *AIOperation) (bool, error) {
	err := DB.Create(op).Error
	if err == nil {
		return true, nil
	}
	var duplicate *mysql.MySQLError
	if !errors.As(err, &duplicate) || duplicate.Number != 1062 {
		return false, err
	}
	existing, err := FindAIOperation(op.Id)
	if err != nil {
		return false, err
	}
	if existing.Fingerprint != op.Fingerprint {
		return false, errors.New("请求编号已被其他操作使用")
	}
	*op = *existing
	return false, nil
}

func FinishAIOperation(id string, response string) error {
	// 结果可能包含完整剧本或翻译正文，避免在慢查询和调试日志中记录参数。
	return DB.Session(&gorm.Session{Logger: logger.Discard}).Model(&AIOperation{}).
		Where("id = ?", id).Update("response", response).Error
}

func ExpireAIOperations() error {
	return DB.Where("created_at < ?", time.Now().Add(-24*time.Hour).Unix()).Delete(&AIOperation{}).Error
}
