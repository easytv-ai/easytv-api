package service

import (
	"errors"
	"fmt"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/setting"
	"gorm.io/gorm"
)

var (
	ErrRegistrationClosed = errors.New("暂未开放注册")
	ErrRegistrationLimit  = errors.New("今日注册数量已达上限，请明天再试")
)

type Registration struct {
	Attr       model.Attribution
	IP, Device string
	OAuth      *model.UserOAuth
}

type SignupGift struct {
	Points    int `json:"points"`
	ValidDays int `json:"valid_days"`
}

// RegisterUser 只用于新建账号。用户、第三方绑定、注册事件和礼包一起提交，
// 重复登录和唯一键冲突回查都不会再次赠送。
func RegisterUser(user *model.User, r Registration) (*SignupGift, error) {
	if !setting.RegistrationEnabled() {
		return nil, ErrRegistrationClosed
	}
	cfg := setting.GetGrowthConfig()
	r.Attr = r.Attr.Normalize()
	if len(r.Device) > 64 {
		r.Device = r.Device[:64]
	}
	user.Source, user.Medium, user.Campaign, user.BonusCode = r.Attr.Source, r.Attr.Medium, r.Attr.Campaign, r.Attr.BonusCode
	user.AffCode = model.NewAffCode()
	inviter := model.GetUserIdByAffCode(r.Attr.AffCode)
	if inviter > 0 && model.HasRegisterEventByDevice(r.Device, 0) {
		inviter = 0
	}
	err := createRegistration(user, r, inviter, cfg)
	if err != nil {
		return nil, err
	}
	model.AttachAnonEventsToUser(r.Attr.AnonId, user.Id)
	BindPartnerOnRegister(user.Id, r.Attr.PartnerCode)
	if r.Attr.BonusCode != "" {
		if _, err := ClaimBonusCode(user.Id, r.Attr.BonusCode); err != nil {
			common.SysLog(fmt.Sprintf("bonus code auto claim skipped user=%d: %v", user.Id, err))
		}
	}
	if cfg.SignupPoints <= 0 {
		return nil, nil
	}
	return &SignupGift{Points: cfg.SignupPoints, ValidDays: cfg.SignupValidDays}, nil
}

func createRegistration(user *model.User, r Registration, inviter int, cfg setting.GrowthConfig) error {
	// MySQL 的命名锁属于连接，在事务提交后释放，避免多实例同时通过今日上限。
	return model.DB.Connection(func(conn *gorm.DB) error {
		conn = conn.Session(&gorm.Session{NewDB: true})
		if r.IP != "" && (cfg.SignupDailyIpLimit > 0 || (inviter > 0 && cfg.InviteDailyIpLimit > 0)) {
			key := "easytv.signup:" + r.IP
			var acquired int
			if err := conn.Raw("SELECT GET_LOCK(?, 5)", key).Scan(&acquired).Error; err != nil {
				return err
			}
			if acquired != 1 {
				return errors.New("注册繁忙，请稍后重试")
			}
			defer conn.Exec("SELECT RELEASE_LOCK(?)", key)
		}
		return conn.Transaction(func(tx *gorm.DB) error {
			return registerTx(tx, user, r, inviter, cfg, time.Now().In(model.CheckinLocation))
		})
	})
}

func registerTx(tx *gorm.DB, user *model.User, r Registration, inviter int, cfg setting.GrowthConfig, now time.Time) error {
	var count int64
	if r.IP != "" && (cfg.SignupDailyIpLimit > 0 || (inviter > 0 && cfg.InviteDailyIpLimit > 0)) {
		start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
		events := tx.Model(&model.TrackEvent{}).Where("name = ? AND ip = ? AND created_at >= ? AND user_id > 0", model.TrackEventRegister, r.IP, start).Session(&gorm.Session{})
		if cfg.SignupDailyIpLimit > 0 {
			if err := events.Count(&count).Error; err != nil {
				return err
			}
			if count >= int64(cfg.SignupDailyIpLimit) {
				return ErrRegistrationLimit
			}
		}
		// 只有成功绑定的注册事件带邀请码，普通注册不占用邀请名额。
		if inviter > 0 && cfg.InviteDailyIpLimit > 0 {
			if err := events.Where("aff_code <> ''").Count(&count).Error; err != nil {
				return err
			}
			if count >= int64(cfg.InviteDailyIpLimit) {
				inviter = 0
			}
		}
	}
	user.InviterId = inviter
	if err := tx.Create(user).Error; err != nil {
		return err
	}
	if r.OAuth != nil {
		r.OAuth.UserId = user.Id
		if err := tx.Create(r.OAuth).Error; err != nil {
			return err
		}
	}
	ev := model.TrackEvent{UserId: user.Id, Name: model.TrackEventRegister, Ip: r.IP, Device: r.Device, CreatedAt: now.Unix(),
		Source: user.Source, Medium: user.Medium, Campaign: user.Campaign, BonusCode: user.BonusCode,
		Props: model.PropsJSON(map[string]any{"ref": r.Attr.AffCode, "inviter_id": inviter})}
	if inviter > 0 {
		ev.AffCode = r.Attr.AffCode
		if err := tx.Model(&model.User{}).Where("id = ?", inviter).Update("aff_count", gorm.Expr("aff_count + 1")).Error; err != nil {
			return err
		}
	}
	if err := tx.Create(&ev).Error; err != nil {
		return err
	}
	if cfg.SignupPoints > 0 {
		_, err := model.GrantPoints(tx, user.Id, model.LotSourceGift, cfg.SignupPoints, now.Unix()+int64(cfg.SignupValidDays)*86400, 0, 0, model.PointLogGrant, model.PointsBizSystem, setting.GrowthReasonSignupGift, fmt.Sprintf("新人礼包 %d 积分", cfg.SignupPoints), 0)
		return err
	}
	return nil
}
