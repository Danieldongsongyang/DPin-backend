package service

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 用户级管理员配置复用 options 存储，不写入用户可修改的个人偏好。
const belloBuddyResumePolicyPrefix = "BelloBuddyResumeUploadUser:"

var ErrBelloBuddyResumeUploadDisabled = &BelloBuddyError{http.StatusForbidden, "RESUME_UPLOAD_DISABLED", "管理员未开启简历上传，附件仅在招聘平台接收"}

type BelloBuddyResumePolicy struct {
	UserID              int  `json:"user_id"`
	ResumeUploadEnabled bool `json:"resume_upload_enabled"`
}

func GetBelloBuddyResumePolicy(db *gorm.DB, userID int) (*BelloBuddyResumePolicy, error) {
	policy := &BelloBuddyResumePolicy{UserID: userID}
	var option model.Option
	err := db.Where(&model.Option{Key: belloBuddyResumePolicyPrefix + strconv.Itoa(userID)}).Take(&option).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return policy, nil
	}
	if err != nil {
		return nil, err
	}
	policy.ResumeUploadEnabled = option.Value == "true"
	return policy, nil
}

func SaveBelloBuddyResumePolicy(db *gorm.DB, userID int, enabled bool) error {
	option := model.Option{Key: belloBuddyResumePolicyPrefix + strconv.Itoa(userID), Value: strconv.FormatBool(enabled)}
	return db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "key"}}, DoUpdates: clause.AssignmentColumns([]string{"value"})}).Create(&option).Error
}

func RequireBelloBuddyResumeUpload(db *gorm.DB, userID int) error {
	policy, err := GetBelloBuddyResumePolicy(db, userID)
	if err != nil {
		return err
	}
	if !policy.ResumeUploadEnabled {
		return ErrBelloBuddyResumeUploadDisabled
	}
	return nil
}
