package service

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// The pre-delete schema is deliberately independent of the current model.
type legacyDeletionPlan struct {
	ID            int    `gorm:"primaryKey"`
	Kind          string `gorm:"type:varchar(32);not null;index"`
	Name          string `gorm:"type:varchar(128);not null"`
	Visibility    string `gorm:"type:varchar(16);not null;index"`
	OwnerID       int    `gorm:"not null;index"`
	Enabled       bool   `gorm:"not null"`
	Content       string `gorm:"type:text;not null"`
	SchemaVersion int    `gorm:"not null"`
	Version       int64  `gorm:"not null"`
	FilterPlanID  int
	CreatedAt     int64
	UpdatedAt     int64
}

func (legacyDeletionPlan) TableName() string { return "bello_buddy_plans" }

func TestBelloBuddyPlanDeletionDatabaseMatrix(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case common.DatabaseTypeSQLite:
				driver = sqlite.Open(filepath.Join(t.TempDir(), "plans.db"))
			case common.DatabaseTypeMySQL:
				if os.Getenv("TEST_MYSQL_DSN") == "" {
					t.Skip("real MySQL verification required")
				}
				driver = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
			case common.DatabaseTypePostgreSQL:
				if os.Getenv("TEST_POSTGRES_DSN") == "" {
					t.Skip("real PostgreSQL verification required")
				}
				driver = postgres.Open(os.Getenv("TEST_POSTGRES_DSN"))
			}
			db, err := gorm.Open(driver, &gorm.Config{})
			require.NoError(t, err)
			oldDB := model.DB
			model.DB = db
			oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
			common.SetDatabaseTypes(dialect, dialect)
			tables := []any{&model.User{}, &model.BelloBuddyPlan{}, &model.BelloBuddyPlanSource{}, &model.BelloBuddyAccount{}, &model.BelloBuddyJob{}}
			t.Cleanup(func() {
				model.DB = oldDB
				common.SetDatabaseTypes(oldMain, oldLog)
				for i := len(tables) - 1; i >= 0; i-- {
					require.NoError(t, db.Migrator().DropTable(tables[i]))
				}
				sqlDB, _ := db.DB()
				_ = sqlDB.Close()
			})
			// Fresh schema and repeated migration, followed by an upgrade containing real data.
			for range 2 {
				require.NoError(t, db.AutoMigrate(tables...))
			}
			require.NoError(t, db.Migrator().DropTable(&model.BelloBuddyPlan{}))
			require.NoError(t, db.AutoMigrate(&legacyDeletionPlan{}))
			legacy := legacyDeletionPlan{ID: 1, Kind: "filter", Name: "旧筛选", Visibility: "public", Enabled: true, Content: `{"id":"old-filter","name":"旧筛选"}`, SchemaVersion: 1, Version: 7}
			require.NoError(t, db.Create(&legacy).Error)
			for range 2 {
				require.NoError(t, db.AutoMigrate(tables...))
			}
			var migrated model.BelloBuddyPlan
			require.NoError(t, db.First(&migrated, 1).Error)
			require.Equal(t, int64(7), migrated.Version)
			require.Equal(t, legacy.Content, migrated.Content)
			require.False(t, migrated.DeletedAt.Valid)
			require.True(t, db.Migrator().HasIndex(&model.BelloBuddyPlan{}, "idx_bello_buddy_plans_deleted_at"))
			users := []model.User{{Id: 1, Username: "plan_root", Role: common.RoleRootUser, Status: common.UserStatusEnabled, AffCode: "pd1"}, {Id: 2, Username: "plan_owner", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, AffCode: "pd2"}, {Id: 3, Username: "plan_admin", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, AffCode: "pd3"}}
			require.NoError(t, db.Create(&users).Error)
			private := model.BelloBuddyPlan{ID: 2, Kind: "communication", Name: "私人沟通", Visibility: "private", OwnerID: 2, Enabled: true, Content: `{"id":"private","scheme_name":"私人沟通","schema_defs":["BeiliaoConfig"]}`, SchemaVersion: 1, Version: 3}
			require.NoError(t, db.Create(&private).Error)
			t.Run("ownership_and_root_boundary", func(t *testing.T) {
				_, err := DeleteBelloBuddyPlan(3, private.ID, private.Version, false)
				require.ErrorIs(t, err, ErrBelloBuddyNotFound)
				_, err = DeleteBelloBuddyPlan(3, private.ID, private.Version, true)
				require.Equal(t, "PERMISSION_DENIED", BelloBuddyErrorResponse(err).Code)
				_, err = DeleteBelloBuddyPlan(1, 1, 7, false)
				require.ErrorIs(t, err, ErrBelloBuddyNotFound)
				_, err = DeleteBelloBuddyPlan(2, private.ID, 2, false)
				require.ErrorIs(t, err, ErrBelloBuddyConflict)
				_, err = DeleteBelloBuddyPlan(2, private.ID, 0, false)
				require.Error(t, err)
			})
			t.Run("job_reference_blocks_until_unbound", func(t *testing.T) {
				account := model.BelloBuddyAccount{UserID: 2, AccountKey: "boss-a", AccountHash: model.BelloBuddyIdentityHash("boss-a"), Platform: "boss", Version: 1}
				require.NoError(t, db.Create(&account).Error)
				job := model.BelloBuddyJob{AccountID: account.ID, JobHash: model.BelloBuddyIdentityHash("job-a"), JobID: "job-a", Name: "天猫运营", CommunicationMode: "plan", CommunicationID: private.ID, Version: 1}
				require.NoError(t, db.Create(&job).Error)
				_, err := DeleteBelloBuddyPlan(2, private.ID, private.Version, false)
				require.Equal(t, "PLAN_IN_USE", BelloBuddyErrorResponse(err).Code)
				require.Contains(t, err.Error(), job.Name)
				require.NoError(t, db.Model(&job).Update("communication_id", 0).Error)
			})
			t.Run("dependent_plan_blocks_even_when_disabled", func(t *testing.T) {
				require.NoError(t, db.Model(&private).Updates(map[string]any{"filter_plan_id": 1, "enabled": false}).Error)
				_, err := DeleteBelloBuddyPlan(1, 1, 7, true)
				require.Equal(t, "PLAN_IN_USE", BelloBuddyErrorResponse(err).Code)
				require.Contains(t, err.Error(), private.Name)
			})
			t.Run("soft_delete_hides_and_stale_save_cannot_recreate", func(t *testing.T) {
				deleted, err := DeleteBelloBuddyPlan(2, private.ID, private.Version, false)
				require.NoError(t, err)
				require.Equal(t, private.Version+1, deleted.Version)
				_, err = GetBelloBuddyPlan(db, 2, private.ID, "", false)
				require.ErrorIs(t, err, ErrBelloBuddyNotFound)
				_, err = GetBelloBuddyAdminPlan(db, private.ID, true)
				require.ErrorIs(t, err, ErrBelloBuddyNotFound)
				_, err = DeleteBelloBuddyPlan(2, private.ID, private.Version, false)
				require.ErrorIs(t, err, ErrBelloBuddyNotFound)
				on := true
				_, err = SaveBelloBuddyPlan(2, private.ID, false, BelloBuddyPlanInput{Kind: "communication", Name: private.Name, Enabled: &on, SchemaVersion: 1, ExpectedVersion: private.Version, Content: common.RawMessage(private.Content)})
				require.ErrorIs(t, err, ErrBelloBuddyNotFound)
				var historical model.BelloBuddyPlan
				require.NoError(t, db.Unscoped().First(&historical, private.ID).Error)
				require.True(t, historical.DeletedAt.Valid)
				require.Equal(t, private.Content, historical.Content)
				_, err = DeleteBelloBuddyPlan(1, 1, 7, true)
				require.NoError(t, err)
				_, err = CopyBelloBuddyPlan(2, 1, 7)
				require.ErrorIs(t, err, ErrBelloBuddyNotFound)
			})
			t.Run("concurrent_binding_and_deletion_never_leave_dangling_reference", func(t *testing.T) {
				plan := model.BelloBuddyPlan{ID: 10, Kind: "communication", Name: "并发沟通", Visibility: "private", OwnerID: 2, Enabled: true, Content: `{"id":"concurrent","scheme_name":"并发沟通","schema_defs":["BeiliaoConfig"]}`, SchemaVersion: 1, Version: 1}
				require.NoError(t, db.Create(&plan).Error)
				account := model.BelloBuddyAccount{UserID: 2, AccountKey: "race-account", AccountHash: model.BelloBuddyIdentityHash("race-account"), Platform: "boss", Version: 1}
				require.NoError(t, db.Create(&account).Error)
				job := model.BelloBuddyJob{AccountID: account.ID, JobID: "race-job", JobHash: model.BelloBuddyIdentityHash("race-job"), Online: true, FilterMode: "pass_all", CommunicationMode: "jump", Version: 1}
				require.NoError(t, db.Create(&job).Error)
				start := make(chan struct{})
				deleted := make(chan error, 1)
				bound := make(chan error, 1)
				go func() { <-start; _, err := DeleteBelloBuddyPlan(2, plan.ID, 1, false); deleted <- err }()
				go func() {
					<-start
					limit := 10
					_, err := SaveBelloBuddyJobConfigs(2, account.AccountKey, []BelloBuddyJobConfigInput{{JobID: job.JobID, ExpectedVersion: 1, FilterMode: "pass_all", CommunicationMode: "plan", CommunicationID: plan.ID, GreetingLimit: &limit}})
					bound <- err
				}()
				close(start)
				deleteErr, bindErr := <-deleted, <-bound
				require.True(t, deleteErr == nil || bindErr == nil, "at least one transaction must complete: delete=%v bind=%v", deleteErr, bindErr)
				require.NoError(t, db.Unscoped().First(&plan, plan.ID).Error)
				require.NoError(t, db.First(&job, job.ID).Error)
				if plan.DeletedAt.Valid {
					require.Zero(t, job.CommunicationID)
				} else if job.CommunicationID != 0 {
					require.Equal(t, plan.ID, job.CommunicationID)
				}
			})
		})
	}
}
