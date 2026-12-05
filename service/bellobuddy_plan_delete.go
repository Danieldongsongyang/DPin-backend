package service

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

// The administration endpoint and self-service endpoint intentionally differ.
// A root session using self-service still only deletes its own private plans.
func DeleteBelloBuddyPlan(userID, planID int, expectedVersion int64, administration bool) (*model.BelloBuddyPlan, error) {
	if userID <= 0 || planID <= 0 || expectedVersion <= 0 {
		return nil, belloInvalid("删除需要有效的方案和当前版本，请重新读取方案")
	}
	var actor model.User
	if err := model.DB.Select("id", "role", "status").First(&actor, userID).Error; err != nil {
		return nil, ErrBelloBuddyNotFound
	}
	if actor.Status != common.UserStatusEnabled || (administration && actor.Role != common.RoleRootUser) {
		return nil, &BelloBuddyError{http.StatusForbidden, "PERMISSION_DENIED", "只有超级管理员可以从后台删除方案"}
	}
	var plan model.BelloBuddyPlan
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		if err := model.LockBelloBuddyPlans(tx, planID); err != nil {
			return err
		}
		query := tx.Where("id = ?", planID)
		if !administration {
			query = query.Where("visibility = ? AND owner_id = ?", "private", userID)
		}
		if err := query.First(&plan).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrBelloBuddyNotFound
			}
			return err
		}
		if plan.Version != expectedVersion {
			return ErrBelloBuddyConflict
		}
		// Include offline jobs and disabled plans: their saved configuration remains a reference.
		var jobs []struct {
			Name, JobID, DisplayName string
			AccountID                int
		}
		jobQuery := tx.Model(&model.BelloBuddyJob{}).
			Joins("LEFT JOIN bello_buddy_accounts ON bello_buddy_accounts.id = bello_buddy_jobs.account_id").
			Where("bello_buddy_jobs.filter_plan_id = ? OR bello_buddy_jobs.communication_id = ?", planID, planID)
		var jobCount int64
		if err := jobQuery.Count(&jobCount).Error; err != nil {
			return err
		}
		if err := jobQuery.Select("bello_buddy_jobs.name, bello_buddy_jobs.job_id, bello_buddy_jobs.account_id, bello_buddy_accounts.display_name").Order("bello_buddy_jobs.id").Limit(20).Scan(&jobs).Error; err != nil {
			return err
		}
		var dependents []model.BelloBuddyPlan
		dependentQuery := tx.Model(&model.BelloBuddyPlan{}).Where("filter_plan_id = ?", planID)
		var dependentCount int64
		if err := dependentQuery.Count(&dependentCount).Error; err != nil {
			return err
		}
		if err := dependentQuery.Select("id", "name").Order("id").Limit(20).Find(&dependents).Error; err != nil {
			return err
		}
		if jobCount > 0 || dependentCount > 0 {
			locations := make([]string, 0, len(jobs)+len(dependents))
			for _, job := range jobs {
				locations = append(locations, fmt.Sprintf("岗位「%s」（%s，账号 %s #%d）", job.Name, job.JobID, job.DisplayName, job.AccountID))
			}
			for _, dependent := range dependents {
				locations = append(locations, fmt.Sprintf("沟通方案「%s」#%d", dependent.Name, dependent.ID))
			}
			return &BelloBuddyError{http.StatusConflict, "PLAN_IN_USE", fmt.Sprintf("方案被 %d 个岗位、%d 个沟通方案引用，请先替换或解除关联后删除（各最多展示 20 条）：%s", jobCount, dependentCount, strings.Join(locations, "；"))}
		}
		now := time.Now()
		result := tx.Model(&model.BelloBuddyPlan{}).Where("id = ? AND version = ?", planID, expectedVersion).
			Updates(map[string]any{"deleted_at": now, "updated_at": now.Unix(), "version": expectedVersion + 1})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrBelloBuddyConflict
		}
		plan.Version++
		plan.UpdatedAt = now.Unix()
		plan.DeletedAt = gorm.DeletedAt{Time: now, Valid: true}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &plan, nil
}
