package service

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/authz"
	"gorm.io/gorm"
)

// 管理员读取投影不改变方案归属，用户名只用于展示。
type BelloBuddyAdminPlan struct {
	model.BelloBuddyPlan
	OwnerUsername string `json:"owner_username"`
}

type BelloBuddyAdminPlanDetail struct {
	BelloBuddyAdminPlan
	Content     common.RawMessage `json:"content"`
	ContentJSON string            `json:"content_json"`
}

func BelloBuddyAdminPlans(db *gorm.DB, all bool) *gorm.DB {
	query := db.Model(&model.BelloBuddyPlan{})
	if !all {
		query = query.Where("bello_buddy_plans.visibility = ?", "public")
	}
	return query
}

func BelloBuddyAdminPlanOwners(query *gorm.DB) *gorm.DB {
	return query.Joins("LEFT JOIN users AS bello_plan_owner ON bello_plan_owner.id = bello_buddy_plans.owner_id").
		Select("bello_buddy_plans.*, COALESCE(bello_plan_owner.username, '') AS owner_username")
}

func GetBelloBuddyAdminPlan(db *gorm.DB, id int, all bool) (*BelloBuddyAdminPlanDetail, error) {
	var plan BelloBuddyAdminPlan
	err := BelloBuddyAdminPlanOwners(BelloBuddyAdminPlans(db, all)).Where("bello_buddy_plans.id = ?", id).First(&plan).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrBelloBuddyNotFound
	}
	if err != nil {
		return nil, err
	}
	return &BelloBuddyAdminPlanDetail{BelloBuddyAdminPlan: plan, Content: common.RawMessage(plan.BelloBuddyPlan.Content), ContentJSON: plan.BelloBuddyPlan.Content}, nil
}

// 关联权限按被编辑方案的归属判断，不借用管理员可见的其他用户私人方案。
func BelloBuddyPlanFilterScope(query *gorm.DB, target *model.BelloBuddyPlan) *gorm.DB {
	query = query.Where("bello_buddy_plans.kind = ?", "filter")
	if target.Visibility == "public" {
		return query.Where("bello_buddy_plans.visibility = ?", "public")
	}
	return query.Where("bello_buddy_plans.visibility = ? OR (bello_buddy_plans.visibility = ? AND bello_buddy_plans.owner_id = ?)", "public", "private", target.OwnerID)
}

func SaveBelloBuddyAdminPlan(userID, planID int, all bool, input BelloBuddyPlanInput) (*BelloBuddyPlanDetail, error) {
	return saveBelloBuddyPlan(userID, planID, true, all, input)
}

type BelloBuddyPlanPublication struct {
	Plan                      *BelloBuddyAdminPlan `json:"plan"`
	LinkedFilter              *BelloBuddyAdminPlan `json:"linked_filter"`
	RequiresFilterPublication bool                 `json:"requires_filter_publication"`
	PreviousOwnerID           int                  `json:"previous_owner_id,omitempty"`
	PreviousFilterOwnerID     int                  `json:"previous_filter_owner_id,omitempty"`
	PublishedAt               int64                `json:"published_at,omitempty"`
	SourcePlanID              int                  `json:"source_plan_id,omitempty"`
}

type BelloBuddyPlanPublicationInput struct {
	ExpectedVersion       int64 `json:"expected_version"`
	ExpectedFilterVersion int64 `json:"expected_filter_version"`
	PublishFilter         bool  `json:"publish_filter"`
}

// Private-plan management retains its existing root-only object scope.
func requireBelloBuddyPlanPublisher(userID int) error {
	var actor model.User
	if err := model.DB.Select("id", "role", "status").First(&actor, userID).Error; err != nil {
		return err
	}
	if actor.Status != common.UserStatusEnabled || actor.Role != common.RoleRootUser || !authz.Can(actor.Id, actor.Role, authz.BelloBuddyPlanRead) || !authz.Can(actor.Id, actor.Role, authz.BelloBuddyPlanWrite) {
		return &BelloBuddyError{http.StatusForbidden, "PERMISSION_DENIED", "需要私有方案管理权限"}
	}
	return nil
}

func GetBelloBuddyPlanPublication(userID, planID int) (*BelloBuddyPlanPublication, error) {
	if err := requireBelloBuddyPlanPublisher(userID); err != nil {
		return nil, err
	}
	return belloBuddyPlanPublication(model.DB, planID)
}

func belloBuddyPlanPublication(db *gorm.DB, planID int) (*BelloBuddyPlanPublication, error) {
	plan, err := GetBelloBuddyAdminPlan(db, planID, true)
	if err != nil {
		return nil, err
	}
	if plan.Visibility != "private" {
		return nil, ErrBelloBuddyConflict
	}
	preview := &BelloBuddyPlanPublication{Plan: &plan.BelloBuddyAdminPlan}
	if plan.FilterPlanID != 0 {
		var filter BelloBuddyAdminPlan
		query := BelloBuddyPlanFilterScope(db.Model(&model.BelloBuddyPlan{}), &plan.BelloBuddyPlan)
		if err := BelloBuddyAdminPlanOwners(query).Where("bello_buddy_plans.id = ?", plan.FilterPlanID).First(&filter).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, ErrBelloBuddyNotFound
			}
			return nil, err
		}
		if err := validateBelloBuddyFilterReference(common.RawMessage(plan.BelloBuddyPlan.Content), &filter.BelloBuddyPlan); err != nil {
			return nil, err
		}
		preview.LinkedFilter = &filter
		preview.RequiresFilterPublication = filter.Visibility == "private"
	}
	return preview, nil
}

func PublishBelloBuddyAdminPlan(userID, planID int, input BelloBuddyPlanPublicationInput) (*BelloBuddyPlanPublication, error) {
	if err := requireBelloBuddyPlanPublisher(userID); err != nil {
		return nil, err
	}
	if planID <= 0 || input.ExpectedVersion <= 0 || input.ExpectedFilterVersion < 0 {
		return nil, belloInvalid("请选择待公开方案的当前版本")
	}
	var result *BelloBuddyPlanPublication
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		var initial model.BelloBuddyPlan
		if err := tx.Select("id", "filter_plan_id").First(&initial, planID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrBelloBuddyNotFound
			}
			return err
		}
		if err := model.LockBelloBuddyPlans(tx, planID, initial.FilterPlanID); err != nil {
			return err
		}
		preview, err := belloBuddyPlanPublication(tx, planID)
		if err != nil {
			return err
		}
		if preview.Plan.Version != input.ExpectedVersion || preview.Plan.FilterPlanID != initial.FilterPlanID {
			return ErrBelloBuddyConflict
		}
		if preview.LinkedFilter == nil {
			if input.ExpectedFilterVersion != 0 || input.PublishFilter {
				return belloInvalid("当前方案没有关联筛选方案，请刷新后重试")
			}
		} else if preview.LinkedFilter.Version != input.ExpectedFilterVersion {
			return ErrBelloBuddyConflict
		}
		if preview.RequiresFilterPublication && !input.PublishFilter {
			return &BelloBuddyError{http.StatusBadRequest, "FILTER_PUBLICATION_REQUIRED", "请明确确认同时公开关联的私有筛选方案"}
		}
		preview.PreviousOwnerID = preview.Plan.OwnerID
		preview.SourcePlanID = planID
		if preview.LinkedFilter != nil {
			preview.PreviousFilterOwnerID = preview.LinkedFilter.OwnerID
		}
		// Retries of the same source/dependency version return the same public copy.
		sourceID := fmt.Sprintf("%d:%d:%d:%d", planID, input.ExpectedVersion, initial.FilterPlanID, input.ExpectedFilterVersion)
		source := model.BelloBuddyPlanSource{Namespace: "admin-publication:v1", Kind: preview.Plan.Kind, SourceID: sourceID, SourceHash: model.BelloBuddyIdentityHash("admin-publication:v1\x00" + sourceID), ContentHash: model.BelloBuddyIdentityHash(preview.Plan.Content), CreatedAt: common.GetTimestamp()}
		reserved, err := model.ReserveBelloBuddyPlanSource(tx, &source)
		if err != nil {
			return err
		}
		if reserved {
			var filter *model.BelloBuddyPlan
			if preview.LinkedFilter != nil {
				filter = &preview.LinkedFilter.BelloBuddyPlan
				if preview.RequiresFilterPublication {
					filter, err = copyBelloBuddyPlan(tx, 0, "public", filter, nil)
					if err != nil {
						return err
					}
				}
			}
			published, err := copyBelloBuddyPlan(tx, 0, "public", &preview.Plan.BelloBuddyPlan, filter)
			if err != nil {
				return err
			}
			source.PlanID = published.ID
			if err := tx.Model(&model.BelloBuddyPlanSource{}).Where("id = ?", source.ID).Update("plan_id", source.PlanID).Error; err != nil {
				return err
			}
		}
		published, err := GetBelloBuddyAdminPlan(tx, source.PlanID, true)
		if err != nil {
			return err
		}
		if published.Visibility != "public" || published.OwnerID != 0 {
			return ErrBelloBuddyConflict
		}
		preview.Plan = &published.BelloBuddyAdminPlan
		if published.FilterPlanID != 0 {
			filter, err := GetBelloBuddyAdminPlan(tx, published.FilterPlanID, true)
			if err != nil {
				return err
			}
			preview.LinkedFilter = &filter.BelloBuddyAdminPlan
		}
		preview.PublishedAt = common.GetTimestamp()
		result = preview
		return nil
	})
	return result, err
}
