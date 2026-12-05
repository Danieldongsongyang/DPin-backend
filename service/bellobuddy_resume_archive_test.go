package service

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type resumeFakeFeishu struct {
	config                                    ResumeArchiveConfig
	records                                   map[string]*FeishuArchiveRecord
	hashes                                    map[string]string
	jobWrites, talentWrites, uploads, removes int
	jobUpdates                                int
	fault                                     string
	hrType                                    string
	multiple                                  bool
	talentRead                                func(context.Context, string, *FeishuArchiveRecord) (*FeishuArchiveRecord, error)
}

func (f *resumeFakeFeishu) Field(_ context.Context, _ string, id string) (*FeishuArchiveField, error) {
	key := ""
	for name, value := range f.config.Target.Fields {
		if value == id {
			key = name
		}
	}
	typeName := "text"
	switch key {
	case "hr":
		typeName = f.hrType
	case "resume":
		typeName = "attachment"
	case "job_link":
		typeName = "link"
	case "downloaded_at", "archived_at":
		typeName = "datetime"
	}
	field := &FeishuArchiveField{ID: id, Type: typeName, Multiple: f.multiple}
	field.Options = append(field.Options, struct {
		Name string `json:"name"`
		ID   string `json:"id"`
	}{Name: "F1_TEST"}, struct {
		Name string `json:"name"`
		ID   string `json:"id"`
	}{Name: "F1_TEST_B"})
	return field, nil
}
func (f *resumeFakeFeishu) Get(ctx context.Context, table string, id string) (*FeishuArchiveRecord, error) {
	if f.fault == "job_get_unavailable" && table == f.config.Target.JobTable {
		return nil, resumeUnknown("CLI_TIMEOUT")
	}
	record := f.records[id]
	if record == nil {
		return nil, resumeUnknown("FEISHU_RECORD_MISSING")
	}
	if table == f.config.Target.TalentTable && f.talentRead != nil {
		return f.talentRead(ctx, id, record)
	}
	return record, nil
}
func (f *resumeFakeFeishu) Search(_ context.Context, _ string, field, value string) ([]FeishuArchiveRecord, error) {
	if f.fault == "talent_search_unavailable" {
		return nil, resumeUnknown("CLI_TIMEOUT")
	}
	records := []FeishuArchiveRecord{}
	for _, record := range f.records {
		if record.Fields[field] == value {
			records = append(records, *record)
		}
	}
	return records, nil
}
func (f *resumeFakeFeishu) SearchJobs(_ context.Context, _ string, hr, jobID string) ([]FeishuArchiveRecord, error) {
	if f.fault == "job_search_unavailable" {
		return nil, resumeUnknown("CLI_TIMEOUT")
	}
	records := []FeishuArchiveRecord{}
	for _, record := range f.records {
		if record.Fields[f.config.Target.Fields["hr"]] == hr && record.Fields[f.config.JobSync.Fields["platform"]] == "BOSS直聘" && record.Fields[f.config.JobSync.Fields["job_id"]] == jobID {
			records = append(records, *record)
		}
	}
	return records, nil
}
func (f *resumeFakeFeishu) Write(_ context.Context, table, id string, fields map[string]any) (map[string]any, error) {
	creating := id == ""
	if creating {
		if table == f.config.Target.JobTable {
			f.jobWrites++
			id = fmt.Sprintf("rec_job_%d", f.jobWrites)
		} else {
			f.talentWrites++
			id = fmt.Sprintf("rec_talent_%d", f.talentWrites)
		}
		f.records[id] = &FeishuArchiveRecord{ID: id, Fields: map[string]any{}}
	}
	if !creating && table == f.config.Target.JobTable {
		f.jobUpdates++
	}
	data, _ := common.Marshal(fields)
	normalized := map[string]any{}
	_ = common.Unmarshal(data, &normalized)
	for key, value := range normalized {
		f.records[id].Fields[key] = value
	}
	if (creating && table == f.config.Target.JobTable && f.fault == "job_response_lost") || (creating && table == f.config.Target.TalentTable && f.fault == "talent_response_lost") || (!creating && f.fault == "time_response_lost" && fields[f.config.Target.Fields["archived_at"]] != nil) {
		return nil, resumeUnknown("CLI_TIMEOUT")
	}
	if !creating && table == f.config.Target.JobTable && f.fault == "catalog_update_lost" {
		return nil, resumeUnknown("CLI_TIMEOUT")
	}
	return map[string]any{"record": map[string]any{"record_id": id}}, nil
}
func (f *resumeFakeFeishu) Upload(_ context.Context, id, name string) (map[string]any, error) {
	f.uploads++
	token := fmt.Sprintf("file_%d", f.uploads)
	data, err := os.ReadFile(filepath.Join(f.config.DataDir, "files", name))
	if err != nil {
		return nil, err
	}
	f.hashes[token] = model.BelloBuddyIdentityHash(string(data))
	if f.fault != "media_only" {
		attachments, _ := f.records[id].Fields[f.config.Target.Fields["resume"]].([]any)
		f.records[id].Fields[f.config.Target.Fields["resume"]] = append(attachments, map[string]any{"file_token": token, "name": name, "size": float64(len(data))})
	}
	if f.fault == "media_only" || f.fault == "attachment_response_lost" {
		return nil, resumeUnknown("CLI_TIMEOUT")
	}
	return map[string]any{"ok": true}, nil
}
func (f *resumeFakeFeishu) Remove(_ context.Context, id string, tokens []string) (map[string]any, error) {
	f.removes++
	if f.fault == "remove_not_applied" {
		return nil, resumeUnknown("CLI_TIMEOUT")
	}
	attachments, _ := f.records[id].Fields[f.config.Target.Fields["resume"]].([]any)
	keep := []any{}
	for _, item := range attachments {
		value := item.(map[string]any)
		found := false
		for _, token := range tokens {
			if value["file_token"] == token {
				found = true
			}
		}
		if !found {
			keep = append(keep, item)
		}
	}
	f.records[id].Fields[f.config.Target.Fields["resume"]] = keep
	if f.fault == "remove_response_lost" {
		return nil, resumeUnknown("CLI_TIMEOUT")
	}
	return map[string]any{"ok": true}, nil
}
func (f *resumeFakeFeishu) DownloadHash(_ context.Context, _ string, token string) (string, error) {
	if f.fault == "hash_mismatch" {
		return "incorrect", nil
	}
	return f.hashes[token], nil
}

func resumeFixturePDF(label string) []byte {
	objects := []string{"<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>", "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>", "", "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"}
	stream := "BT /F1 12 Tf 20 150 Td (F1_TEST " + label + ") Tj ET"
	objects[3] = fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream)
	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n")
	offsets := []int{0}
	for i, object := range objects {
		offsets = append(offsets, pdf.Len())
		fmt.Fprintf(&pdf, "%d 0 obj\n%s\nendobj\n", i+1, object)
	}
	xref := pdf.Len()
	fmt.Fprintf(&pdf, "xref\n0 %d\n0000000000 65535 f \n", len(offsets))
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&pdf, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&pdf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets), xref)
	return pdf.Bytes()
}

func TestBelloBuddyResumeArchiveDatabaseMatrix(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case common.DatabaseTypeSQLite:
				driver = sqlite.Open(filepath.Join(t.TempDir(), "f1.db"))
			case common.DatabaseTypeMySQL:
				if os.Getenv("TEST_MYSQL_DSN") == "" {
					t.Skip("必须另行完成真实 MySQL 验证")
				}
				driver = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
			case common.DatabaseTypePostgreSQL:
				if os.Getenv("TEST_POSTGRES_DSN") == "" {
					t.Skip("必须另行完成真实 PostgreSQL 验证")
				}
				driver = postgres.Open(os.Getenv("TEST_POSTGRES_DSN"))
			}
			db, err := gorm.Open(driver, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
			common.SetDatabaseTypes(dialect, dialect)
			t.Cleanup(func() { common.SetDatabaseTypes(oldMain, oldLog) })
			base := []any{&model.Option{}, &model.User{}, &model.BelloBuddyAccount{}, &model.BelloBuddyJob{}}
			tables := append(base, model.BelloBuddyResumeModels()...)
			t.Cleanup(func() {
				for i := len(tables) - 1; i >= 0; i-- {
					_ = db.Migrator().DropTable(tables[i])
				}
				sqlDB, _ := db.DB()
				_ = sqlDB.Close()
			})
			versionQuery := "SELECT sqlite_version()"
			if dialect == common.DatabaseTypeMySQL {
				versionQuery = "SELECT VERSION()"
			}
			if dialect == common.DatabaseTypePostgreSQL {
				versionQuery = "SHOW server_version"
			}
			var version string
			require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
			t.Logf("真实数据库 %s %s", dialect, version)
			// 全新建库和重复启动同样覆盖；随后重建旧版账号结构验证真实升级。
			for range 2 {
				require.NoError(t, db.AutoMigrate(tables...))
			}
			for i := len(tables) - 1; i >= 0; i-- {
				require.NoError(t, db.Migrator().DropTable(tables[i]))
			}
			// 最新主模型先建库并保留代表性账号／职位，再升级新增归档模型。
			require.NoError(t, db.AutoMigrate(&model.Option{}, &model.User{}, &legacyCatalogAccount{}, &model.BelloBuddyJob{}))
			users := []model.User{{Id: 1, Username: "F1_TEST", DisplayName: "不作为HR匹配来源", Status: common.UserStatusEnabled, AffCode: "f1_a"}, {Id: 2, Username: "F1_TEST_B", Status: common.UserStatusEnabled, AffCode: "f1_b"}}
			require.NoError(t, db.Create(&users).Error)
			t.Run("administrator_resume_policy_defaults_off_and_is_per_user", func(t *testing.T) {
				require.ErrorIs(t, RequireBelloBuddyResumeUpload(db, 1), ErrBelloBuddyResumeUploadDisabled)
				require.NoError(t, SaveBelloBuddyResumePolicy(db, 1, true))
				require.NoError(t, RequireBelloBuddyResumeUpload(db, 1))
				require.ErrorIs(t, RequireBelloBuddyResumeUpload(db, 2), ErrBelloBuddyResumeUploadDisabled)
				require.NoError(t, SaveBelloBuddyResumePolicy(db, 1, false))
				require.ErrorIs(t, RequireBelloBuddyResumeUpload(db, 1), ErrBelloBuddyResumeUploadDisabled)
			})
			for _, user := range users {
				require.NoError(t, SaveBelloBuddyResumePolicy(db, user.Id, true))
			}
			accounts := []legacyCatalogAccount{{UserID: 1, AccountKey: "account-A", AccountHash: model.BelloBuddyIdentityHash("account-A"), DisplayName: "F1_TEST A", Platform: "boss", Version: 1}, {UserID: 1, AccountKey: "account-B", AccountHash: model.BelloBuddyIdentityHash("account-B"), Platform: "boss", Version: 1}, {UserID: 2, AccountKey: "account-A", AccountHash: model.BelloBuddyIdentityHash("account-A"), Platform: "boss", Version: 1}}
			require.NoError(t, db.Create(&accounts).Error)
			jobs := []model.BelloBuddyJob{{AccountID: 1, JobID: "job-A", JobHash: model.BelloBuddyIdentityHash("job-A"), Name: "F1_TEST岗位", Version: 1}, {AccountID: 2, JobID: "job-A", JobHash: model.BelloBuddyIdentityHash("job-A"), Name: "F1_TEST岗位", Version: 1}, {AccountID: 3, JobID: "job-A", JobHash: model.BelloBuddyIdentityHash("job-A"), Name: "F1_TEST岗位", Version: 1}, {AccountID: 1, JobID: "job-B", JobHash: model.BelloBuddyIdentityHash("job-B"), Name: "F1_TEST岗位", Version: 1}}
			require.NoError(t, db.Create(&jobs).Error)
			require.NoError(t, db.AutoMigrate(&legacyResumeJobMap{}))
			legacyMap := legacyResumeJobMap{MapKey: "legacy_map", RecordID: "rec_legacy", AttemptID: "legacy_attempt"}
			require.NoError(t, db.Create(&legacyMap).Error)
			require.NoError(t, db.AutoMigrate(&legacyResumeLease{}, &legacyResumeAttempt{}))
			legacyLease := legacyResumeLease{ID: "legacy_lease", Owner: "old_owner", BusyArchiveID: 42}
			legacyAttempt := legacyResumeAttempt{ID: "legacy_attempt", ArchiveID: 42, Operation: "job_create", State: "confirmed", Receipt: "legacy_receipt"}
			require.NoError(t, db.Create(&legacyLease).Error)
			require.NoError(t, db.Create(&legacyAttempt).Error)
			for range 2 {
				require.NoError(t, db.AutoMigrate(tables...))
			}
			var upgradedMap model.BelloBuddyResumeJobMap
			var upgradedAccount model.BelloBuddyAccount
			require.NoError(t, db.First(&upgradedAccount, 1).Error)
			assert.Empty(t, upgradedAccount.PlatformAccountID)
			assert.Equal(t, "account-A", upgradedAccount.AccountKey)
			require.NoError(t, db.First(&upgradedMap, legacyMap.ID).Error)
			assert.Equal(t, "rec_legacy", upgradedMap.RecordID)
			assert.Equal(t, "legacy_attempt", upgradedMap.AttemptID)
			var upgradedLease model.BelloBuddyResumeLease
			var upgradedAttempt model.BelloBuddyResumeAttempt
			require.NoError(t, db.First(&upgradedLease, "id = ?", legacyLease.ID).Error)
			require.NoError(t, db.First(&upgradedAttempt, "id = ?", legacyAttempt.ID).Error)
			assert.Equal(t, 42, upgradedLease.BusyArchiveID)
			assert.Zero(t, upgradedLease.BusyJobSyncID)
			assert.Equal(t, "legacy_receipt", upgradedAttempt.Receipt)
			assert.Zero(t, upgradedAttempt.JobSyncID)
			var preserved model.BelloBuddyJob
			require.NoError(t, db.First(&preserved, 1).Error)
			assert.Equal(t, "F1_TEST岗位", preserved.Name)
			duplicateAccount := upgradedAccount
			duplicateAccount.ID = 0
			require.Error(t, db.Create(&duplicateAccount).Error, "升级后必须保留用户和账号标识的唯一约束")
			duplicateJob := preserved
			duplicateJob.ID = 0
			require.Error(t, db.Create(&duplicateJob).Error, "升级后必须保留账号和平台职位的唯一约束")
			duplicateMap := upgradedMap
			duplicateMap.ID = 0
			require.Error(t, db.Create(&duplicateMap).Error, "升级后必须保留飞书职位映射键的唯一约束")
			t.Run("lease_expiry_preserves_inflight_work", func(t *testing.T) {
				key := model.BelloBuddyIdentityHash("F1_TEST_lease")
				now := time.Now().Unix()
				old, claimed, err := model.ClaimBelloBuddyResumeLease(db, key, "old-owner", now)
				require.NoError(t, err)
				require.True(t, claimed)
				require.NoError(t, db.Model(&model.BelloBuddyResumeLease{}).Where("id = ?", key).Update("busy_archive_id", 123).Error)
				engine := &BelloBuddyResumeEngine{DB: db}
				oldCtx := context.WithValue(context.Background(), resumeLeaseContextKey{}, resumeLeaseIdentity{Key: key, Owner: old.Owner})
				require.NoError(t, engine.guardLease(oldCtx, 123))
				require.NoError(t, db.Model(&model.BelloBuddyResumeLease{}).Where("id = ?", key).Update("expires_at", now-1).Error)
				current, claimed, err := model.ClaimBelloBuddyResumeLease(db, key, "new-owner", now)
				require.NoError(t, err)
				require.True(t, claimed)
				assert.Equal(t, 123, current.BusyArchiveID)
				assert.Error(t, engine.guardLease(oldCtx, 123))
				assert.Error(t, model.ReleaseBelloBuddyResumeLease(db, old, false))
				require.NoError(t, model.ReleaseBelloBuddyResumeLease(db, current, true))
			})

			for _, scenario := range []string{"normal", "job_response_lost", "talent_response_lost", "attachment_response_lost", "media_only", "time_response_lost", "hash_mismatch", "hr_missing", "hr_select"} {
				t.Run(scenario, func(t *testing.T) {
					for _, table := range model.BelloBuddyResumeModels() {
						require.NoError(t, db.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(table).Error)
					}
					config := ResumeArchiveConfig{DataDir: t.TempDir(), MaxStorageBytes: 2 << 30, Target: FeishuArchiveTarget{Version: "f1-test-v1", Base: "base", JobTable: "tblJobs", TalentTable: "tblTalent", Fields: map[string]string{}}}
					for _, key := range []string{"resume", "job_link", "name", "owner", "account", "account_id", "platform", "candidate_id", "archive_key", "downloaded_at", "archived_at", "job_name", "hr"} {
						config.Target.Fields[key] = "fld_" + key
					}
					for _, directory := range []string{"files", "inputs", "receipts", "downloads", "cli-home"} {
						require.NoError(t, os.Mkdir(filepath.Join(config.DataDir, directory), 0700))
					}
					backend := &resumeFakeFeishu{config: config, records: map[string]*FeishuArchiveRecord{}, hashes: map[string]string{}, fault: scenario, hrType: "text"}
					if scenario == "hr_missing" {
						backend.hrType = "user"
					}
					if scenario == "hr_select" {
						backend.hrType = "select"
					}
					engine := &BelloBuddyResumeEngine{DB: db, Config: config, Backend: backend}
					input := BelloBuddyResumeInput{ClientUploadID: "upload-A", CandidateID: "candidate-A", CandidateName: "F1_TEST候选人", DownloadedAt: time.Now().UnixMilli()}
					pdf := resumeFixturePDF("v1")
					task, err := engine.Accept(context.Background(), 1, "account-A", "job-A", "same-name.pdf", input, bytes.NewReader(pdf))
					require.NoError(t, err)
					assert.Equal(t, "queued", task.State)
					if scenario == "normal" {
						require.NoError(t, SaveBelloBuddyResumePolicy(db, 1, false))
						reader := bytes.NewReader(pdf)
						_, err := engine.Accept(context.Background(), 1, "account-A", "job-A", "resume.pdf", input, reader)
						require.ErrorIs(t, err, ErrBelloBuddyResumeUploadDisabled)
						assert.Equal(t, len(pdf), reader.Len(), "关闭时不读取 PDF")
						require.NoError(t, engine.RunOnce(context.Background()))
						assert.Zero(t, backend.uploads)
						assert.Zero(t, backend.talentWrites)
						require.NoError(t, db.First(task, task.ID).Error)
						assert.Equal(t, "queued", task.State)
						require.NoError(t, SaveBelloBuddyResumePolicy(db, 1, true))
						duplicate := *task
						duplicate.ID = 0
						duplicate.ArchiveID = "F1_TEST_CONSTRAINT"
						require.Error(t, db.Create(&duplicate).Error)
						files := filepath.Join(config.DataDir, "files")
						if runtime.GOOS == "windows" {
							require.NoError(t, exec.Command("icacls.exe", files, "/deny", "*S-1-1-0:(WD,AD)").Run())
						} else {
							require.NoError(t, os.Chmod(files, 0500))
						}
						denied := input
						denied.ClientUploadID = "F1_TEST_DISK_PERMISSION"
						_, permissionErr := engine.Accept(context.Background(), 1, "account-A", "job-A", "same.pdf", denied, bytes.NewReader(pdf))
						if runtime.GOOS == "windows" {
							require.NoError(t, exec.Command("icacls.exe", files, "/remove:d", "*S-1-1-0").Run())
						} else {
							require.NoError(t, os.Chmod(files, 0700))
						}
						require.Error(t, permissionErr)
						assert.Equal(t, "ARCHIVE_DISK_ERROR", resumeFailureCode(permissionErr))
						filler := filepath.Join(files, "F1_TEST_CAPACITY.bin")
						f, err := os.OpenFile(filler, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
						require.NoError(t, err)
						require.NoError(t, f.Truncate(BelloBuddyResumeMaxBytes))
						require.NoError(t, f.Close())
						engine.Config.MaxStorageBytes = BelloBuddyResumeMaxBytes
						denied.ClientUploadID = "F1_TEST_CAPACITY"
						_, capacityErr := engine.Accept(context.Background(), 1, "account-A", "job-A", "same.pdf", denied, bytes.NewReader(pdf))
						require.Error(t, capacityErr)
						assert.Equal(t, "ARCHIVE_CAPACITY_FULL", resumeFailureCode(capacityErr))
						assert.FileExists(t, filepath.Join(files, task.StorageName))
						require.NoError(t, os.Remove(filler))
						engine.Config.MaxStorageBytes = config.MaxStorageBytes
					}

					received, err := engine.GetByUpload(1, "account-A", "job-A", input.ClientUploadID)
					require.NoError(t, err)
					assert.Equal(t, task.ArchiveID, received.ArchiveID)
					_, err = engine.Get(2, task.ArchiveID)
					assert.Error(t, err)
					_, err = engine.GetByUpload(1, "account-B", "job-A", input.ClientUploadID)
					assert.Error(t, err)
					_, err = engine.Accept(context.Background(), 1, "account-A", "job-A", "same-name.pdf", input, bytes.NewReader(resumeFixturePDF("changed")))
					assert.Error(t, err)
					var wg sync.WaitGroup
					results := make(chan error, 4)
					for i := range 4 {
						wg.Add(1)
						go func() {
							defer wg.Done()
							duplicate := input
							duplicate.ClientUploadID = fmt.Sprintf("concurrent-%d", i)
							returned, err := engine.Accept(context.Background(), 1, "account-A", "job-A", "renamed.pdf", duplicate, bytes.NewReader(pdf))
							if err == nil && returned.ArchiveID != task.ArchiveID {
								err = fmt.Errorf("dedup failed")
							}
							results <- err
						}()
					}
					wg.Wait()
					close(results)
					for err := range results {
						require.NoError(t, err)
					}
					runErr := engine.RunOnce(context.Background())
					task, err = engine.Get(1, task.ArchiveID)
					require.NoError(t, err)
					hrBlocked := strings.HasPrefix(scenario, "hr_")
					blocked := scenario == "job_response_lost" || scenario == "media_only" || scenario == "hash_mismatch" || hrBlocked
					if blocked {
						require.Error(t, runErr)
						assert.Equal(t, "blocked", task.State)
						assert.FileExists(t, filepath.Join(config.DataDir, "files", task.StorageName))
						if hrBlocked {
							assert.Equal(t, "HR_FIELD_NOT_TEXT", task.ErrorCode)
							assert.Zero(t, backend.jobWrites+backend.talentWrites+backend.uploads)
						}
						before := backend.jobWrites + backend.talentWrites + backend.uploads
						_, err = engine.Reconcile(1, task.ArchiveID)
						require.NoError(t, err)
						secondErr := engine.RunOnce(context.Background())
						require.Error(t, secondErr)
						assert.Equal(t, before, backend.jobWrites+backend.talentWrites+backend.uploads)
						if hrBlocked {
							backend.hrType = "text"
							backend.fault = "normal"
							_, err = engine.Reconcile(1, task.ArchiveID)
							require.NoError(t, err)
							require.NoError(t, engine.RunOnce(context.Background()))
						}
					} else {
						require.NoError(t, runErr)
						assert.Equal(t, "archived", task.State)
						assert.Equal(t, 1, backend.jobWrites)
						assert.Equal(t, 1, backend.talentWrites)
						assert.Equal(t, 1, backend.uploads)
						// 重新实例化及重复迁移保持接收、任务、映射、附件回执。
						require.NoError(t, db.AutoMigrate(model.BelloBuddyResumeModels()...))
						reopened := &BelloBuddyResumeEngine{DB: db, Config: config, Backend: backend}
						require.NoError(t, reopened.RunOnce(context.Background()))
						assert.Equal(t, 1, backend.uploads)
						assert.NoError(t, reopened.CleanupVerifiedFiles(task.VerifiedAt+7*86400-1))
						assert.FileExists(t, filepath.Join(config.DataDir, "files", task.StorageName))
						assert.NoError(t, reopened.CleanupVerifiedFiles(task.VerifiedAt+7*86400+1))
						assert.NoFileExists(t, filepath.Join(config.DataDir, "files", task.StorageName))
						_, err = reopened.GetByUpload(1, "account-A", "job-A", input.ClientUploadID)
						assert.NoError(t, err)
					}
					if scenario == "normal" {
						// 不同用户／账号／职位同候选人同文件仍为独立记录。
						for i, scope := range []struct {
							User         int
							Account, Job string
						}{{1, "account-B", "job-A"}, {1, "account-A", "job-B"}, {2, "account-A", "job-A"}} {
							isolated := input
							isolated.ClientUploadID = fmt.Sprintf("isolated-%d", i)
							_, err = engine.Accept(context.Background(), scope.User, scope.Account, scope.Job, "same-name.pdf", isolated, bytes.NewReader(pdf))
							require.NoError(t, err)
							require.NoError(t, engine.RunOnce(context.Background()))
						}
						assert.Equal(t, 4, backend.talentWrites)
						assert.Equal(t, 3, backend.jobWrites, "同一 DPin 用户的同一岗位跨来源复用")
						var scope model.BelloBuddyResumeScope
						require.NoError(t, db.First(&scope, task.ScopeID).Error)
						record := backend.records[scope.RecordID]
						record.Fields["manual_review"] = "保留人工评审"
						record.Fields[config.Target.Fields["resume"]] = append(record.Fields[config.Target.Fields["resume"]].([]any), map[string]any{"file_token": "manual-token", "name": "manual.pdf"})
						newInput := input
						newInput.ClientUploadID = "new-version"
						newest, err := engine.Accept(context.Background(), 1, "account-A", "job-A", "same-name.pdf", newInput, bytes.NewReader(resumeFixturePDF("v2")))
						require.NoError(t, err)
						backend.fault = "remove_response_lost"
						require.NoError(t, engine.RunOnce(context.Background()))
						newest, err = engine.Get(1, newest.ArchiveID)
						require.NoError(t, err)
						assert.Equal(t, "archived", newest.State)
						assert.Equal(t, "保留人工评审", record.Fields["manual_review"])
						attachments, err := resumeAttachmentList(record, config.Target.Fields["resume"])
						require.NoError(t, err)
						assert.Len(t, attachments, 2)
						assert.Equal(t, 1, backend.removes)
						var old model.BelloBuddyResumeArchive
						require.NoError(t, db.First(&old, task.ID).Error)
						assert.Equal(t, "superseded", old.State)
						duplicate := input
						duplicate.ClientUploadID = "old-content-again"
						returned, err := engine.Accept(context.Background(), 1, "account-A", "job-A", "different-name.pdf", duplicate, bytes.NewReader(pdf))
						require.NoError(t, err)
						assert.Equal(t, task.ArchiveID, returned.ArchiveID)
						assert.Equal(t, "superseded", returned.State)
					}
					invalid := input
					invalid.ClientUploadID = "bad-pdf"
					_, err = engine.Accept(context.Background(), 1, "account-A", "job-A", "fake.pdf", invalid, strings.NewReader("not PDF"))
					assert.Error(t, err)
					_, err = engine.Accept(context.Background(), 2, "account-B", "job-A", "valid.pdf", invalid, bytes.NewReader(pdf))
					assert.Error(t, err)
				})
			}
			t.Run("talent_confirmation", func(t *testing.T) { verifyTalentConfirmation(t, db) })
			t.Run("job_catalog_contracts", func(t *testing.T) { verifyJobCatalogContracts(t, db) })
			t.Run("stable_job_identity", func(t *testing.T) { verifyStableJobIdentity(t, db) })
			t.Run("user_job_identity", func(t *testing.T) { verifyUserJobIdentity(t, db) })
			t.Run("deleted_job_recovery", func(t *testing.T) { verifyDeletedJobRecovery(t, db) })
			t.Run("stable_talent_identity", func(t *testing.T) { verifyStableTalentIdentity(t, db) })
		})
	}
}

func TestResumeTalentConfirmationCanBeCanceledWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		require.NoError(t, err)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		defer sqlDB.Close()
		sqlDB.SetMaxOpenConns(1)
		require.NoError(t, db.AutoMigrate(&model.Option{}, &model.BelloBuddyResumeScope{}, &model.BelloBuddyResumeLease{}))
		scope := model.BelloBuddyResumeScope{ID: 1, ScopeKey: "confirmation-scope", UserID: 1, AccountID: 1, JobID: 1, CandidateID: "candidate", JobMapID: 1, Target: "{}"}
		require.NoError(t, db.Create(&scope).Error)
		require.NoError(t, SaveBelloBuddyResumePolicy(db, 1, true))
		lease := model.BelloBuddyResumeLease{ID: "confirmation-lease", Owner: "confirmation-worker", ExpiresAt: time.Now().Add(time.Minute).Unix(), BusyArchiveID: 1}
		require.NoError(t, db.Create(&lease).Error)
		config := ResumeArchiveConfig{Target: FeishuArchiveTarget{TalentTable: "talents", Fields: map[string]string{"owner": "owner", "account_id": "account_id", "archive_key": "archive_key"}}}
		backend := &resumeFakeFeishu{config: config, records: map[string]*FeishuArchiveRecord{"rec-confirm": {ID: "rec-confirm", Fields: map[string]any{"account_id": "account", "archive_key": "key"}}}}
		engine := &BelloBuddyResumeEngine{DB: db, Config: config, Backend: backend}
		identity := &resumeTalentIdentity{fields: map[string]any{"owner": "owner"}, keys: map[string]bool{"key": true}, accounts: map[string]bool{"account": true}}
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), resumeLeaseContextKey{}, resumeLeaseIdentity{Key: lease.ID, Owner: lease.Owner}))
		defer cancel()
		started, done := make(chan struct{}), make(chan error, 1)
		reads := 0
		backend.talentRead = func(_ context.Context, _ string, record *FeishuArchiveRecord) (*FeishuArchiveRecord, error) {
			reads++
			if reads == 1 {
				close(started)
			}
			return record, nil
		}
		go func() {
			_, err := engine.confirmTalentRecord(ctx, &model.BelloBuddyResumeArchive{ID: 1, ScopeID: scope.ID, ArchiveID: "confirmation-test"}, identity, "rec-confirm")
			done <- err
		}()
		<-started
		// The first read is finished and the confirmation is now blocked on its retry timer.
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		require.Equal(t, 1, reads, "cancellation during the wait must not issue another read")
		synctest.Wait()
	})
}

func TestResumeTalentEvidenceDiagnosticsDoNotIncludeCandidateValues(t *testing.T) {
	target := FeishuArchiveTarget{Fields: map[string]string{}}
	for _, name := range []string{"owner", "platform", "candidate_id", "job_link", "archive_key", "account_id"} {
		target.Fields[name] = "fld_" + name
	}
	identity := &resumeTalentIdentity{fields: map[string]any{"fld_owner": "private-owner", "fld_platform": "boss", "fld_candidate_id": "private-candidate", "fld_job_link": []map[string]any{{"id": "private-job"}}}, keys: map[string]bool{"private-key": true}, accounts: map[string]bool{"private-account": true}}
	record := &FeishuArchiveRecord{ID: "rec-test", Fields: map[string]any{"fld_owner": nil, "fld_platform": 42, "fld_candidate_id": "other-private-candidate", "fld_job_link": []any{map[string]any{"id": "other-private-job"}}, "fld_account_id": 42}}
	differences := identity.differences(record, target)
	require.ElementsMatch(t, []resumeTalentEvidenceDifference{{"owner", "missing"}, {"platform", "type_mismatch"}, {"candidate_id", "value_mismatch"}, {"job_link", "value_mismatch"}, {"archive_key", "missing"}, {"account_id", "type_mismatch"}}, differences)
	encoded, err := common.Marshal(differences)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "private-")
	require.False(t, identity.matches(record, target))
}

func verifyTalentConfirmation(t *testing.T, db *gorm.DB) {
	for _, scenario := range []struct {
		name           string
		invisibleReads int
		failure        string
	}{
		{"first_reread_recovers", 1, ""},
		{"third_reread_recovers", 3, ""},
		{"four_failed_reads_remain_blocked", 4, "TALENT_RECORD_EVIDENCE_CONFLICT"},
		{"wrong_identity_is_never_uploaded", 4, "TALENT_RECORD_EVIDENCE_CONFLICT"},
		{"missing_record_keeps_original_code", 4, "FEISHU_RECORD_MISSING"},
		{"permission_failure_is_not_retried", 1, "FEISHU_PERMISSION_DENIED"},
		{"network_failure_keeps_original_code", 1, "CLI_TIMEOUT"},
		{"cancellation_stops_before_reread", 1, ""},
		{"upload_disabled_stops_before_reread", 1, ""},
		{"lost_lease_stops_before_reread", 1, ""},
		{"confirmed_receipt_recovers_without_search_or_creation", 1, "CLI_TIMEOUT"},
		{"confirmed_receipt_for_other_task_is_rejected", 1, "CLI_TIMEOUT"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			engine, backend := jobCatalogTestEngine(t, db)
			require.NoError(t, SaveBelloBuddyResumePolicy(db, 1, true))
			t.Cleanup(func() { require.NoError(t, SaveBelloBuddyResumePolicy(db, 1, true)) })
			task, err := engine.Accept(context.Background(), 1, "account-A", "job-A", "resume.pdf", BelloBuddyResumeInput{ClientUploadID: "confirm-upload", CandidateID: "confirm-candidate", CandidateName: "合成应聘者", DownloadedAt: time.Now().UnixMilli()}, bytes.NewReader(resumeFixturePDF("confirmation")))
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reads := 0
			backend.talentRead = func(_ context.Context, _ string, record *FeishuArchiveRecord) (*FeishuArchiveRecord, error) {
				reads++
				switch scenario.name {
				case "permission_failure_is_not_retried", "network_failure_keeps_original_code", "confirmed_receipt_recovers_without_search_or_creation", "confirmed_receipt_for_other_task_is_rejected":
					return nil, resumeUnknown(scenario.failure)
				case "missing_record_keeps_original_code":
					return nil, resumeUnknown("FEISHU_RECORD_MISSING")
				case "cancellation_stops_before_reread":
					cancel()
				case "upload_disabled_stops_before_reread":
					require.NoError(t, SaveBelloBuddyResumePolicy(db, 1, false))
				case "lost_lease_stops_before_reread":
					require.NoError(t, db.Model(&model.BelloBuddyResumeLease{}).Where("busy_archive_id = ?", task.ID).Update("owner", "another-worker").Error)
				}
				if reads > scenario.invisibleReads {
					return record, nil
				}
				fields := make(map[string]any, len(record.Fields))
				for key, value := range record.Fields {
					fields[key] = value
				}
				fields[engine.Config.Target.Fields["owner"]] = nil
				if scenario.name == "wrong_identity_is_never_uploaded" {
					fields[engine.Config.Target.Fields["owner"]] = "another-owner"
				}
				return &FeishuArchiveRecord{ID: record.ID, Fields: fields}, nil
			}
			err = engine.RunOnce(ctx)
			require.NoError(t, db.First(task, task.ID).Error)
			require.Equal(t, 1, backend.talentWrites, "a successful create must never be repeated during confirmation")
			if scenario.name == "first_reread_recovers" || scenario.name == "third_reread_recovers" {
				require.NoError(t, err)
				require.Equal(t, "archived", task.State)
				require.Equal(t, 1, backend.uploads)
				return
			}
			require.Zero(t, backend.uploads)
			switch scenario.name {
			case "cancellation_stops_before_reread":
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, 1, reads)
			case "upload_disabled_stops_before_reread":
				require.NoError(t, err)
				require.Equal(t, "queued", task.State)
				require.Equal(t, 1, reads)
			case "lost_lease_stops_before_reread":
				require.Error(t, err)
				require.Equal(t, "processing", task.State)
				require.Equal(t, 1, reads)
			default:
				require.Error(t, err)
				require.Equal(t, "blocked", task.State)
				require.Equal(t, scenario.failure, task.ErrorCode)
				expectedReads := 1
				if scenario.invisibleReads == 4 {
					expectedReads = 4
				}
				require.Equal(t, expectedReads, reads)
			}
			if scenario.name == "confirmed_receipt_recovers_without_search_or_creation" || scenario.name == "confirmed_receipt_for_other_task_is_rejected" {
				backend.talentRead = nil
				backend.fault = "talent_search_unavailable"
				if scenario.name == "confirmed_receipt_for_other_task_is_rejected" {
					require.NoError(t, db.Model(&model.BelloBuddyResumeAttempt{}).Where("id = ?", task.AttemptID).Update("archive_id", task.ID+1).Error)
				}
				_, err = engine.Reconcile(1, task.ArchiveID)
				require.NoError(t, err)
				err = engine.RunOnce(context.Background())
				require.NoError(t, db.First(task, task.ID).Error)
				if scenario.name == "confirmed_receipt_for_other_task_is_rejected" {
					require.Error(t, err)
					require.Equal(t, "ARCHIVE_RECEIPT_INVALID", task.ErrorCode)
					require.Equal(t, 1, backend.talentWrites)
					require.Zero(t, backend.uploads)
					return
				}
				require.NoError(t, err)
				require.Equal(t, "archived", task.State)
				require.Equal(t, 1, backend.talentWrites)
				require.Equal(t, 1, backend.uploads)
			}
		})
	}
}

func verifyStableTalentIdentity(t *testing.T, db *gorm.DB) {
	engine, backend := jobCatalogTestEngine(t, db)
	ctx := context.Background()
	online := true
	observed := time.Now().UnixMilli() - 10000
	register := func(slot, boss string) {
		t.Helper()
		observed++
		_, err := engine.AcceptJobCatalog(1, slot, BelloBuddyCatalogInput{ClientSyncID: slot, PlatformAccountID: boss, ObservedAt: observed, Trigger: "login", DisplayName: "招聘账号", Jobs: []BelloBuddyCatalogJob{{JobID: "talent-job", Name: "客服", Online: &online}}})
		require.NoError(t, err)
		require.NoError(t, engine.RunOnce(ctx))
	}
	upload := func(slot, id, candidate, version string) *model.BelloBuddyResumeArchive {
		t.Helper()
		task, err := engine.Accept(ctx, 1, slot, "talent-job", "renamed.pdf", BelloBuddyResumeInput{ClientUploadID: id, CandidateID: candidate, CandidateName: "同名候选人", DownloadedAt: time.Now().UnixMilli()}, bytes.NewReader(resumeFixturePDF(version)))
		require.NoError(t, err)
		require.NoError(t, engine.RunOnce(ctx))
		task, err = engine.Get(1, task.ArchiveID)
		require.NoError(t, err)
		require.Equal(t, "archived", task.State)
		return task
	}
	register("talent-old-slot", "talent-boss")
	first := upload("talent-old-slot", "talent-first", "talent-A", "v1")
	var original model.BelloBuddyResumeScope
	require.NoError(t, db.First(&original, first.ScopeID).Error)
	backend.records[original.RecordID].Fields["manual_review"] = "保留人工备注"

	register("talent-new-slot", "talent-boss")
	second := upload("talent-new-slot", "talent-retry", "talent-A", "v1")
	var alias model.BelloBuddyResumeScope
	require.NoError(t, db.First(&alias, second.ScopeID).Error)
	assert.NotEqual(t, original.ID, alias.ID, "接收回执保留各自客户端归属")
	assert.Equal(t, original.RecordID, alias.RecordID, "同一平台账号、岗位、候选人复用人才行")
	assert.Equal(t, 1, backend.talentWrites)
	assert.Equal(t, 1, backend.uploads, "文件名及本地槽位变化不能重复上传相同内容")
	assert.Equal(t, original.ScopeKey, backend.records[original.RecordID].Fields[engine.Config.Target.Fields["archive_key"]])

	newest := upload("talent-new-slot", "talent-update", "talent-A", "v2")
	assert.Equal(t, 2, backend.uploads)
	attachments, err := resumeAttachmentList(backend.records[original.RecordID], engine.Config.Target.Fields["resume"])
	require.NoError(t, err)
	require.Len(t, attachments, 1, "更新简历清理同一人才行里已登记的旧版附件")
	assert.Equal(t, newest.FileToken, attachments[0].Token)
	assert.Equal(t, "保留人工备注", backend.records[original.RecordID].Fields["manual_review"])

	register("talent-third-slot", "talent-boss")
	upload("talent-third-slot", "talent-third", "talent-A", "v2")
	assert.Equal(t, 1, backend.talentWrites)
	assert.Equal(t, 2, backend.uploads)

	upload("talent-third-slot", "talent-other-candidate", "talent-B", "v2")
	assert.Equal(t, 2, backend.talentWrites, "同名或相同文件不能合并不同候选人")
	register("talent-other-account", "other-talent-boss")
	upload("talent-other-account", "talent-other-account", "talent-A", "v2")
	assert.Equal(t, 3, backend.talentWrites, "不同真实招聘账号保持独立归属")

	var account model.BelloBuddyAccount
	var job model.BelloBuddyJob
	require.NoError(t, db.Where("user_id = ? AND account_hash = ?", 1, model.BelloBuddyIdentityHash("talent-third-slot")).First(&account).Error)
	require.NoError(t, db.Where("account_id = ? AND job_hash = ?", account.ID, model.BelloBuddyIdentityHash("talent-job")).First(&job).Error)
	fields := map[string]string{}
	for _, key := range []string{"status", "speed", "accuracy", "duration", "finished_at", "count", "attempt_id", "article", "verification", "errors", "typed", "correct"} {
		fields[key] = "fld_typing_" + key
	}
	typing := &BelloBuddyTypingEngine{Resume: engine, Config: BelloBuddyTypingConfig{Fields: fields, ArticleName: "客服测评"}}
	recordID, err := typing.syncState(ctx, &BelloBuddyTypingState{ScopeKey: typingScopeKey(engine.Config.Target, 1, account.ID, job.ID, "talent-A"), UserID: 1, AccountID: account.ID, JobID: job.ID, CandidateID: "talent-A", Attempts: []BelloBuddyTypingAttempt{{ID: "talent-typing", FinishedAt: time.Now().UnixMilli()}}})
	require.NoError(t, err)
	assert.Equal(t, original.RecordID, recordID, "测评与简历归档使用同一人才身份")
	assert.Equal(t, 3, backend.talentWrites)

	for _, slot := range []string{"talent-old-slot", "talent-new-slot"} {
		var typingAccount model.BelloBuddyAccount
		var typingJob model.BelloBuddyJob
		require.NoError(t, db.Where("user_id = ? AND account_hash = ?", 1, model.BelloBuddyIdentityHash(slot)).First(&typingAccount).Error)
		require.NoError(t, db.Where("account_id = ? AND job_hash = ?", typingAccount.ID, model.BelloBuddyIdentityHash("talent-job")).First(&typingJob).Error)
		_, err := typing.syncState(ctx, &BelloBuddyTypingState{ScopeKey: typingScopeKey(engine.Config.Target, 1, typingAccount.ID, typingJob.ID, "typing-before-resume"), UserID: 1, AccountID: typingAccount.ID, JobID: typingJob.ID, CandidateID: "typing-before-resume", Attempts: []BelloBuddyTypingAttempt{{ID: "typing-first", FinishedAt: time.Now().UnixMilli()}}})
		require.NoError(t, err)
	}
	assert.Equal(t, 4, backend.talentWrites, "还没有简历归档的测评记录也须跨槽位复用")

	// 旧版留下的重复行保留人工内容；新的来源不能再新建第三行。
	legacyData, err := common.Marshal(backend.records[original.RecordID].Fields)
	require.NoError(t, err)
	legacyFields := map[string]any{}
	require.NoError(t, common.Unmarshal(legacyData, &legacyFields))
	legacyFields[engine.Config.Target.Fields["archive_key"]] = alias.ScopeKey
	legacyFields[engine.Config.Target.Fields["account_id"]] = "talent-new-slot"
	legacyFields["manual_review"] = "重复行上的人工备注"
	backend.records["rec_legacy_duplicate"] = &FeishuArchiveRecord{ID: "rec_legacy_duplicate", Fields: legacyFields}
	require.NoError(t, db.Model(&alias).Update("record_id", "rec_legacy_duplicate").Error)
	register("talent-fourth-slot", "talent-boss")
	previousUploads := backend.uploads
	fourth := upload("talent-fourth-slot", "talent-after-duplicates", "talent-A", "v2")
	var fourthScope model.BelloBuddyResumeScope
	require.NoError(t, db.First(&fourthScope, fourth.ScopeID).Error)
	assert.Equal(t, original.RecordID, fourthScope.RecordID)
	assert.Equal(t, 4, backend.talentWrites)
	assert.Equal(t, previousUploads, backend.uploads)
	assert.Equal(t, "重复行上的人工备注", backend.records["rec_legacy_duplicate"].Fields["manual_review"])

	backend.fault = "talent_search_unavailable"
	_, err = engine.Accept(ctx, 1, "talent-third-slot", "talent-job", "resume.pdf", BelloBuddyResumeInput{ClientUploadID: "talent-search-failed", CandidateID: "talent-C", DownloadedAt: time.Now().UnixMilli()}, bytes.NewReader(resumeFixturePDF("v3")))
	require.NoError(t, err)
	require.Error(t, engine.RunOnce(ctx))
	assert.Equal(t, 4, backend.talentWrites, "查询失败不能作为未找到候选人而继续建行")
}

func TestFeishuDateReadbackPreservesTextAndInstant(t *testing.T) {
	data := map[string]any{"record_id_list": []any{"rec_test"}, "field_id_list": []any{"fld_date", "fld_text"}, "field_type_list": []any{"datetime", "text"}, "data": []any{[]any{"2026-10-14T07:32:10.000+08:00", "2026-10-14T07:32:10.000+08:00"}}}
	records, err := decodeFeishuRecords(data)
	require.NoError(t, err)
	assert.Equal(t, "2026-10-14 07:32:10", records[0].Fields["fld_date"])
	assert.Equal(t, "2026-10-14T07:32:10.000+08:00", records[0].Fields["fld_text"])
	data["data"] = []any{[]any{"2026-10-13T23:32:10Z", "unchanged"}}
	records, err = decodeFeishuRecords(data)
	require.NoError(t, err)
	assert.Equal(t, "2026-10-14 07:32:10", records[0].Fields["fld_date"])
	data["data"] = []any{[]any{"invalid", "unchanged"}}
	_, err = decodeFeishuRecords(data)
	require.Error(t, err)
	for _, check := range []struct {
		Data map[string]any
		Code string
	}{
		{map[string]any{"code": float64(403), "type": "network", "message": "private vendor data", "failed": []any{"private path"}}, "FEISHU_DOWNLOAD_FORBIDDEN_403"},
		{map[string]any{"type": "network"}, "FEISHU_NETWORK_ERROR"},
		{map[string]any{}, "CLI_RESULT_UNKNOWN"},
	} {
		failure := feishuDownloadFailure(check.Data)
		assert.Equal(t, check.Code, failure.Code)
		assert.NotContains(t, failure.Error(), "private")
	}
}

// 明确的旧版本结构，验证新增列在已存在映射／租约／尝试上升级，并重复迁移。
type legacyCatalogAccount struct {
	ID          int    `gorm:"primaryKey"`
	UserID      int    `gorm:"not null;uniqueIndex:bello_account_identity,priority:1"`
	AccountHash string `gorm:"type:varchar(64);not null;uniqueIndex:bello_account_identity,priority:2"`
	AccountKey  string `gorm:"type:varchar(128);not null"`
	Platform    string `gorm:"type:varchar(16);not null"`
	DisplayName string `gorm:"type:varchar(128)"`
	Version     int64  `gorm:"not null"`
	CreatedAt   int64
	UpdatedAt   int64
}

func (legacyCatalogAccount) TableName() string { return "bello_buddy_accounts" }

type legacyResumeJobMap struct {
	ID        int    `gorm:"primaryKey"`
	MapKey    string `gorm:"type:varchar(64);not null;uniqueIndex"`
	RecordID  string `gorm:"type:varchar(128)"`
	AttemptID string `gorm:"type:varchar(36)"`
}

func (legacyResumeJobMap) TableName() string { return "bello_buddy_resume_job_maps" }

func jobCatalogTestEngine(t *testing.T, db *gorm.DB) (*BelloBuddyResumeEngine, *resumeFakeFeishu) {
	t.Helper()
	for _, table := range model.BelloBuddyResumeModels() {
		require.NoError(t, db.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(table).Error)
	}
	oldDB := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = oldDB })
	config := ResumeArchiveConfig{DataDir: t.TempDir(), MaxStorageBytes: 2 << 30, Target: FeishuArchiveTarget{Version: "f1-test-v1", Base: "base", JobTable: "tblJobs", TalentTable: "tblTalent", Fields: map[string]string{}}}
	for _, key := range []string{"resume", "job_link", "name", "owner", "account", "account_id", "platform", "candidate_id", "archive_key", "downloaded_at", "archived_at", "job_name", "hr"} {
		config.Target.Fields[key] = "fld_" + key
	}
	config.JobSync.Enabled = true
	config.JobSync.Fields = map[string]string{}
	for _, key := range []string{"account", "account_id", "platform", "job_id", "online", "city", "boss_description"} {
		config.JobSync.Fields[key] = "fld_catalog_" + key
	}
	for _, directory := range []string{"files", "inputs", "receipts", "downloads", "cli-home"} {
		require.NoError(t, os.Mkdir(filepath.Join(config.DataDir, directory), 0700))
	}
	backend := &resumeFakeFeishu{config: config, records: map[string]*FeishuArchiveRecord{}, hashes: map[string]string{}, hrType: "text"}
	engine := &BelloBuddyResumeEngine{DB: db, Config: config, Backend: backend}
	return engine, backend
}

func verifyJobCatalogContracts(t *testing.T, db *gorm.DB) {
	engine, backend := jobCatalogTestEngine(t, db)
	config := engine.Config
	online := true
	city := "上海"
	description := "F1_TEST 完整JD\n第二段"
	input := BelloBuddyCatalogInput{ClientSyncID: "catalog-initial", PlatformAccountID: "boss-A", ObservedAt: time.Now().UnixMilli() - 100000, Trigger: "login", DisplayName: "F1_TEST", Jobs: []BelloBuddyCatalogJob{{JobID: "job-A", Name: "F1_TEST 同名岗位", Online: &online, City: &city, Description: &description}}}
	oversized := input
	oversized.Jobs = append([]BelloBuddyCatalogJob{}, input.Jobs...)
	escaped := strings.Repeat("\"", 40<<10)
	oversized.Jobs[0].Description = &escaped
	_, validationErr := engine.AcceptJobCatalog(1, "account-A", oversized)
	require.Error(t, validationErr)
	assert.Equal(t, "INVALID_REQUEST", resumeFailureCode(validationErr))
	receipt, err := engine.AcceptJobCatalog(1, "account-A", input)
	require.NoError(t, err)
	require.Len(t, receipt.Jobs, 1)
	again, err := engine.AcceptJobCatalog(1, "account-A", input)
	require.NoError(t, err)
	assert.Equal(t, receipt.ClientSyncID, again.ClientSyncID)
	conflict := input
	conflict.DisplayName = "different"
	_, err = engine.AcceptJobCatalog(1, "account-A", conflict)
	require.Error(t, err)
	assert.Equal(t, "JOB_SYNC_ID_CONFLICT", resumeFailureCode(err))
	_, err = engine.CatalogReceipt(2, "account-A", input.ClientSyncID)
	assert.ErrorIs(t, err, ErrBelloBuddyNotFound)
	require.NoError(t, engine.RunOnce(context.Background()))
	receipt, err = engine.CatalogReceipt(1, "account-A", input.ClientSyncID)
	require.NoError(t, err)
	assert.Equal(t, "synced", receipt.Jobs[0].State)
	var mapping model.BelloBuddyResumeJobMap
	require.NoError(t, db.First(&mapping, receipt.Jobs[0].JobMapID).Error)
	recordID := mapping.RecordID
	require.NotEmpty(t, recordID)
	record := backend.records[recordID]
	record.Fields["manual_description"] = "HR自编职位描述"
	record.Fields["manual_completion_date"] = "保持"
	record.Fields[config.Target.Fields["job_name"]] = "HR手改系统字段"
	// 用户已确认系统字段以 BOSS 覆盖；下线、重开均保留同一行，不写完成日期。
	for _, state := range []bool{false, true} {
		input.ClientSyncID = fmt.Sprintf("catalog-online-%v", state)
		input.ObservedAt++
		input.Trigger = "refresh"
		input.Jobs[0].Name = "F1_TEST 改名"
		input.Jobs[0].Online = &state
		_, err = engine.AcceptJobCatalog(1, "account-A", input)
		require.NoError(t, err)
		require.NoError(t, engine.RunOnce(context.Background()))
		assert.Equal(t, map[bool]string{true: "在招", false: "已下线"}[state], record.Fields[config.JobSync.Fields["online"]])
		assert.Equal(t, "F1_TEST 改名", record.Fields[config.Target.Fields["job_name"]])
		assert.Equal(t, "HR自编职位描述", record.Fields["manual_description"])
		assert.Equal(t, "保持", record.Fields["manual_completion_date"])
	}
	assert.Equal(t, 1, backend.jobWrites)
	empty := input
	empty.ClientSyncID = "empty-source"
	empty.ObservedAt++
	empty.Jobs = []BelloBuddyCatalogJob{}
	_, err = engine.AcceptJobCatalog(1, "account-A", empty)
	require.NoError(t, err)
	assert.Equal(t, "在招", record.Fields[config.JobSync.Fields["online"]])
	stale := input
	stale.ClientSyncID = "stale-source"
	stale.ObservedAt--
	stale.Jobs = append([]BelloBuddyCatalogJob{}, input.Jobs...)
	stale.Jobs[0].Name = "过时名称"
	_, err = engine.AcceptJobCatalog(1, "account-A", stale)
	require.NoError(t, err)
	require.NoError(t, engine.RunOnce(context.Background()))
	assert.Equal(t, "F1_TEST 改名", record.Fields[config.Target.Fields["job_name"]])
	input.ClientSyncID = "jd-unavailable"
	input.ObservedAt++
	input.Jobs[0].Description = nil
	receipt, err = engine.AcceptJobCatalog(1, "account-A", input)
	require.NoError(t, err)
	require.NoError(t, engine.RunOnce(context.Background()))
	assert.Equal(t, "BOSS_JD_UNAVAILABLE", receipt.Jobs[0].Warning)
	assert.Equal(t, description, record.Fields[config.JobSync.Fields["boss_description"]])
	// 简历归档复用已同步职位行；不因改名另建，也不覆盖其他手工字段。
	task, err := engine.Accept(context.Background(), 1, "account-A", "job-A", "F1_TEST.pdf", BelloBuddyResumeInput{ClientUploadID: "catalog-resume", CandidateID: "F1_TEST", DownloadedAt: time.Now().UnixMilli()}, bytes.NewReader(resumeFixturePDF("catalog")))
	require.NoError(t, err)
	require.NoError(t, engine.RunOnce(context.Background()))
	task, err = engine.Get(1, task.ArchiveID)
	require.NoError(t, err)
	assert.Equal(t, "archived", task.State)
	assert.Equal(t, 1, backend.jobWrites)
	var scope model.BelloBuddyResumeScope
	require.NoError(t, db.First(&scope, task.ScopeID).Error)
	assert.Equal(t, mapping.ID, scope.JobMapID)
	// 相同平台职位跨招聘来源复用，另一 DPin 用户仍独立。
	for i, identity := range []struct {
		user    int
		account string
	}{{1, "account-B"}, {2, "account-A"}} {
		input.PlatformAccountID = map[string]string{"account-A": "boss-A", "account-B": "boss-B"}[identity.account]
		input.ClientSyncID = fmt.Sprintf("isolation-%d", i)
		input.ObservedAt++
		_, err = engine.AcceptJobCatalog(identity.user, identity.account, input)
		require.NoError(t, err)
		require.NoError(t, engine.RunOnce(context.Background()))
	}
	input.PlatformAccountID = "boss-A"
	assert.Equal(t, 2, backend.jobWrites)
	// 更新响应丢失：重建engine先按旧尝试读回，成功后不重复调用更新。
	input.ClientSyncID = "update-lost"
	input.ObservedAt++
	input.Jobs[0].Name = "F1_TEST 最新名称"
	_, err = engine.AcceptJobCatalog(1, "account-A", input)
	require.NoError(t, err)
	backend.fault = "catalog_update_lost"
	require.Error(t, engine.RunOnce(context.Background()))
	count := backend.jobUpdates
	backend.fault = ""
	_, err = engine.ReconcileJobCatalog(1, "account-A", input.ClientSyncID)
	require.NoError(t, err)
	restarted := &BelloBuddyResumeEngine{DB: db, Config: config, Backend: backend}
	require.NoError(t, restarted.RunOnce(context.Background()))
	assert.Equal(t, count, backend.jobUpdates)
	receipt, err = engine.CatalogReceipt(1, "account-A", input.ClientSyncID)
	require.NoError(t, err)
	assert.Equal(t, "synced", receipt.Jobs[0].State)
	// 未知创建没有可信ID时绝不按同名猜测或重建，仍持有base的待核对归属。
	input.ClientSyncID = "create-lost"
	input.ObservedAt++
	input.Jobs[0].JobID = "job-new"
	_, err = engine.AcceptJobCatalog(1, "account-A", input)
	require.NoError(t, err)
	backend.fault = "job_response_lost"
	require.Error(t, engine.RunOnce(context.Background()))
	count = backend.jobWrites
	backend.fault = ""
	_, err = engine.ReconcileJobCatalog(1, "account-A", input.ClientSyncID)
	require.NoError(t, err)
	require.Error(t, restarted.RunOnce(context.Background()))
	assert.Equal(t, count, backend.jobWrites)
	receipt, err = engine.CatalogReceipt(1, "account-A", input.ClientSyncID)
	require.NoError(t, err)
	assert.Equal(t, "JOB_CREATE_RESULT_UNKNOWN", receipt.Jobs[0].ErrorCode)
}

func verifyStableJobIdentity(t *testing.T, db *gorm.DB) {
	engine, backend := jobCatalogTestEngine(t, db)
	config := engine.Config
	online := true
	observed := time.Now().UnixMilli() - 100000
	makeInput := func(id, platformID, jobID, name string) BelloBuddyCatalogInput {
		observed++
		return BelloBuddyCatalogInput{ClientSyncID: id, PlatformAccountID: platformID, ObservedAt: observed, Trigger: "login", DisplayName: "F1_TEST", Jobs: []BelloBuddyCatalogJob{{JobID: jobID, Name: name, Online: &online}}}
	}
	readMap := func(accountKey, clientID string) model.BelloBuddyResumeJobMap {
		t.Helper()
		receipt, err := engine.CatalogReceipt(1, accountKey, clientID)
		require.NoError(t, err)
		require.Len(t, receipt.Jobs, 1)
		var mapping model.BelloBuddyResumeJobMap
		require.NoError(t, db.First(&mapping, receipt.Jobs[0].JobMapID).Error)
		return mapping
	}

	// 先有旧槽位/旧字段，再登记真实账号；旧简历 scope 不迁移。
	legacy := makeInput("identity-legacy", "", "identity-job", "旧岗位名")
	_, err := engine.AcceptJobCatalog(1, "identity-old-slot", legacy)
	require.NoError(t, err)
	require.NoError(t, engine.RunOnce(context.Background()))
	oldMapping := readMap("identity-old-slot", legacy.ClientSyncID)
	archive, err := engine.Accept(context.Background(), 1, "identity-old-slot", "identity-job", "F1_TEST.pdf", BelloBuddyResumeInput{ClientUploadID: "identity-resume", CandidateID: "F1_TEST", DownloadedAt: time.Now().UnixMilli()}, bytes.NewReader(resumeFixturePDF("identity")))
	require.NoError(t, err)
	bound := makeInput("identity-bind", "stable-boss", "identity-job", "旧岗位名")
	_, err = engine.AcceptJobCatalog(1, "identity-old-slot", bound)
	require.NoError(t, err)
	require.NoError(t, engine.RunOnce(context.Background()))
	assert.Equal(t, "dpin:1:boss:stable-boss", backend.records[oldMapping.RecordID].Fields[config.JobSync.Fields["account_id"]])

	alias := makeInput("identity-alias", "stable-boss", "identity-job", "新岗位名")
	_, err = engine.AcceptJobCatalog(1, "identity-new-slot", alias)
	require.NoError(t, err)
	require.NoError(t, engine.RunOnce(context.Background()))
	newMapping := readMap("identity-new-slot", alias.ClientSyncID)
	assert.NotEqual(t, oldMapping.ID, newMapping.ID)
	assert.Equal(t, oldMapping.RecordID, newMapping.RecordID)
	assert.Equal(t, 1, backend.jobWrites)
	require.NoError(t, engine.RunOnce(context.Background()))
	archive, err = engine.Get(1, archive.ArchiveID)
	require.NoError(t, err)
	assert.Equal(t, "archived", archive.State)
	var scope model.BelloBuddyResumeScope
	require.NoError(t, db.First(&scope, archive.ScopeID).Error)
	assert.Equal(t, oldMapping.ID, scope.JobMapID)
	assert.Equal(t, "新岗位名", backend.records[oldMapping.RecordID].Fields[config.Target.Fields["job_name"]])
	assert.Equal(t, 1, backend.jobWrites)

	// 同时排队的新旧来源：新来源先处理，旧任务只在读回成功后复用，回执仍属各自槽位。
	older := makeInput("identity-older", "stable-boss", "identity-job", "过时岗位名")
	newer := makeInput("identity-newer", "stable-boss", "identity-job", "最新岗位名")
	_, err = engine.AcceptJobCatalog(1, "identity-third-slot", older)
	require.NoError(t, err)
	_, err = engine.AcceptJobCatalog(1, "identity-new-slot", newer)
	require.NoError(t, err)
	require.NoError(t, engine.RunOnce(context.Background()))
	require.NoError(t, engine.RunOnce(context.Background()))
	thirdMapping := readMap("identity-third-slot", older.ClientSyncID)
	assert.Equal(t, oldMapping.RecordID, thirdMapping.RecordID)
	assert.Equal(t, "最新岗位名", backend.records[oldMapping.RecordID].Fields[config.Target.Fields["job_name"]])
	assert.Equal(t, 1, backend.jobWrites)

	// 已登记的槽位不可换绑，且不能用本地 acc_* 伪装平台稳定编号。
	for _, badID := range []string{"acc_fake", "bad:id", "bad/id"} {
		bad := makeInput("identity-invalid-"+strings.ReplaceAll(badID, "/", "-"), badID, "identity-job", "岗位")
		_, err = engine.AcceptJobCatalog(1, "identity-invalid-slot", bad)
		require.Error(t, err)
		assert.Equal(t, "INVALID_REQUEST", resumeFailureCode(err))
	}
	conflict := makeInput("identity-conflict", "another-boss", "identity-job", "岗位")
	_, err = engine.AcceptJobCatalog(1, "identity-old-slot", conflict)
	require.Error(t, err)
	assert.Equal(t, "JOB_IDENTITY_CONFLICT", resumeFailureCode(err))

	// 招聘来源不参与岗位去重，DPin 用户仍是隔离边界。
	other := makeInput("identity-other-boss", "another-boss", "identity-job", "同名岗位")
	_, err = engine.AcceptJobCatalog(1, "identity-other-slot", other)
	require.NoError(t, err)
	require.NoError(t, engine.RunOnce(context.Background()))
	assert.Equal(t, oldMapping.RecordID, readMap("identity-other-slot", other.ClientSyncID).RecordID)
	otherUser := makeInput("identity-other-user", "stable-boss", "identity-job", "同名岗位")
	_, err = engine.AcceptJobCatalog(2, "identity-user2-slot", otherUser)
	require.NoError(t, err)
	require.NoError(t, engine.RunOnce(context.Background()))
	assert.Equal(t, 2, backend.jobWrites)

	// 数据库没有映射时，按登录者和岗位编号恢复，历史来源标记不影响去重。
	for _, tc := range []struct{ name, remoteID, stableID, wantCode string }{
		{"remote-stable", "dpin:1:boss:remote-boss", "remote-boss", ""},
		{"remote-legacy", "acc_old_unknown", "remote-boss", ""},
		{"remote-old-client", "dpin:1:boss:remote-boss", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobID, recordID := "job-"+tc.name, "rec-"+tc.name
			backend.records[recordID] = &FeishuArchiveRecord{ID: recordID, Fields: map[string]any{config.Target.Fields["hr"]: "F1_TEST", config.Target.Fields["job_name"]: "岗位", config.JobSync.Fields["platform"]: "BOSS直聘", config.JobSync.Fields["job_id"]: jobID, config.JobSync.Fields["account_id"]: tc.remoteID}}
			input := makeInput(tc.name, tc.stableID, jobID, "岗位")
			before := backend.jobWrites
			_, err := engine.AcceptJobCatalog(1, "slot-"+tc.name, input)
			require.NoError(t, err)
			err = engine.RunOnce(context.Background())
			if tc.wantCode == "" {
				require.NoError(t, err)
				assert.Equal(t, recordID, readMap("slot-"+tc.name, input.ClientSyncID).RecordID)
			} else {
				require.Error(t, err)
				assert.Equal(t, tc.wantCode, resumeFailureCode(err))
				assert.Empty(t, readMap("slot-"+tc.name, input.ClientSyncID).RecordID)
			}
			assert.Equal(t, before, backend.jobWrites)
		})
	}

	// 新来源尚未成功时，旧来源不能冒充已同步；失败查询也不能转换为“没找到”。
	failedNew := makeInput("identity-failed-new", "failure-boss", "failure-job", "新")
	failedOld := makeInput("identity-failed-old", "failure-boss", "failure-job", "旧")
	failedOld.ObservedAt = failedNew.ObservedAt - 1
	_, err = engine.AcceptJobCatalog(1, "failure-old-slot", failedOld)
	require.NoError(t, err)
	_, err = engine.AcceptJobCatalog(1, "failure-new-slot", failedNew)
	require.NoError(t, err)
	backend.fault = "job_search_unavailable"
	require.Error(t, engine.RunOnce(context.Background()))
	backend.fault = ""
	err = engine.RunOnce(context.Background())
	require.Error(t, err)
	assert.Equal(t, "JOB_NEWER_SOURCE_PENDING", resumeFailureCode(err))
	failedReceipt, err := engine.CatalogReceipt(1, "failure-old-slot", failedOld.ClientSyncID)
	require.NoError(t, err)
	assert.Equal(t, "blocked", failedReceipt.Jobs[0].State)
	assert.Empty(t, readMap("failure-old-slot", failedOld.ClientSyncID).RecordID)

	// 飞书已存在两条同身份行时复用一条，保留历史关联，不新增第三条。
	for _, recordID := range []string{"rec-duplicate-1", "rec-duplicate-2"} {
		backend.records[recordID] = &FeishuArchiveRecord{ID: recordID, Fields: map[string]any{config.Target.Fields["hr"]: "F1_TEST", config.Target.Fields["job_name"]: "岗位", config.JobSync.Fields["platform"]: "BOSS直聘", config.JobSync.Fields["job_id"]: "duplicate-job", config.JobSync.Fields["account_id"]: "dpin:1:boss:duplicate-boss"}}
	}
	duplicate := makeInput("duplicate-input", "duplicate-boss", "duplicate-job", "岗位")
	before := backend.jobWrites
	_, err = engine.AcceptJobCatalog(1, "duplicate-new-slot", duplicate)
	require.NoError(t, err)
	err = engine.RunOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "rec-duplicate-1", readMap("duplicate-new-slot", duplicate.ClientSyncID).RecordID)
	assert.Equal(t, before, backend.jobWrites)
	assert.NotNil(t, backend.records["rec-duplicate-1"])
	assert.NotNil(t, backend.records["rec-duplicate-2"])

	// 升级前的重复映射保留旧指向，新来源复用最早已登记的岗位行。
	otherMapping := readMap("identity-other-slot", other.ClientSyncID)
	duplicateData, err := common.Marshal(backend.records[oldMapping.RecordID].Fields)
	require.NoError(t, err)
	duplicateFields := map[string]any{}
	require.NoError(t, common.Unmarshal(duplicateData, &duplicateFields))
	backend.records["rec-known-job-duplicate"] = &FeishuArchiveRecord{ID: "rec-known-job-duplicate", Fields: duplicateFields}
	require.NoError(t, db.Model(&otherMapping).Update("record_id", "rec-known-job-duplicate").Error)
	knownDuplicate := makeInput("known-duplicate-input", "stable-boss", "identity-job", "岗位")
	_, err = engine.AcceptJobCatalog(1, "known-duplicate-new-slot", knownDuplicate)
	require.NoError(t, err)
	err = engine.RunOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, oldMapping.RecordID, readMap("known-duplicate-new-slot", knownDuplicate.ClientSyncID).RecordID)
	assert.Equal(t, before, backend.jobWrites)
	assert.Equal(t, oldMapping.RecordID, readMap("identity-old-slot", legacy.ClientSyncID).RecordID)
	assert.NotEqual(t, oldMapping.RecordID, readMap("identity-other-slot", other.ClientSyncID).RecordID)

	// 创建响应丢失后重建 engine、换槽位，都不能再次创建。
	unknown := makeInput("identity-unknown", "unknown-boss", "unknown-job", "岗位")
	_, err = engine.AcceptJobCatalog(1, "unknown-first-slot", unknown)
	require.NoError(t, err)
	backend.fault = "job_response_lost"
	require.Error(t, engine.RunOnce(context.Background()))
	before = backend.jobWrites
	backend.fault = ""
	unknownAlias := makeInput("identity-unknown-alias", "unknown-boss", "unknown-job", "岗位")
	_, err = engine.AcceptJobCatalog(1, "unknown-second-slot", unknownAlias)
	require.NoError(t, err)
	restarted := &BelloBuddyResumeEngine{DB: db, Config: config, Backend: backend}
	require.NoError(t, restarted.RunOnce(context.Background()))
	assert.Equal(t, before, backend.jobWrites)
	assert.Empty(t, readMap("unknown-second-slot", unknownAlias.ClientSyncID).RecordID)
	unknownReceipt, err := engine.CatalogReceipt(1, "unknown-second-slot", unknownAlias.ClientSyncID)
	require.NoError(t, err)
	assert.Equal(t, "queued", unknownReceipt.Jobs[0].State)
}

func verifyDeletedJobRecovery(t *testing.T, db *gorm.DB) {
	for _, sameSlot := range []bool{false, true} {
		t.Run(fmt.Sprintf("same_slot_%t", sameSlot), func(t *testing.T) {
			engine, backend := jobCatalogTestEngine(t, db)
			ctx := context.Background()
			online := true
			input := BelloBuddyCatalogInput{ClientSyncID: "deleted-initial", PlatformAccountID: "deleted-boss", ObservedAt: time.Now().UnixMilli() - 10000, Trigger: "login", DisplayName: "F1_TEST", Jobs: []BelloBuddyCatalogJob{{JobID: "deleted-A", Name: "运营", Online: &online}, {JobID: "deleted-B", Name: "客服", Online: &online}, {JobID: "deleted-C", Name: "规划师", Online: &online}}}
			initial, err := engine.AcceptJobCatalog(1, "deleted-old-slot", input)
			require.NoError(t, err)
			for range 3 {
				require.NoError(t, engine.RunOnce(ctx))
			}
			initial, err = engine.CatalogReceipt(1, "deleted-old-slot", input.ClientSyncID)
			require.NoError(t, err)
			original := map[string]model.BelloBuddyResumeJobMap{}
			for _, catalog := range initial.Jobs {
				var mapping model.BelloBuddyResumeJobMap
				require.NoError(t, db.First(&mapping, catalog.JobMapID).Error)
				original[catalog.PlatformJobID] = mapping
				if catalog.PlatformJobID == "deleted-C" {
					continue
				}
				delete(backend.records, mapping.RecordID)
				// 旧创建已有可信回执，但读回确认尚未完成；新槽位和原槽位都必须能恢复。
				require.NoError(t, db.Model(&catalog).Updates(map[string]any{"state": "blocked", "error_code": "JOB_UPDATE_RESULT_UNKNOWN_OR_CHANGED", "attempt_id": mapping.AttemptID, "attempt_fields": mapping.ManagedFields}).Error)
				if catalog.PlatformJobID == "deleted-A" {
					require.NoError(t, db.Model(&mapping).Update("record_id", "").Error)
				}
			}
			slot := "deleted-new-slot"
			if sameSlot {
				slot = "deleted-old-slot"
			}
			input.ClientSyncID, input.ObservedAt = "deleted-login", input.ObservedAt+1
			_, err = engine.AcceptJobCatalog(1, slot, input)
			require.NoError(t, err)
			// 读取失败必须保留旧映射；查询失败也不能导致未经核对的创建。
			for _, fault := range []string{"job_get_unavailable", "job_search_unavailable"} {
				backend.fault = fault
				for range 3 {
					_ = engine.RunOnce(ctx)
				}
				assert.Equal(t, 3, backend.jobWrites)
				backend.fault = ""
				_, err = engine.ReconcileJobCatalog(1, slot, input.ClientSyncID)
				require.NoError(t, err)
			}
			for range 3 {
				require.NoError(t, engine.RunOnce(ctx))
			}
			receipt, err := engine.CatalogReceipt(1, slot, input.ClientSyncID)
			require.NoError(t, err)
			require.Len(t, receipt.Jobs, 3)
			for _, catalog := range receipt.Jobs {
				assert.Equal(t, "synced", catalog.State)
				var mapping model.BelloBuddyResumeJobMap
				require.NoError(t, db.First(&mapping, catalog.JobMapID).Error)
				assert.NotEmpty(t, mapping.RecordID)
				if catalog.PlatformJobID == "deleted-C" {
					assert.Equal(t, original[catalog.PlatformJobID].RecordID, mapping.RecordID)
				}
			}
			assert.Equal(t, 5, backend.jobWrites, "只补建两个被删除的岗位")
			assert.Len(t, backend.records, 3)
			// 已删除回执保留审计事实；旧映射行保留，账号/简历关联键不迁移。
			for jobID, before := range original {
				var mapping model.BelloBuddyResumeJobMap
				require.NoError(t, db.First(&mapping, before.ID).Error)
				assert.Equal(t, before.MapKey, mapping.MapKey)
				if jobID != "deleted-C" {
					var attempt model.BelloBuddyResumeAttempt
					require.NoError(t, db.First(&attempt, "id = ?", before.AttemptID).Error)
					assert.Equal(t, "record_deleted", attempt.State)
					assert.NotEmpty(t, attempt.Receipt)
				}
			}
			input.ClientSyncID, input.ObservedAt = "deleted-repeat-login", input.ObservedAt+1
			_, err = engine.AcceptJobCatalog(1, "deleted-third-slot", input)
			require.NoError(t, err)
			for range 3 {
				require.NoError(t, engine.RunOnce(ctx))
			}
			assert.Equal(t, 5, backend.jobWrites, "反复登录仍只有三个岗位")
		})
	}
}

func verifyUserJobIdentity(t *testing.T, db *gorm.DB) {
	engine, backend := jobCatalogTestEngine(t, db)
	ctx := context.Background()
	online := true
	observed := time.Now().UnixMilli() - 10000
	syncJob := func(userID int, slot, boss, id, jobID string) model.BelloBuddyResumeJobMap {
		t.Helper()
		observed++
		input := BelloBuddyCatalogInput{ClientSyncID: id, PlatformAccountID: boss, ObservedAt: observed, Trigger: "login", DisplayName: "招聘来源", Jobs: []BelloBuddyCatalogJob{{JobID: jobID, Name: "同名岗位", Online: &online}}}
		_, err := engine.AcceptJobCatalog(userID, slot, input)
		require.NoError(t, err)
		require.NoError(t, engine.RunOnce(ctx))
		receipt, err := engine.CatalogReceipt(userID, slot, id)
		require.NoError(t, err)
		require.Len(t, receipt.Jobs, 1)
		var mapping model.BelloBuddyResumeJobMap
		require.NoError(t, db.First(&mapping, receipt.Jobs[0].JobMapID).Error)
		return mapping
	}
	original := syncJob(1, "user-job-slot-A", "user-boss-A", "user-job-first", "user-job-A")
	backend.records[original.RecordID].Fields["manual_notes"] = "保留人工岗位说明"
	updates := backend.jobUpdates
	alias := syncJob(1, "user-job-slot-B", "user-boss-A", "user-job-login-again", "user-job-A")
	assert.Equal(t, original.RecordID, alias.RecordID, "换电脑或槽位复用原岗位")
	assert.Equal(t, updates, backend.jobUpdates, "资料不变时不重复写入飞书")
	otherSource := syncJob(1, "user-job-slot-C", "user-boss-B", "user-job-other-source", "user-job-A")
	assert.Equal(t, original.RecordID, otherSource.RecordID, "招聘来源账号不参与岗位去重")
	assert.Equal(t, 1, backend.jobWrites)
	assert.Equal(t, "保留人工岗位说明", backend.records[original.RecordID].Fields["manual_notes"])

	legacy := syncJob(1, "user-job-legacy-A", "", "user-job-legacy-first", "user-job-A")
	updates = backend.jobUpdates
	legacyAgain := syncJob(1, "user-job-legacy-B", "", "user-job-legacy-again", "user-job-A")
	assert.Equal(t, original.RecordID, legacy.RecordID)
	assert.Equal(t, original.RecordID, legacyAgain.RecordID)
	assert.Equal(t, updates, backend.jobUpdates, "旧客户端的本地槽位也不应造成重复更新")
	assert.Equal(t, 1, backend.jobWrites)
	otherUser := syncJob(2, "user-job-other-user", "user-boss-A", "user-job-user2", "user-job-A")
	assert.NotEqual(t, original.RecordID, otherUser.RecordID, "不同 DPin 用户保持隔离")
	otherJob := syncJob(1, "user-job-slot-A", "user-boss-A", "user-job-different-id", "user-job-B")
	assert.NotEqual(t, original.RecordID, otherJob.RecordID, "同名而平台编号不同的岗位不能合并")
	assert.Equal(t, 3, backend.jobWrites)

	config := engine.Config
	backend.records["rec-user-job-legacy"] = &FeishuArchiveRecord{ID: "rec-user-job-legacy", Fields: map[string]any{config.Target.Fields["hr"]: "F1_TEST", config.Target.Fields["job_name"]: "同名岗位", config.JobSync.Fields["platform"]: "BOSS直聘", config.JobSync.Fields["job_id"]: "user-job-legacy", config.JobSync.Fields["account_id"]: "acc_retired_computer", "manual_notes": "历史关联保留"}}
	recovered := syncJob(1, "user-job-recovered", "user-boss-C", "user-job-recover", "user-job-legacy")
	assert.Equal(t, "rec-user-job-legacy", recovered.RecordID, "本地没有映射时也按 DPin 登录者与岗位复用飞书行")
	assert.Equal(t, 3, backend.jobWrites)
	assert.Equal(t, "历史关联保留", backend.records[recovered.RecordID].Fields["manual_notes"])
	backend.records["rec-user-job-other-owner"] = &FeishuArchiveRecord{ID: "rec-user-job-other-owner", Fields: map[string]any{config.Target.Fields["hr"]: "F1_TEST", config.Target.Fields["job_name"]: "同名岗位", config.JobSync.Fields["platform"]: "BOSS直聘", config.JobSync.Fields["job_id"]: "user-job-other-owner", config.JobSync.Fields["account_id"]: "dpin:2:boss:another-source"}}
	isolated := syncJob(1, "user-job-owner-check", "user-boss-A", "user-job-owner-check", "user-job-other-owner")
	assert.NotEqual(t, "rec-user-job-other-owner", isolated.RecordID, "有明确其他 DPin 用户编号的行不能被认领")
	assert.Equal(t, "dpin:2:boss:another-source", backend.records["rec-user-job-other-owner"].Fields[config.JobSync.Fields["account_id"]])
}

type legacyResumeLease struct {
	ID            string `gorm:"type:varchar(64);primaryKey"`
	Owner         string `gorm:"type:varchar(36);not null"`
	ExpiresAt     int64  `gorm:"not null"`
	BusyArchiveID int    `gorm:"not null"`
}

func (legacyResumeLease) TableName() string { return "bello_buddy_resume_leases" }

type legacyResumeAttempt struct {
	ID         string `gorm:"type:varchar(36);primaryKey"`
	ArchiveID  int    `gorm:"not null;index"`
	Operation  string `gorm:"type:varchar(32);not null"`
	State      string `gorm:"type:varchar(24);not null"`
	Receipt    string `gorm:"type:text"`
	ErrorCode  string `gorm:"type:varchar(64)"`
	StartedAt  int64
	FinishedAt int64
}

func (legacyResumeAttempt) TableName() string { return "bello_buddy_resume_attempts" }
