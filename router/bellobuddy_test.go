package router

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/sjson"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestAuthSessionRateLimitsPreserveLoginAndLogout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())
	for _, test := range []struct {
		name    string
		redis   bool
		enabled bool
		address string
	}{
		{name: "memory", enabled: true, address: "192.0.2.201:12345"},
		{name: "redis", redis: true, enabled: true, address: "192.0.2.202:12345"},
		{name: "memory disabled", address: "192.0.2.203:12345"},
		{name: "redis disabled", redis: true, address: "192.0.2.204:12345"},
	} {
		t.Run(test.name, func(t *testing.T) {
			oldEnabled, oldNum, oldDuration := common.CriticalRateLimitEnable, common.CriticalRateLimitNum, common.CriticalRateLimitDuration
			oldRedis, oldRDB, oldGlobal := common.RedisEnabled, common.RDB, common.GlobalApiRateLimitEnable
			oldSecure, oldTrusted := common.SessionCookieSecure, common.SessionCookieTrustedURLs
			oldPassword, oldTurnstile := common.PasswordLoginEnabled, common.TurnstileCheckEnabled
			t.Cleanup(func() {
				common.CriticalRateLimitEnable, common.CriticalRateLimitNum, common.CriticalRateLimitDuration = oldEnabled, oldNum, oldDuration
				common.RedisEnabled, common.RDB, common.GlobalApiRateLimitEnable = oldRedis, oldRDB, oldGlobal
				common.SessionCookieSecure, common.SessionCookieTrustedURLs = oldSecure, oldTrusted
				common.PasswordLoginEnabled, common.TurnstileCheckEnabled = oldPassword, oldTurnstile
			})
			common.CriticalRateLimitEnable, common.CriticalRateLimitNum, common.CriticalRateLimitDuration = test.enabled, 2, 60
			common.RedisEnabled, common.GlobalApiRateLimitEnable = test.redis, false
			common.SessionCookieSecure, common.SessionCookieTrustedURLs = true, nil
			common.PasswordLoginEnabled, common.TurnstileCheckEnabled = true, false
			var redisServer *miniredis.Miniredis
			if test.redis {
				redisServer = miniredis.RunT(t)
				client := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
				require.NoError(t, client.Ping(context.Background()).Err())
				t.Cleanup(func() { _ = client.Close() })
				common.RDB = client
			}

			engine := gin.New()
			require.NoError(t, engine.SetTrustedProxies(nil))
			SetApiRouter(engine)
			request := func(path, origin string) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, "https://panel.example"+path, strings.NewReader(`{}`))
				req.RemoteAddr = test.address
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Origin", origin)
				response := httptest.NewRecorder()
				engine.ServeHTTP(response, req)
				return response
			}

			// Rejected origins cannot consume the session buckets, even when the
			// limiter is disabled; the controller still validates session tokens.
			for range 3 {
				for _, path := range []string{"/api/user/auth/refresh", "/api/user/auth/logout"} {
					response := request(path, "https://evil.example")
					require.Equal(t, http.StatusForbidden, response.Code)
					assert.Contains(t, response.Body.String(), `"code":"AUTH_ORIGIN_FORBIDDEN"`)
				}
			}
			for range 2 {
				response := request("/api/user/auth/refresh", "https://panel.example")
				require.Equal(t, http.StatusUnauthorized, response.Code)
				assert.Contains(t, response.Body.String(), `"success":false`)
			}
			if test.redis && test.enabled {
				redisServer.FastForward(17 * time.Second)
			}
			response := request("/api/user/auth/refresh", "https://panel.example")
			if test.enabled {
				require.Equal(t, http.StatusTooManyRequests, response.Code)
				wantRetry := "60"
				if test.redis {
					wantRetry = "43"
				}
				assert.Equal(t, wantRetry, response.Header().Get("Retry-After"))
			} else {
				require.Equal(t, http.StatusUnauthorized, response.Code)
			}

			// A saturated refresh bucket must allow logout and two interactive
			// login attempts. Failed logins still consume the original CT budget.
			for range 2 {
				response = request("/api/user/auth/logout", "https://panel.example")
				require.Equal(t, http.StatusOK, response.Code)
				assert.JSONEq(t, `{"success":true,"message":""}`, response.Body.String())
			}
			response = request("/api/user/auth/logout", "https://panel.example")
			if test.enabled {
				require.Equal(t, http.StatusTooManyRequests, response.Code)
				assert.Equal(t, "60", response.Header().Get("Retry-After"))
			} else {
				require.Equal(t, http.StatusOK, response.Code)
			}
			for range 2 {
				response = request("/api/user/login", "https://panel.example")
				require.Equal(t, http.StatusOK, response.Code)
				assert.Contains(t, response.Body.String(), `"success":false`)
			}
			response = request("/api/user/login", "https://panel.example")
			if test.enabled {
				require.Equal(t, http.StatusTooManyRequests, response.Code)
				assert.Equal(t, "60", response.Header().Get("Retry-After"))
				// Changing login methods must not bypass the login limiter.
				for _, path := range []string{"/api/user/login/2fa", "/api/user/login/verify", "/api/user/login/passkey/begin", "/api/user/login/passkey/finish", "/api/user/passkey/login/begin", "/api/user/passkey/login/finish"} {
					assert.Equal(t, http.StatusTooManyRequests, request(path, "https://panel.example").Code, path)
				}
			} else {
				require.Equal(t, http.StatusOK, response.Code)
			}
		})
	}
}

// TEST_*_DSN 必须指向可销毁的独立测试库；测试结束删除本测试创建的表。
func TestBelloBuddyConfiguration(t *testing.T) {
	t.Setenv("DPIN_MAXKB_IDENTITY_SECRET", "p7b-test-shared-identity-secret-0123456789")
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			var dialector gorm.Dialector
			switch dialect {
			case common.DatabaseTypeSQLite:
				sqlitePath := filepath.Join(t.TempDir(), "bellobuddy.db") + "?_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_txlock=immediate"
				dialector = sqlite.Open(sqlitePath)
				oldSQLitePath := common.SQLitePath
				common.SQLitePath = sqlitePath
				t.Cleanup(func() { common.SQLitePath = oldSQLitePath })
				t.Setenv("SQL_DSN", "local")
			case common.DatabaseTypeMySQL:
				if os.Getenv("TEST_MYSQL_DSN") == "" {
					t.Skip("未配置独立 MySQL 测试库")
				}
				dialector = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
				t.Setenv("SQL_DSN", os.Getenv("TEST_MYSQL_DSN"))
			case common.DatabaseTypePostgreSQL:
				if os.Getenv("TEST_POSTGRES_DSN") == "" {
					t.Skip("未配置独立 PostgreSQL 测试库")
				}
				dialector = postgres.Open(os.Getenv("TEST_POSTGRES_DSN"))
				t.Setenv("SQL_DSN", os.Getenv("TEST_POSTGRES_DSN"))
			}
			db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			versionSQL := "SELECT sqlite_version()"
			if dialect == common.DatabaseTypeMySQL {
				versionSQL = "SELECT VERSION()"
			}
			if dialect == common.DatabaseTypePostgreSQL {
				versionSQL = "SHOW server_version"
			}
			var version string
			require.NoError(t, db.Raw(versionSQL).Scan(&version).Error)
			t.Logf("真实数据库版本：%s %s", dialect, version)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			oldDB, oldLogDB, oldRedis, oldSecret := model.DB, model.LOG_DB, common.RedisEnabled, common.SessionSecret
			oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
			model.DB, model.LOG_DB, common.RedisEnabled, common.SessionSecret = db, db, false, "bellobuddy-session-regression-secret"
			common.SetDatabaseTypes(dialect, dialect)
			tables := []any{&model.User{}, &model.UserSession{}, &model.UserAccessToken{}, &model.Option{}, &model.Log{}, &model.AuditLog{}, &model.CasbinRule{}, &model.AuthzRole{}, &model.Channel{}, &model.Ability{}, &model.Token{}, &model.BelloBuddyRelayIdentity{}, &model.SubscriptionPlan{}, &model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}, &model.BelloBuddyPlan{}, &model.BelloBuddyPlanSource{}, &model.BelloBuddyAccount{}, &model.BelloBuddyJob{}, &model.BelloBuddyJobBinding{}}
			t.Cleanup(func() {
				for i := len(tables) - 1; i >= 0; i-- {
					_ = db.Migrator().DropTable(tables[i])
				}
				_ = sqlDB.Close()
				model.DB, model.LOG_DB, common.RedisEnabled, common.SessionSecret = oldDB, oldLogDB, oldRedis, oldSecret
				common.SetDatabaseTypes(oldMain, oldLog)
			})
			// 接入前 Token 数据升级；其余配置表从全新数据库建立。
			require.NoError(t, db.AutoMigrate(&belloBuddyTokenBeforeBridge{}))
			legacyCredential := belloBuddyTokenBeforeBridge{UserId: 1, Key: "legacybellobuddyfixturecredential", Name: "原有用户凭据", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 1000, UsedQuota: 7}
			require.NoError(t, db.Create(&legacyCredential).Error)
			// 连续两次迁移；随后再次迁移并验证数据和唯一索引。
			require.NoError(t, db.AutoMigrate(tables...))
			require.NoError(t, db.AutoMigrate(tables...))
			var upgradedCredential model.Token
			require.NoError(t, db.First(&upgradedCredential, legacyCredential.Id).Error)
			assert.Empty(t, upgradedCredential.ManagedBy)
			assert.Equal(t, legacyCredential.Key, upgradedCredential.Key)
			assert.Equal(t, legacyCredential.RemainQuota, upgradedCredential.RemainQuota)
			assert.Equal(t, legacyCredential.UsedQuota, upgradedCredential.UsedQuota)
			// 经实际数据库初始化设置原生中继依赖的方言列名。
			oldMaster := common.IsMasterNode
			common.IsMasterNode = false
			t.Setenv("LOG_SQL_DSN", "")
			require.NoError(t, model.InitDB())
			common.IsMasterNode = oldMaster
			initializedDB, err := model.DB.DB()
			require.NoError(t, err)
			require.NoError(t, initializedDB.Close())
			model.DB = db
			common.IsMasterNode = true
			authzErr := authz.Init(db)
			common.IsMasterNode = oldMaster
			require.NoError(t, authzErr)
			users := []model.User{
				{Username: "bello-owner", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1},
				{Username: "bello-other", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1},
				{Username: "bello-admin", Role: common.RoleRootUser, Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1},
				{Username: "bello-admin10", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1},
			}
			tokens := make([]string, len(users))
			for i := range users {
				users[i].AffCode = fmt.Sprintf("bello%d", i)
				require.NoError(t, db.Create(&users[i]).Error)
				bundle, err := service.CreateLoginSession(users[i].Id, "password", "127.0.0.1", "BelloBuddy test")
				require.NoError(t, err)
				tokens[i] = bundle.AccessToken
			}
			if dialect == common.DatabaseTypeSQLite && os.Getenv("BELLOBUDDY_ELECTRON_BINARY") != "" {
				t.Run("Electron认证网络", func(t *testing.T) {
					runBelloBuddyElectronAuthSpike(t, db, users[0].Id)
				})
			}
			gin.SetMode(gin.TestMode)
			engine := gin.New()
			registerBelloBuddyRoutes(engine.Group("/api"))
			request := func(method, path, token string, body any, status int) common.RawMessage {
				t.Helper()
				var raw []byte
				if body != nil {
					raw, err = common.Marshal(body)
					require.NoError(t, err)
				}
				req := httptest.NewRequest(method, "/api/bellobuddy"+path, strings.NewReader(string(raw)))
				req.Header.Set("Content-Type", "application/json")
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				recorder := httptest.NewRecorder()
				engine.ServeHTTP(recorder, req)
				require.Equal(t, status, recorder.Code, "%s %s: %s", method, path, recorder.Body.String())
				assert.Contains(t, recorder.Header().Get("Cache-Control"), "no-store")
				var response struct {
					Data common.RawMessage `json:"data"`
					Code string            `json:"code"`
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
				return response.Data
			}
			request(http.MethodGet, "/plans", "", nil, http.StatusUnauthorized)
			request(http.MethodGet, "/plans", "local-only", nil, http.StatusUnauthorized)
			request(http.MethodGet, "/capabilities", "", nil, http.StatusUnauthorized)
			request(http.MethodGet, "/capabilities", "local-only", nil, http.StatusUnauthorized)
			typingPath := "/accounts/typing-account/jobs/typing-job/typing-invitations"
			request(http.MethodPost, typingPath, "", map[string]any{}, http.StatusUnauthorized)
			request(http.MethodPost, typingPath, "local-only", map[string]any{}, http.StatusUnauthorized)
			patRaw := "nap_bellobuddy-personal-token-test"
			pat := model.UserAccessToken{UserId: users[0].Id, Name: "测试 PAT", TokenHash: model.AccessTokenFingerprint(patRaw), Scopes: "[]"}
			require.NoError(t, db.Create(&pat).Error)
			request(http.MethodGet, "/plans", patRaw, nil, http.StatusForbidden)
			request(http.MethodGet, "/capabilities", patRaw, nil, http.StatusForbidden)
			request(http.MethodPost, typingPath, patRaw, map[string]any{}, http.StatusForbidden)
			request(http.MethodPost, typingPath, tokens[0], map[string]any{}, http.StatusServiceUnavailable)
			t.Run("测评邀请拒绝跨站请求", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "https://panel.example/api/bellobuddy"+typingPath, strings.NewReader(`{}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+tokens[0])
				req.Header.Set("Origin", "https://evil.example")
				recorder := httptest.NewRecorder()
				engine.ServeHTTP(recorder, req)
				require.Equal(t, http.StatusForbidden, recorder.Code)
				assert.Contains(t, recorder.Body.String(), `"code":"AUTH_ORIGIN_FORBIDDEN"`)
			})
			capabilities := request(http.MethodGet, "/capabilities", tokens[0], nil, http.StatusOK)
			assert.JSONEq(t, `{
				"schema_version":1,"plan_kinds":["filter","communication"],
				"selection_modes":{"filter":["plan","pass_all","skip_all"],"communication":["plan","jump"]},
				"limits":{"max_body_bytes":2097152,"max_plan_bytes":61440,"max_jobs":200},
				"features":{"plan_management":true,"job_configuration":true,"runtime_config":true,"runtime_snapshot":true,"runtime_snapshot_renewal":true},
				"ai_screen":{"available":false,"protocol":"dpin_screen_v1","models":[],"code":"AI_RESOURCE_UNAVAILABLE"},
				"ai_reply":{"available":false,"protocol":"maxkb_application","models":[],"code":"AI_RESOURCE_UNAVAILABLE"}
			}`, string(capabilities))
			identityOther, _, err := service.ParseDashboardAccessToken(tokens[1])
			require.NoError(t, err)
			require.NoError(t, db.Model(&model.UserSession{}).Where("sid = ?", identityOther.SessionID).Update("expires_at", common.GetTimestamp()-1).Error)
			request(http.MethodGet, "/plans", tokens[1], nil, http.StatusUnauthorized)
			request(http.MethodGet, "/capabilities", tokens[1], nil, http.StatusUnauthorized)
			request(http.MethodPost, typingPath, tokens[1], map[string]any{}, http.StatusUnauthorized)
			require.NoError(t, db.Model(&model.UserSession{}).Where("sid = ?", identityOther.SessionID).Update("expires_at", common.GetTimestamp()+3600).Error)
			require.NoError(t, db.Model(&users[1]).Update("status", common.UserStatusDisabled).Error)
			request(http.MethodGet, "/plans", tokens[1], nil, http.StatusUnauthorized)
			require.NoError(t, db.Model(&users[1]).Update("status", common.UserStatusEnabled).Error)
			request(http.MethodPost, "/admin/plans", tokens[0], nil, http.StatusForbidden)
			t.Run("智联渠道归属与BOSS隔离", func(t *testing.T) {
				syncJobs := func(key string, platform any, name string, status int) service.BelloBuddyJobsConfig {
					t.Helper()
					body := map[string]any{"display_name": name, "jobs": []map[string]any{{"job_id": "platform-job", "name": name, "online": true}}}
					if platform != nil {
						body["platform"] = platform
					}
					raw := request(http.MethodPost, "/accounts/"+key+"/jobs/sync", tokens[0], body, status)
					var result service.BelloBuddyJobsConfig
					if status == http.StatusOK {
						require.NoError(t, common.Unmarshal(raw, &result))
					}
					return result
				}
				boss := syncJobs("platform-boss", nil, "原BOSS职位", http.StatusOK)
				assert.Equal(t, "boss", boss.Account.Platform)
				zhilian := syncJobs("platform-zhilian", "zhilian", "外联讲解主管", http.StatusOK)
				assert.Equal(t, "zhilian", zhilian.Account.Platform)
				require.Len(t, zhilian.Jobs, 1)
				limit := 20
				selection := map[string]any{"jobs": []service.BelloBuddyJobConfigInput{{JobID: "platform-job", ExpectedVersion: zhilian.Jobs[0].Version, FilterMode: "pass_all", CommunicationMode: "jump", GreetingLimit: &limit}}}
				var saved service.BelloBuddyJobsConfig
				require.NoError(t, common.Unmarshal(request(http.MethodPut, "/accounts/platform-zhilian/jobs/config/batch", tokens[0], selection, http.StatusOK), &saved))
				assert.Equal(t, "zhilian", saved.Account.Platform)
				assert.Equal(t, "pass_all", saved.Jobs[0].FilterMode)
				var runtime service.BelloBuddyRuntimeConfig
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/accounts/platform-zhilian/runtime-config", tokens[0], service.BelloBuddyRuntimeInput{JobIDs: []string{"platform-job"}, RunnerVersion: "platform-test", SchemaVersion: 1}, http.StatusOK), &runtime))
				assert.Equal(t, "zhilian", runtime.Account.Platform)
				assert.Equal(t, saved.Jobs[0].Version, runtime.Jobs[0].Version)
				syncJobs("platform-boss", "zhilian", "不能覆盖BOSS", http.StatusConflict)
				syncJobs("platform-zhilian", nil, "不能以默认BOSS覆盖智联", http.StatusConflict)
				for key, expected := range map[string]service.BelloBuddyJobsConfig{"platform-boss": boss, "platform-zhilian": saved} {
					var actual service.BelloBuddyJobsConfig
					require.NoError(t, common.Unmarshal(request(http.MethodGet, "/accounts/"+key+"/jobs/config", tokens[0], nil, http.StatusOK), &actual))
					assert.Equal(t, expected, actual, "渠道冲突不得修改账号、职位、配置或版本")
				}
				online := true
				_, err := service.SyncBelloBuddyJobs(users[0].Id, "platform-boss", service.BelloBuddySyncInput{Platform: "zhilian", DisplayName: "冲突", Jobs: []service.BelloBuddyJobInput{{JobID: "platform-job", Name: "冲突", Online: &online}}})
				assert.Equal(t, "ACCOUNT_PLATFORM_CONFLICT", service.BelloBuddyErrorResponse(err).Code)
				for _, platform := range []any{"liepin", "zhipin", "ZHILIAN", " zhilian", 1} {
					syncJobs("platform-invalid", platform, "未知渠道", http.StatusBadRequest)
				}
				var invalidCount int64
				require.NoError(t, db.Model(&model.BelloBuddyAccount{}).Where("account_key = ?", "platform-invalid").Count(&invalidCount).Error)
				assert.Zero(t, invalidCount)
				request(http.MethodGet, "/accounts/platform-zhilian/jobs/config", tokens[1], nil, http.StatusNotFound)
			})
			enabled, limit := true, 50
			// 使用实际已登记的三份完整方案，证明已知字段、嵌套值和旧元数据无损往返。
			actualFilterID := 0
			for _, file := range []string{"filter-after-sales.json", "communication-after-sales-1.json", "communication-after-sales-2.json"} {
				raw, err := os.ReadFile(filepath.Join("testdata", "bellobuddy", file))
				require.NoError(t, err)
				var metadata struct {
					Name       string `json:"name"`
					SchemeName string `json:"scheme_name"`
					FilterDef  *struct {
						ID string `json:"id"`
					} `json:"filter_def"`
				}
				require.NoError(t, common.Unmarshal(raw, &metadata))
				input := service.BelloBuddyPlanInput{Kind: "filter", Name: metadata.Name, Enabled: &enabled, SchemaVersion: 1, Content: raw}
				if metadata.SchemeName != "" {
					input.Kind, input.Name = "communication", metadata.SchemeName
					if metadata.FilterDef != nil {
						input.FilterPlanID = actualFilterID
					}
				}
				var actual service.BelloBuddyPlanDetail
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/plans", tokens[0], input, http.StatusOK), &actual))
				nameKey := "name"
				if input.Kind == "communication" {
					nameKey = "scheme_name"
				}
				expectedRaw, err := sjson.SetBytes(raw, nameKey, input.Name+"-bello")
				require.NoError(t, err)
				assert.Equal(t, input.Name+"-bello", actual.Name)
				assert.JSONEq(t, string(expectedRaw), string(actual.Content))
				var roundtrip service.BelloBuddyPlanDetail
				require.NoError(t, common.Unmarshal(request(http.MethodGet, fmt.Sprintf("/plans/%d", actual.ID), tokens[0], nil, http.StatusOK), &roundtrip))
				assert.JSONEq(t, string(expectedRaw), string(roundtrip.Content))
				preservedRaw, err := common.Marshal(common.RawMessage(expectedRaw))
				require.NoError(t, err)
				assert.Equal(t, string(preservedRaw), string(roundtrip.Content), "完整 JSON 原文类型、数组顺序及缺失字段必须保留")
				if input.Kind == "filter" {
					actualFilterID = actual.ID
				}
			}
			filter := service.BelloBuddyPlanInput{Kind: "filter", Name: "筛选", Enabled: &enabled, SchemaVersion: 1,
				Content: common.RawMessage(`{"id":"legacy-filter","schema_defs":["FilterDef"],"name":"筛选","disabled":false,"enable_quick_screening":true,"enable_ai_screening":false,"any_fails":[{"conditions":[{"ages":[{"max":23,"exclusive_max":true}]}],"desc":"年龄"}],"any_passes":[],"compat":{"zero":0,"false":false,"large":9007199254740993,"null":null,"order":[3,1,2]}}`)}
			for _, content := range []string{
				`{"schema_defs":["FilterDef"],"name":"筛选","disabled":true,"any_fails":[],"any_passes":[]}`,
				`{"schema_defs":["FilterDef"],"name":"筛选","any_fails":[{"conditions":[]}],"any_passes":[]}`,
				`{"schema_defs":["FilterDef"],"name":"筛选","any_fails":[{"conditions":[{"ages":[{"min":30,"max":23}]}]}],"any_passes":[]}`,
				`{"schema_defs":["FilterDef"],"name":"筛选","any_fails":[],"any_passes":[],"enable_ai_screening":"true"}`,
			} {
				bad := filter
				bad.Content = common.RawMessage(content)
				request(http.MethodPost, "/plans", tokens[0], bad, http.StatusBadRequest)
			}
			var private service.BelloBuddyPlanDetail
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/plans", tokens[0], filter, http.StatusOK), &private))
			assert.Equal(t, users[0].Id, private.OwnerID)
			assert.JSONEq(t, strings.Replace(string(filter.Content), `"name":"筛选"`, `"name":"筛选-bello"`, 1), string(private.Content))
			assert.Contains(t, string(private.Content), `"large":9007199254740993`, "不能通过浮点解析损失兼容整数精度")
			t.Run("完整正文TEXT边界", func(t *testing.T) {
				input := filter
				input.Name = "筛选-bello"
				input.Content = common.RawMessage(strings.Replace(string(filter.Content), `"name":"筛选"`, `"name":"筛选-bello"`, 1))
				prefix := strings.TrimSuffix(string(input.Content), "}") + `,"padding":"`
				input.Content = common.RawMessage(prefix + strings.Repeat("x", service.BelloBuddyMaxPlanBytes-len(prefix)-2) + `"}`)
				created, err := service.SaveBelloBuddyPlan(users[0].Id, 0, false, input)
				require.NoError(t, err)
				assert.Equal(t, string(input.Content), string(created.Content))
				input.Content = common.RawMessage(prefix + strings.Repeat("x", service.BelloBuddyMaxPlanBytes-len(prefix)-1) + `"}`)
				_, err = service.SaveBelloBuddyPlan(users[0].Id, 0, false, input)
				assert.Equal(t, http.StatusBadRequest, service.BelloBuddyErrorResponse(err).Status)
			})
			privatePath := fmt.Sprintf("/plans/%d", private.ID)
			request(http.MethodGet, privatePath, tokens[1], nil, http.StatusNotFound)
			filter.ExpectedVersion = private.Version
			request(http.MethodPut, privatePath, tokens[1], filter, http.StatusNotFound)
			var updated service.BelloBuddyPlanDetail
			require.NoError(t, common.Unmarshal(request(http.MethodPut, privatePath, tokens[0], filter, http.StatusOK), &updated))
			assert.EqualValues(t, 2, updated.Version)
			assert.JSONEq(t, string(filter.Content), string(updated.Content))
			request(http.MethodPut, privatePath, tokens[0], filter, http.StatusConflict)
			// 同版本并发保存只允许一个写入者，另一请求不能覆盖赢家。
			t.Run("并发方案CAS", func(t *testing.T) {
				input := filter
				input.ExpectedVersion = 0
				created, err := service.SaveBelloBuddyPlan(users[0].Id, 0, false, input)
				require.NoError(t, err)
				input.ExpectedVersion = created.Version
				start, results := make(chan struct{}), make(chan error, 2)
				for range 2 {
					go func() {
						<-start
						_, err := service.SaveBelloBuddyPlan(users[0].Id, created.ID, false, input)
						results <- err
					}()
				}
				close(start)
				successes := 0
				for range 2 {
					if err := <-results; err == nil {
						successes++
					} else {
						assert.ErrorIs(t, err, service.ErrBelloBuddyConflict)
					}
				}
				assert.Equal(t, 1, successes)
				var winner model.BelloBuddyPlan
				require.NoError(t, db.First(&winner, created.ID).Error)
				assert.EqualValues(t, 2, winner.Version)
			})
			filter.ExpectedVersion = 0
			var public service.BelloBuddyPlanDetail
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/admin/plans", tokens[2], filter, http.StatusOK), &public))
			request(http.MethodGet, fmt.Sprintf("/plans/%d", public.ID), tokens[1], nil, http.StatusOK)
			request(http.MethodPut, fmt.Sprintf("/plans/%d", public.ID), tokens[0], filter, http.StatusNotFound)
			var listing struct {
				Items []service.BelloBuddyPlanDetail `json:"items"`
			}
			require.NoError(t, common.Unmarshal(request(http.MethodGet, "/plans", tokens[1], nil, http.StatusOK), &listing))
			require.Len(t, listing.Items, 1)
			assert.Nil(t, listing.Items[0].Content)
			communication := service.BelloBuddyPlanInput{Kind: "communication", Name: "沟通", Enabled: &enabled, SchemaVersion: 1, FilterPlanID: private.ID,
				Content: common.RawMessage(`{"id":"legacy-chat","schema_defs":["BeiliaoConfig"],"scheme_name":"沟通","disabled":false,"conditions_as_match":true,"filter_def":{"id":"legacy-filter"},"unknown":{"keep":false}}`)}
			for _, badBody := range []string{
				strings.Replace(string(communication.Content), `"legacy-filter"`, `"different-filter"`, 1),
				strings.Replace(string(communication.Content), `"filter_def":{"id":"legacy-filter"},`, "", 1),
				strings.Replace(string(communication.Content), `"filter_def":{"id":"legacy-filter"}`, `"filter_def":{}`, 1),
				strings.Replace(string(communication.Content), `"filter_def":{"id":"legacy-filter"}`, `"filter_def":{"id":123}`, 1),
			} {
				bad := communication
				bad.Content = common.RawMessage(badBody)
				request(http.MethodPost, "/plans", tokens[0], bad, http.StatusBadRequest)
			}
			missingAssociation := communication
			missingAssociation.FilterPlanID = 0
			missingAssociation.Content = common.RawMessage(strings.Replace(string(communication.Content), `"conditions_as_match":true`, `"conditions_as_match":false`, 1))
			request(http.MethodPost, "/plans", tokens[0], missingAssociation, http.StatusBadRequest)
			var chat service.BelloBuddyPlanDetail
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/plans", tokens[0], communication, http.StatusOK), &chat))
			request(http.MethodPost, "/admin/plans", tokens[2], communication, http.StatusNotFound)
			t.Run("新建方案自动追加创建人姓名", func(t *testing.T) {
				t.Cleanup(func() {
					require.NoError(t, db.Model(&model.User{}).Where("id = ?", users[0].Id).Update("display_name", users[0].DisplayName).Error)
				})
				for _, tc := range []struct {
					kind, display, name, want string
				}{
					{"filter", "张昕宇-海纳二部", "拼多多售后", "拼多多售后-张昕宇"},
					{"communication", "张昕宇-海纳二部", "拼多多售后", "拼多多售后-张昕宇"},
					{"filter", "张昕宇-海纳二部", "拼多多售后-张昕宇", "拼多多售后-张昕宇"},
					{"communication", "李四 - 三部", "拼多多售后", "拼多多售后-李四"},
					{"filter", "王露", " 拼多多售后 ", "拼多多售后-王露"},
					{"filter", "", "拼多多售后", "拼多多售后-bello"},
				} {
					t.Run(tc.kind+"/"+tc.display+"/"+tc.name, func(t *testing.T) {
						require.NoError(t, db.Model(&model.User{}).Where("id = ?", users[0].Id).Update("display_name", tc.display).Error)
						input := filter
						nameKey := "name"
						if tc.kind == "communication" {
							input, nameKey = communication, "scheme_name"
						}
						var fields map[string]common.RawMessage
						require.NoError(t, common.Unmarshal(input.Content, &fields))
						fields[nameKey], err = common.Marshal(tc.name)
						require.NoError(t, err)
						fields["future_large_integer"] = common.RawMessage(`900719925474099312345`)
						input.Content, err = common.Marshal(fields)
						require.NoError(t, err)
						input.Name, input.ExpectedVersion = tc.name, 0
						var created service.BelloBuddyPlanDetail
						require.NoError(t, common.Unmarshal(request(http.MethodPost, "/plans", tokens[0], input, http.StatusOK), &created))
						defer func() { require.NoError(t, db.Unscoped().Delete(&model.BelloBuddyPlan{}, created.ID).Error) }()
						assert.Equal(t, tc.want, created.Name)
						var content map[string]common.RawMessage
						require.NoError(t, common.Unmarshal(created.Content, &content))
						var storedName string
						require.NoError(t, common.Unmarshal(content[nameKey], &storedName))
						assert.Equal(t, tc.want, storedName)
						assert.Equal(t, `900719925474099312345`, string(content["future_large_integer"]))
						// Existing records keep their name even if the account's display name changes.
						require.NoError(t, db.Model(&model.User{}).Where("id = ?", users[0].Id).Update("display_name", "新名字-新部门").Error)
						input.Name, input.Content, input.ExpectedVersion = created.Name, created.Content, created.Version
						var updated service.BelloBuddyPlanDetail
						require.NoError(t, common.Unmarshal(request(http.MethodPut, fmt.Sprintf("/plans/%d", created.ID), tokens[0], input, http.StatusOK), &updated))
						assert.Equal(t, created.Name, updated.Name)
						assert.Equal(t, string(created.Content), string(updated.Content))
					})
				}
				require.NoError(t, db.Model(&model.User{}).Where("id = ?", users[0].Id).Update("display_name", "张昕宇-海纳二部").Error)
				long := filter
				long.Name = strings.Repeat("名", 128)
				var fields map[string]common.RawMessage
				require.NoError(t, common.Unmarshal(long.Content, &fields))
				fields["name"], err = common.Marshal(long.Name)
				require.NoError(t, err)
				long.Content, err = common.Marshal(fields)
				require.NoError(t, err)
				request(http.MethodPost, "/plans", tokens[0], long, http.StatusBadRequest)
			})
			t.Run("公有方案复制为本人私有并独立修改", func(t *testing.T) {
				// ASVS v5.0.0-8.2.1/8.2.2/8.3.1：复制和保存均由服务端约束对象及归属。
				adminFilter := filter
				adminFilter.ExpectedVersion = 0
				var sourceFilter service.BelloBuddyPlanDetail
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/plans", tokens[2], adminFilter, http.StatusOK), &sourceFilter))
				assert.Equal(t, "public", sourceFilter.Visibility)
				assert.Zero(t, sourceFilter.OwnerID)
				adminChat := communication
				adminChat.FilterPlanID = sourceFilter.ID
				var sourceChat service.BelloBuddyPlanDetail
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/plans", tokens[2], adminChat, http.StatusOK), &sourceChat))
				assert.Equal(t, "public", sourceChat.Visibility)
				copyPath := fmt.Sprintf("/plans/%d/copy", sourceChat.ID)
				request(http.MethodPost, copyPath, patRaw, map[string]any{"expected_version": sourceChat.Version}, http.StatusForbidden)
				request(http.MethodPost, copyPath, tokens[1], map[string]any{"expected_version": 0}, http.StatusBadRequest)
				request(http.MethodPost, copyPath, tokens[1], map[string]any{"expected_version": sourceChat.Version + 1}, http.StatusConflict)
				var copied service.BelloBuddyPlanDetail
				require.NoError(t, common.Unmarshal(request(http.MethodPost, copyPath, tokens[1], map[string]any{"expected_version": sourceChat.Version, "owner_id": users[0].Id, "visibility": "public"}, http.StatusOK), &copied))
				assert.Equal(t, "private", copied.Visibility)
				assert.Equal(t, users[1].Id, copied.OwnerID)
				assert.NotEqual(t, sourceChat.ID, copied.ID)
				assert.NotEqual(t, sourceFilter.ID, copied.FilterPlanID)
				var copiedFilter model.BelloBuddyPlan
				require.NoError(t, db.First(&copiedFilter, copied.FilterPlanID).Error)
				assert.Equal(t, "private", copiedFilter.Visibility)
				assert.Equal(t, users[1].Id, copiedFilter.OwnerID)
				assert.Contains(t, copiedFilter.Content, "9007199254740993")
				assert.Contains(t, string(copied.Content), `"keep":false`)
				request(http.MethodGet, fmt.Sprintf("/plans/%d", copied.ID), tokens[0], nil, http.StatusNotFound)
				request(http.MethodPost, fmt.Sprintf("/plans/%d/copy", copied.ID), tokens[0], map[string]any{"expected_version": copied.Version}, http.StatusNotFound)
				update := service.BelloBuddyPlanInput{Kind: copied.Kind, Name: copied.Name, Enabled: &enabled, SchemaVersion: copied.SchemaVersion, ExpectedVersion: copied.Version, FilterPlanID: copied.FilterPlanID, Content: common.RawMessage(strings.Replace(string(copied.Content), `"keep":false`, `"keep":true`, 1))}
				request(http.MethodPut, fmt.Sprintf("/plans/%d", copied.ID), tokens[1], update, http.StatusOK)
				var unchanged model.BelloBuddyPlan
				require.NoError(t, db.First(&unchanged, sourceChat.ID).Error)
				assert.Equal(t, string(sourceChat.Content), unchanged.Content)
				assert.Equal(t, sourceChat.Version, unchanged.Version)
				var solo service.BelloBuddyPlanDetail
				require.NoError(t, common.Unmarshal(request(http.MethodPost, fmt.Sprintf("/plans/%d/copy", sourceFilter.ID), tokens[2], map[string]any{"expected_version": sourceFilter.Version}, http.StatusOK), &solo))
				assert.Equal(t, "private", solo.Visibility, "管理员复制操作也始终创建自己的私有副本")
				assert.Equal(t, users[2].Id, solo.OwnerID)
				request(http.MethodPost, fmt.Sprintf("/plans/%d/copy", private.ID), tokens[0], map[string]any{"expected_version": private.Version}, http.StatusNotFound)
				ownedFilter, err := service.SaveBelloBuddyPlan(users[2].Id, 0, false, adminFilter)
				require.NoError(t, err)
				adminChat.FilterPlanID = ownedFilter.ID
				ownedChat, err := service.SaveBelloBuddyPlan(users[2].Id, 0, false, adminChat)
				require.NoError(t, err)
				assert.Error(t, service.PublishBelloBuddyOwnedPlan(users[0].Id, ownedChat.ID, ownedChat.Version))
				assert.ErrorIs(t, service.PublishBelloBuddyOwnedPlan(users[2].Id, ownedChat.ID, ownedChat.Version+1), service.ErrBelloBuddyConflict)
				require.NoError(t, service.PublishBelloBuddyOwnedPlan(users[2].Id, ownedChat.ID, ownedChat.Version))
				for _, id := range []int{ownedFilter.ID, ownedChat.ID} {
					var published model.BelloBuddyPlan
					require.NoError(t, db.First(&published, id).Error)
					assert.Equal(t, "public", published.Visibility)
					assert.Zero(t, published.OwnerID)
					assert.EqualValues(t, 2, published.Version)
				}
				require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Where("id = ?", sourceFilter.ID).Update("enabled", false).Error)
				var beforeCount, afterCount int64
				require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Count(&beforeCount).Error)
				request(http.MethodPost, copyPath, tokens[1], map[string]any{"expected_version": sourceChat.Version}, http.StatusNotFound)
				require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Count(&afterCount).Error)
				assert.Equal(t, beforeCount, afterCount, "关联无效时不留半份副本")
				// 子测试创建的公有方案不进入后续既有列表断言。
				require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Where("id IN ?", []int{sourceFilter.ID, sourceChat.ID, ownedFilter.ID, ownedChat.ID}).Update("enabled", false).Error)
			})
			t.Run("管理员全部方案与归属关联", func(t *testing.T) {
				// v5.0.0-8.2.1/8.2.2/8.2.3/8.3.1：功能、对象、归属字段均在服务端验证。
				ownerInput := service.BelloBuddyPlanInput{Kind: "filter", Name: "__admin_plan_owner", Enabled: &enabled, SchemaVersion: 1,
					Content: common.RawMessage("{\n  \"id\":\"admin-owner-filter\", \"schema_defs\":[\"FilterDef\"], \"name\":\"__admin_plan_owner\",\n  \"disabled\":false, \"any_fails\":[], \"any_passes\":[], \"unknown\":{\"large\":900719925474099312345,\"text\":\"compat-secret-value <>&\",\"missing_is_absent\":null}\n}")}
				var ownerPlan, otherPlan service.BelloBuddyPlanDetail
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/plans", tokens[0], ownerInput, http.StatusOK), &ownerPlan))
				otherInput := ownerInput
				otherInput.Name = "__admin_plan_other"
				otherInput.Content = common.RawMessage(strings.ReplaceAll(strings.ReplaceAll(string(ownerInput.Content), ownerInput.Name, otherInput.Name), "admin-owner-filter", "admin-other-filter"))
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/plans", tokens[1], otherInput, http.StatusOK), &otherPlan))
				privateAdminPath := fmt.Sprintf("/admin/plans/%d", ownerPlan.ID)
				request(http.MethodGet, privateAdminPath, tokens[0], nil, http.StatusForbidden)
				request(http.MethodGet, privateAdminPath, tokens[3], nil, http.StatusNotFound)
				request(http.MethodPut, privateAdminPath, tokens[3], ownerInput, http.StatusNotFound)
				request(http.MethodGet, fmt.Sprintf("/plans/%d", ownerPlan.ID), tokens[1], nil, http.StatusNotFound)
				var detail service.BelloBuddyAdminPlanDetail
				require.NoError(t, common.Unmarshal(request(http.MethodGet, privateAdminPath, tokens[2], nil, http.StatusOK), &detail))
				assert.Equal(t, users[0].Username, detail.OwnerUsername)
				// 首次以原 content 接口创建时编码器会压缩 JSON；管理员字符串通道须逐字保留。
				payload := map[string]any{"kind": ownerInput.Kind, "name": ownerInput.Name, "enabled": true, "schema_version": 1, "expected_version": detail.Version, "filter_plan_id": 0,
					"content_json": string(ownerInput.Content), "visibility": "public", "owner_id": users[1].Id}
				require.NoError(t, common.Unmarshal(request(http.MethodPut, privateAdminPath, tokens[2], payload, http.StatusOK), &detail))
				assert.Equal(t, string(ownerInput.Content), detail.ContentJSON)
				assert.Equal(t, "private", detail.Visibility)
				assert.Equal(t, users[0].Id, detail.OwnerID)
				request(http.MethodPut, privateAdminPath, tokens[2], payload, http.StatusConflict)
				var stored model.BelloBuddyPlan
				require.NoError(t, db.First(&stored, ownerPlan.ID).Error)
				assert.Equal(t, string(ownerInput.Content), stored.Content)
				assert.Equal(t, users[0].Id, stored.OwnerID)
				assert.Equal(t, "private", stored.Visibility)
				payload["expected_version"], payload["content"] = detail.Version, common.RawMessage(`{"different":true}`)
				request(http.MethodPut, privateAdminPath, tokens[2], payload, http.StatusBadRequest)
				delete(payload, "content")
				require.NoError(t, common.Unmarshal(request(http.MethodGet, privateAdminPath, tokens[2], nil, http.StatusOK), &detail))
				assert.Equal(t, string(ownerInput.Content), detail.ContentJSON)
				assert.Contains(t, string(detail.Content), `900719925474099312345`)
				request(http.MethodGet, fmt.Sprintf("/plans/%d", ownerPlan.ID), tokens[0], nil, http.StatusOK)
				list := func(path, token string) []service.BelloBuddyAdminPlan {
					t.Helper()
					var result struct {
						Items []service.BelloBuddyAdminPlan `json:"items"`
						Total int64                         `json:"total"`
					}
					raw := request(http.MethodGet, path, token, nil, http.StatusOK)
					require.NoError(t, common.Unmarshal(raw, &result))
					assert.GreaterOrEqual(t, result.Total, int64(len(result.Items)))
					assert.NotContains(t, string(raw), "content_json")
					assert.NotContains(t, string(raw), "compat-secret-value")
					return result.Items
				}
				items := list("/admin/plans?kind=filter&visibility=private&owner=bello-owner&keyword=__admin_plan_&enabled=true", tokens[2])
				require.Len(t, items, 1)
				assert.Equal(t, ownerPlan.ID, items[0].ID)
				assert.Equal(t, users[0].Username, items[0].OwnerUsername)
				items = list(fmt.Sprintf("/admin/plans?keyword=%d&owner=%d", otherPlan.ID, users[1].Id), tokens[2])
				require.Len(t, items, 1)
				assert.Equal(t, otherPlan.ID, items[0].ID)
				assert.Empty(t, list(fmt.Sprintf("/admin/plans?keyword=%d&owner=%d", otherPlan.ID, users[0].Id), tokens[2]), "ID 查询不能绕过归属过滤")
				assert.Empty(t, list("/admin/plans?visibility=private", tokens[3]))
				for _, item := range list("/admin/plans", tokens[3]) {
					assert.Equal(t, "public", item.Visibility)
					assert.Equal(t, 0, item.OwnerID)
					assert.Empty(t, item.OwnerUsername)
				}
				request(http.MethodGet, "/admin/plans?enabled=bogus", tokens[2], nil, http.StatusBadRequest)
				request(http.MethodGet, "/admin/plans?visibility=bogus", tokens[2], nil, http.StatusBadRequest)
				request(http.MethodGet, "/admin/plans", tokens[0], nil, http.StatusForbidden)
				// 以普通管理员创建仍只能生成 owner_id=0 公用方案。
				publicPayload := map[string]any{"kind": ownerInput.Kind, "name": ownerInput.Name, "enabled": true, "schema_version": 1, "expected_version": 0,
					"content_json": string(ownerInput.Content), "visibility": "private", "owner_id": users[0].Id}
				var publicAdmin service.BelloBuddyAdminPlanDetail
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/admin/plans", tokens[3], publicPayload, http.StatusOK), &publicAdmin))
				assert.Equal(t, "public", publicAdmin.Visibility)
				assert.Zero(t, publicAdmin.OwnerID)
				publicPayload["expected_version"] = publicAdmin.Version
				request(http.MethodPut, fmt.Sprintf("/admin/plans/%d", publicAdmin.ID), tokens[3], publicPayload, http.StatusOK)
				privateChatInput := service.BelloBuddyPlanInput{Kind: "communication", Name: "__admin_plan_chat", Enabled: &enabled, SchemaVersion: 1, FilterPlanID: ownerPlan.ID,
					Content: common.RawMessage(`{"id":"admin-chat","schema_defs":["BeiliaoConfig"],"scheme_name":"__admin_plan_chat","disabled":false,"conditions_as_match":true,"filter_def":{"id":"admin-owner-filter"}}`)}
				var privateChat service.BelloBuddyPlanDetail
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/plans", tokens[0], privateChatInput, http.StatusOK), &privateChat))
				candidatePath := fmt.Sprintf("/admin/plans?kind=filter&for_plan_id=%d", privateChat.ID)
				ids := []int{}
				for _, candidate := range list(candidatePath, tokens[2]) {
					ids = append(ids, candidate.ID)
					assert.True(t, candidate.Visibility == "public" || candidate.OwnerID == users[0].Id)
					assert.True(t, candidate.Enabled)
				}
				assert.Contains(t, ids, ownerPlan.ID)
				assert.Contains(t, ids, publicAdmin.ID)
				assert.NotContains(t, ids, otherPlan.ID)
				request(http.MethodGet, candidatePath, tokens[3], nil, http.StatusNotFound)
				request(http.MethodGet, fmt.Sprintf("/admin/plans/%d?for_plan_id=%d", otherPlan.ID, privateChat.ID), tokens[2], nil, http.StatusNotFound)
				request(http.MethodGet, fmt.Sprintf("/admin/plans/%d?for_plan_id=%d", ownerPlan.ID, privateChat.ID), tokens[2], nil, http.StatusOK)
				request(http.MethodGet, fmt.Sprintf("/admin/plans?kind=filter&for_plan_id=%d", ownerPlan.ID), tokens[2], nil, http.StatusBadRequest)
				privateChatInput.ExpectedVersion = privateChat.Version
				privateChatInput.FilterPlanID = otherPlan.ID
				privateChatInput.Content = common.RawMessage(strings.Replace(string(privateChatInput.Content), "admin-owner-filter", "admin-other-filter", 1))
				privateChatPath := fmt.Sprintf("/admin/plans/%d", privateChat.ID)
				request(http.MethodPut, privateChatPath, tokens[2], privateChatInput, http.StatusNotFound)
				privateChatInput.FilterPlanID = ownerPlan.ID
				privateChatInput.Content = common.RawMessage(strings.Replace(string(privateChatInput.Content), "admin-other-filter", "admin-owner-filter", 1))
				request(http.MethodPost, "/admin/plans", tokens[2], privateChatInput, http.StatusNotFound)
				// 原合法关联停用后可回显并保留，但不能成为新换绑候选。
				require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Where("id = ?", ownerPlan.ID).Update("enabled", false).Error)
				ids = nil
				for _, candidate := range list(candidatePath, tokens[2]) {
					ids = append(ids, candidate.ID)
				}
				assert.NotContains(t, ids, ownerPlan.ID)
				request(http.MethodGet, fmt.Sprintf("/admin/plans/%d?for_plan_id=%d", ownerPlan.ID, privateChat.ID), tokens[2], nil, http.StatusOK)
				request(http.MethodPut, privateChatPath, tokens[2], privateChatInput, http.StatusOK)
				request(http.MethodPut, privateChatPath, tokens[2], privateChatInput, http.StatusConflict)
				privateChatInput.ExpectedVersion++
				privateChatInput.FilterPlanID = publicAdmin.ID
				request(http.MethodPut, privateChatPath, tokens[2], privateChatInput, http.StatusOK)
				privateChatInput.ExpectedVersion++
				privateChatInput.FilterPlanID = ownerPlan.ID
				request(http.MethodPut, privateChatPath, tokens[2], privateChatInput, http.StatusNotFound)
				request(http.MethodGet, fmt.Sprintf("/admin/plans/%d?for_plan_id=%d", ownerPlan.ID, privateChat.ID), tokens[2], nil, http.StatusNotFound)
				items = list(fmt.Sprintf("/admin/plans?enabled=false&keyword=%d", ownerPlan.ID), tokens[2])
				require.Len(t, items, 1)
				var audit model.AuditLog
				require.NoError(t, db.Where("action = ? AND user_id = ?", "bellobuddy.plan.update", users[2].Id).Order("id DESC").First(&audit).Error)
				assert.Equal(t, common.RoleRootUser, audit.ActorRole)
				require.NotNil(t, audit.Other.AdminInfo)
				assert.Equal(t, users[2].Id, audit.Other.AdminInfo.AdminID)
				require.NotNil(t, audit.Other.Op)
				auditJSON, err := common.Marshal(audit.Other)
				require.NoError(t, err)
				assert.Contains(t, string(auditJSON), `"owner_id":`+strconv.Itoa(users[0].Id))
				assert.NotContains(t, string(auditJSON), "compat-secret-value")
				assert.NotContains(t, string(auditJSON), "content_json")
			})
			t.Run("管理员明确公开私有方案", func(t *testing.T) {
				// ASVS 5.0.0: 8.2.1/8.2.2/8.2.3/8.3.1; same checks on all real databases.
				privateFilter, err := service.SaveBelloBuddyPlan(users[0].Id, 0, false, filter)
				require.NoError(t, err)
				chatInput := communication
				chatInput.FilterPlanID = privateFilter.ID
				privateChat, err := service.SaveBelloBuddyPlan(users[0].Id, 0, false, chatInput)
				require.NoError(t, err)
				defer func() {
					require.NoError(t, db.Unscoped().Where("id IN ?", []int{privateChat.ID, privateFilter.ID}).Delete(&model.BelloBuddyPlan{}).Error)
				}()
				base := fmt.Sprintf("/admin/plans/%d", privateChat.ID)
				input := service.BelloBuddyPlanPublicationInput{ExpectedVersion: privateChat.Version, ExpectedFilterVersion: privateFilter.Version}
				request(http.MethodGet, base+"/publication", "", nil, http.StatusUnauthorized)
				for _, token := range []string{tokens[0], tokens[3], patRaw} {
					request(http.MethodGet, base+"/publication", token, nil, http.StatusForbidden)
					request(http.MethodPost, base+"/publish", token, input, http.StatusForbidden)
				}
				var preview service.BelloBuddyPlanPublication
				raw := request(http.MethodGet, base+"/publication", tokens[2], nil, http.StatusOK)
				require.NoError(t, common.Unmarshal(raw, &preview))
				assert.True(t, preview.RequiresFilterPublication)
				require.NotNil(t, preview.LinkedFilter)
				assert.Equal(t, privateFilter.ID, preview.LinkedFilter.ID)
				assert.Equal(t, users[0].Username, preview.Plan.OwnerUsername)
				assert.NotContains(t, string(raw), "content")
				request(http.MethodPost, base+"/publish", tokens[2], input, http.StatusBadRequest)
				input.PublishFilter = true
				input.ExpectedVersion++
				request(http.MethodPost, base+"/publish", tokens[2], input, http.StatusConflict)
				input.ExpectedVersion--
				input.ExpectedFilterVersion++
				request(http.MethodPost, base+"/publish", tokens[2], input, http.StatusConflict)
				input.ExpectedFilterVersion--
				for _, plan := range []*service.BelloBuddyPlanDetail{privateChat, privateFilter} {
					var stored model.BelloBuddyPlan
					require.NoError(t, db.First(&stored, plan.ID).Error)
					assert.Equal(t, "private", stored.Visibility)
					assert.Equal(t, plan.Version, stored.Version)
				}
				account := model.BelloBuddyAccount{UserID: users[0].Id, AccountKey: "publication-test", AccountHash: model.BelloBuddyIdentityHash("publication-test"), Platform: "boss", Version: 1}
				require.NoError(t, db.Create(&account).Error)
				job := model.BelloBuddyJob{AccountID: account.ID, JobID: "publication-job", JobHash: model.BelloBuddyIdentityHash("publication-job"), Online: true, FilterMode: "plan", FilterPlanID: privateFilter.ID, CommunicationMode: "plan", CommunicationID: privateChat.ID, Version: 7}
				require.NoError(t, db.Create(&job).Error)
				defer func() {
					require.NoError(t, db.Delete(&job).Error)
					require.NoError(t, db.Delete(&account).Error)
				}()
				var result service.BelloBuddyPlanPublication
				require.NoError(t, common.Unmarshal(request(http.MethodPost, base+"/publish", tokens[2], input, http.StatusOK), &result))
				assert.NotEqual(t, privateChat.ID, result.Plan.ID)
				assert.NotEqual(t, privateFilter.ID, result.LinkedFilter.ID)
				assert.Equal(t, privateChat.ID, result.SourcePlanID)
				assert.Equal(t, result.LinkedFilter.ID, result.Plan.FilterPlanID)
				defer func() {
					require.NoError(t, db.Unscoped().Where("id IN ?", []int{result.Plan.ID, result.LinkedFilter.ID}).Delete(&model.BelloBuddyPlan{}).Error)
				}()
				assert.Equal(t, users[0].Id, result.PreviousOwnerID)
				assert.Equal(t, users[0].Id, result.PreviousFilterOwnerID)
				assert.Positive(t, result.PublishedAt)
				for _, plan := range []*service.BelloBuddyPlanDetail{privateChat, privateFilter} {
					var stored model.BelloBuddyPlan
					require.NoError(t, db.First(&stored, plan.ID).Error)
					assert.Equal(t, "private", stored.Visibility)
					assert.Equal(t, plan.OwnerID, stored.OwnerID)
					assert.Equal(t, plan.Version, stored.Version)
					assert.Equal(t, string(plan.Content), stored.Content, "原私有方案逐字完整保留")
					var before, after map[string]common.RawMessage
					require.NoError(t, common.Unmarshal(plan.Content, &before))
					require.NoError(t, common.UnmarshalJsonStr(stored.Content, &after))
					delete(before, "visibility")
					delete(after, "visibility")
					assert.Equal(t, before, after, "除公开标记外保留全部原始业务字段和大整数")
					request(http.MethodGet, fmt.Sprintf("/plans/%d", plan.ID), tokens[1], nil, http.StatusNotFound)
				}
				for _, plan := range []*service.BelloBuddyAdminPlan{result.Plan, result.LinkedFilter} {
					assert.Equal(t, "public", plan.Visibility)
					assert.Zero(t, plan.OwnerID)
					assert.EqualValues(t, 1, plan.Version)
					request(http.MethodGet, fmt.Sprintf("/plans/%d", plan.ID), tokens[1], nil, http.StatusOK)
				}
				var sameJob model.BelloBuddyJob
				require.NoError(t, db.First(&sameJob, job.ID).Error)
				assert.Equal(t, job, sameJob, "公开不改变职位绑定、配置或版本")
				var repeated service.BelloBuddyPlanPublication
				var countBefore, countAfter int64
				require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Count(&countBefore).Error)
				require.NoError(t, common.Unmarshal(request(http.MethodPost, base+"/publish", tokens[2], input, http.StatusOK), &repeated))
				require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Count(&countAfter).Error)
				assert.Equal(t, result.Plan.ID, repeated.Plan.ID)
				assert.Equal(t, countBefore, countAfter, "重试不重复生成公有副本")
				chatInput.ExpectedVersion = privateChat.Version
				request(http.MethodPut, fmt.Sprintf("/plans/%d", privateChat.ID), tokens[0], chatInput, http.StatusOK)
				chatInput.ExpectedVersion = 0
				var audit model.AuditLog
				require.NoError(t, db.Where("action = ? AND user_id = ?", "bellobuddy.plan.publish", users[2].Id).Order("id DESC").First(&audit).Error)
				require.NotNil(t, audit.Other.Op)
				auditJSON, err := common.Marshal(audit.Other)
				require.NoError(t, err)
				assert.Contains(t, string(auditJSON), `"previous_owner_id":`+strconv.Itoa(users[0].Id))
				assert.Contains(t, string(auditJSON), `"published_filter":true`)
				assert.NotContains(t, string(auditJSON), "content")
				// A standalone disabled filter stays disabled; no dependency confirmation is needed.
				disabled := false
				disabledInput := filter
				disabledInput.Enabled = &disabled
				disabledInput.Content = common.RawMessage(strings.Replace(string(filter.Content), `"disabled":false`, `"disabled":true`, 1))
				standalone, err := service.SaveBelloBuddyPlan(users[0].Id, 0, false, disabledInput)
				require.NoError(t, err)
				defer func() { require.NoError(t, db.Unscoped().Delete(&model.BelloBuddyPlan{}, standalone.ID).Error) }()
				var single service.BelloBuddyPlanPublication
				require.NoError(t, common.Unmarshal(request(http.MethodPost, fmt.Sprintf("/admin/plans/%d/publish", standalone.ID), tokens[2], service.BelloBuddyPlanPublicationInput{ExpectedVersion: standalone.Version}, http.StatusOK), &single))
				assert.False(t, single.Plan.Enabled)
				assert.Equal(t, "public", single.Plan.Visibility)
				assert.Nil(t, single.LinkedFilter)
				assert.NotEqual(t, standalone.ID, single.Plan.ID)
				defer func() { require.NoError(t, db.Unscoped().Delete(&model.BelloBuddyPlan{}, single.Plan.ID).Error) }()
				// Invalid parent content rolls back the linked filter publication as well.
				rollbackFilter, err := service.SaveBelloBuddyPlan(users[0].Id, 0, false, filter)
				require.NoError(t, err)
				chatInput.FilterPlanID = rollbackFilter.ID
				rollbackChat, err := service.SaveBelloBuddyPlan(users[0].Id, 0, false, chatInput)
				require.NoError(t, err)
				defer func() {
					require.NoError(t, db.Unscoped().Where("id IN ?", []int{rollbackChat.ID, rollbackFilter.ID}).Delete(&model.BelloBuddyPlan{}).Error)
				}()
				var invalidContent map[string]common.RawMessage
				require.NoError(t, common.Unmarshal(rollbackChat.Content, &invalidContent))
				invalidContent["disabled"] = common.RawMessage(`true`)
				invalidJSON, err := common.Marshal(invalidContent)
				require.NoError(t, err)
				require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Where("id = ?", rollbackChat.ID).Update("content", string(invalidJSON)).Error)
				require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Count(&countBefore).Error)
				request(http.MethodPost, fmt.Sprintf("/admin/plans/%d/publish", rollbackChat.ID), tokens[2], service.BelloBuddyPlanPublicationInput{ExpectedVersion: rollbackChat.Version, ExpectedFilterVersion: rollbackFilter.Version, PublishFilter: true}, http.StatusBadRequest)
				require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Count(&countAfter).Error)
				assert.Equal(t, countBefore, countAfter, "主方案验证失败时关联公有副本一起回滚")
				for _, id := range []int{rollbackChat.ID, rollbackFilter.ID} {
					var stored model.BelloBuddyPlan
					require.NoError(t, db.First(&stored, id).Error)
					assert.Equal(t, "private", stored.Visibility)
					assert.EqualValues(t, 1, stored.Version)
				}
			})
			syncInput := service.BelloBuddySyncInput{DisplayName: "招聘账号", Jobs: []service.BelloBuddyJobInput{{JobID: "Job", Name: "售后主管", Online: &enabled}, {JobID: "job", Name: "另一个职位", Online: &enabled}}}
			var synced service.BelloBuddyJobsConfig
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/accounts/Account/jobs/sync", tokens[0], syncInput, http.StatusOK), &synced))
			require.Len(t, synced.Jobs, 2)
			t.Run("相同职位同步保留版本及配置", func(t *testing.T) {
				input := service.BelloBuddySyncInput{DisplayName: "同步回归账号", Jobs: []service.BelloBuddyJobInput{{JobID: "same", Name: "售后岗位", City: "郑州", Online: &enabled}}}
				var initial, repeated service.BelloBuddyJobsConfig
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/accounts/sync-regression/jobs/sync", tokens[0], input, http.StatusOK), &initial))
				configured := service.BelloBuddyJobConfigInput{JobID: "same", ExpectedVersion: 1, FilterMode: "pass_all", CommunicationMode: "jump", GreetingLimit: &limit}
				request(http.MethodPut, "/accounts/sync-regression/jobs/same/config", tokens[0], configured, http.StatusOK)
				require.NoError(t, common.Unmarshal(request(http.MethodGet, "/accounts/sync-regression/jobs/config", tokens[0], nil, http.StatusOK), &initial))
				input.DisplayName = "更新账号展示名"
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/accounts/sync-regression/jobs/sync", tokens[0], input, http.StatusOK), &repeated))
				assert.Equal(t, initial.Jobs, repeated.Jobs, "相同职位不推进版本、不抹掉人工配置")
				assert.Equal(t, input.DisplayName, repeated.Account.DisplayName)
				input.Jobs[0].City = "上海"
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/accounts/sync-regression/jobs/sync", tokens[0], input, http.StatusOK), &repeated))
				assert.Equal(t, initial.Jobs[0].Version+1, repeated.Jobs[0].Version, "真实资料变化继续推进版本")
				assert.Equal(t, "上海", repeated.Jobs[0].City)
				offline := false
				input.Jobs[0].Online = &offline
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/accounts/sync-regression/jobs/sync", tokens[0], input, http.StatusOK), &repeated))
				assert.Equal(t, "skip_all", repeated.Jobs[0].FilterMode)
				assert.Zero(t, repeated.Jobs[0].FilterPlanID)
				assert.Zero(t, repeated.Jobs[0].GreetingLimit)
				initial = repeated
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/accounts/sync-regression/jobs/sync", tokens[0], input, http.StatusOK), &repeated))
				assert.Equal(t, initial.Jobs, repeated.Jobs, "重复下线保留已完成的清理及版本")
			})

			assert.EqualValues(t, 2, synced.Account.Version)
			request(http.MethodGet, "/accounts/Account/jobs/config", tokens[1], nil, http.StatusNotFound)
			runtime := service.BelloBuddyRuntimeInput{JobIDs: []string{"Job"}, RunnerVersion: "test-1", SchemaVersion: 1}
			request(http.MethodPost, "/accounts/Account/runtime-config", tokens[0], runtime, http.StatusConflict)
			selection := service.BelloBuddyJobConfigInput{JobID: "Job", ExpectedVersion: 1, FilterMode: "skip_all", CommunicationMode: "plan", CommunicationID: chat.ID, GreetingLimit: &limit}
			request(http.MethodPut, "/accounts/Account/jobs/Job/config", tokens[0], selection, http.StatusOK)
			var snapshot service.BelloBuddyRuntimeConfig
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/accounts/Account/runtime-config", tokens[0], runtime, http.StatusOK), &snapshot))
			require.Len(t, snapshot.Plans, 2, "特殊打招呼模式仍需解析沟通关联筛选")
			assert.Equal(t, 0, snapshot.Jobs[0].GreetingLimit)
			assert.Equal(t, "BOT_NOT_CONFIGURED", snapshot.Jobs[0].BotStatus)
			assert.Equal(t, "legacy-filter", snapshot.PlanAliases[private.ID])
			assert.Equal(t, "legacy-chat", snapshot.PlanAliases[chat.ID])
			// 数据库存量关联被破坏时也要拒绝启动，不只依赖保存时校验。
			require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Where("id = ?", chat.ID).Update("filter_plan_id", actualFilterID).Error)
			request(http.MethodPost, "/accounts/Account/runtime-config", tokens[0], runtime, http.StatusConflict)
			require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Where("id = ?", chat.ID).Update("filter_plan_id", private.ID).Error)
			selection.ExpectedVersion, selection.FilterMode, selection.CommunicationMode, selection.CommunicationID = 2, "pass_all", "jump", 0
			invalid := selection
			invalid.JobID, invalid.ExpectedVersion, invalid.FilterMode, invalid.FilterPlanID = "job", 1, "plan", private.ID
			invalid.CommunicationMode = "unknown"
			request(http.MethodPut, "/accounts/Account/jobs/config/batch", tokens[0], map[string]any{"jobs": []service.BelloBuddyJobConfigInput{selection, invalid}}, http.StatusBadRequest)
			var after service.BelloBuddyJobsConfig
			require.NoError(t, common.Unmarshal(request(http.MethodGet, "/accounts/Account/jobs/config", tokens[0], nil, http.StatusOK), &after))
			assert.EqualValues(t, 2, after.Jobs[0].Version)
			assert.EqualValues(t, 3, after.Account.Version, "失败事务不得推进账号版本")
			request(http.MethodPut, "/accounts/Account/jobs/Job/config", tokens[0], selection, http.StatusOK)
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/accounts/Account/runtime-config", tokens[0], runtime, http.StatusOK), &snapshot))
			assert.Empty(t, snapshot.Plans, "特殊模式不生成空壳方案")
			assert.Equal(t, "pass_all", snapshot.Jobs[0].FilterMode)
			assert.Equal(t, "jump", snapshot.Jobs[0].CommunicationMode)
			request(http.MethodPost, "/accounts/Account/runtime-config", tokens[1], runtime, http.StatusNotFound)
			invalid = selection
			invalid.JobID, invalid.ExpectedVersion, invalid.FilterMode, invalid.FilterPlanID = "job", 1, "plan", private.ID
			request(http.MethodPost, "/accounts/Account/jobs/sync", tokens[1], syncInput, http.StatusOK)
			request(http.MethodPut, "/accounts/Account/jobs/job/config", tokens[1], invalid, http.StatusNotFound)
			// 私人方案禁用后保留绑定，下一次启动拒绝；不变成默认通过。
			selection.ExpectedVersion, selection.FilterMode, selection.FilterPlanID = 3, "plan", private.ID
			request(http.MethodPut, "/accounts/Account/jobs/Job/config", tokens[0], selection, http.StatusOK)
			publicSelection := selection
			publicSelection.JobID, publicSelection.ExpectedVersion, publicSelection.FilterPlanID = "job", 1, public.ID
			request(http.MethodPut, "/accounts/Account/jobs/job/config", tokens[0], publicSelection, http.StatusOK)
			bothJobs := runtime
			bothJobs.JobIDs = []string{"Job", "job"}
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/accounts/Account/runtime-config", tokens[0], bothJobs, http.StatusOK), &snapshot))
			require.Len(t, snapshot.Plans, 2, "旧正文 ID 相同的副本仍按服务端 ID 独立解析")
			assert.Equal(t, "legacy-filter", snapshot.PlanAliases[private.ID])
			assert.Equal(t, "legacy-filter", snapshot.PlanAliases[public.ID])
			disabled := false
			filter.Enabled, filter.ExpectedVersion = &disabled, 2
			filter.Content = common.RawMessage(strings.Replace(string(filter.Content), `"disabled":false`, `"disabled":true`, 1))
			request(http.MethodPut, privatePath, tokens[0], filter, http.StatusOK)
			request(http.MethodPost, "/accounts/Account/runtime-config", tokens[0], runtime, http.StatusConflict)
			require.NoError(t, db.AutoMigrate(tables...))
			var saved model.BelloBuddyPlan
			require.NoError(t, db.First(&saved, private.ID).Error)
			assert.Equal(t, string(filter.Content), saved.Content)
			var account model.BelloBuddyAccount
			require.NoError(t, db.Where("user_id = ?", users[0].Id).First(&account).Error)
			duplicate := account
			duplicate.ID = 0
			assert.Error(t, db.Create(&duplicate).Error, "重复迁移必须保留账号唯一性")
			var job model.BelloBuddyJob
			require.NoError(t, db.Where("account_id = ?", account.ID).First(&job).Error)
			job.ID = 0
			assert.Error(t, db.Create(&job).Error, "重复迁移必须保留职位唯一性")
			// 同用户大小写不同账号也保持隔离。
			request(http.MethodPost, "/accounts/account/jobs/sync", tokens[0], syncInput, http.StatusOK)
			// 首批有效方案按来源导入，沟通旧引用映射到服务端筛选 ID。
			importInput := service.BelloBuddyPlanImportInput{Namespace: "bellobuddy-local-v1"}
			for _, file := range []string{"communication-after-sales-1.json", "communication-after-sales-2.json", "filter-after-sales.json"} {
				raw, err := os.ReadFile(filepath.Join("testdata", "bellobuddy", file))
				require.NoError(t, err)
				var metadata struct {
					ID         string `json:"id"`
					Name       string `json:"name"`
					SchemeName string `json:"scheme_name"`
					FilterDef  *struct {
						ID string `json:"id"`
					} `json:"filter_def"`
				}
				require.NoError(t, common.Unmarshal(raw, &metadata))
				item := service.BelloBuddyPlanImportItem{BelloBuddyPlanInput: service.BelloBuddyPlanInput{Kind: "filter", Name: metadata.Name, Enabled: &enabled, SchemaVersion: 1, Content: raw}, SourceID: metadata.ID}
				if metadata.SchemeName != "" {
					item.Kind, item.Name = "communication", metadata.SchemeName
				}
				if metadata.FilterDef != nil {
					item.FilterSourceID = metadata.FilterDef.ID
				}
				importInput.Plans = append(importInput.Plans, item)
			}
			request(http.MethodPost, "/admin/plans/import", tokens[0], importInput, http.StatusForbidden)
			request(http.MethodPost, "/admin/plans/import", patRaw, importInput, http.StatusForbidden)
			var firstImport []service.BelloBuddyPlanImportResult
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/admin/plans/import", tokens[2], importInput, http.StatusOK), &firstImport))
			require.Len(t, firstImport, 3)
			assert.Equal(t, "filter", firstImport[0].Kind)
			for _, imported := range firstImport {
				assert.True(t, imported.Created)
				var detail service.BelloBuddyPlanDetail
				require.NoError(t, common.Unmarshal(request(http.MethodGet, fmt.Sprintf("/plans/%d", imported.PlanID), tokens[1], nil, http.StatusOK), &detail))
				for _, source := range importInput.Plans {
					if source.SourceID == imported.SourceID {
						expected, err := common.Marshal(source.Content)
						require.NoError(t, err)
						assert.Equal(t, string(expected), string(detail.Content), "导入须保留完整正文 %s", source.SourceID)
					}
				}
				t.Logf("真实方案映射：%s %s → id=%d/version=%d", imported.Kind, imported.SourceID, imported.PlanID, imported.Version)
			}
			var importedChat service.BelloBuddyPlanDetail
			require.NoError(t, common.Unmarshal(request(http.MethodGet, fmt.Sprintf("/plans/%d", firstImport[1].PlanID), tokens[1], nil, http.StatusOK), &importedChat))
			assert.Equal(t, firstImport[0].PlanID, importedChat.FilterPlanID)
			// 管理员禁用及编辑后再次导入，仅返回原映射和当前版本。
			originalFilter := importInput.Plans[2].BelloBuddyPlanInput
			originalFilter.Enabled, originalFilter.ExpectedVersion = &disabled, firstImport[0].Version
			originalFilter.Content = common.RawMessage(strings.Replace(string(originalFilter.Content), `"disabled": false`, `"disabled": true`, 1))
			request(http.MethodPut, fmt.Sprintf("/admin/plans/%d", firstImport[0].PlanID), tokens[2], originalFilter, http.StatusOK)
			var repeated []service.BelloBuddyPlanImportResult
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/admin/plans/import", tokens[2], importInput, http.StatusOK), &repeated))
			require.Len(t, repeated, 3)
			for i, imported := range repeated {
				assert.False(t, imported.Created)
				assert.Equal(t, firstImport[i].PlanID, imported.PlanID)
			}
			assert.EqualValues(t, 2, repeated[0].Version)
			var edited model.BelloBuddyPlan
			require.NoError(t, db.First(&edited, repeated[0].PlanID).Error)
			assert.False(t, edited.Enabled)
			assert.JSONEq(t, string(originalFilter.Content), edited.Content)
			changedSource := importInput
			changedSource.Plans = append([]service.BelloBuddyPlanImportItem(nil), importInput.Plans...)
			changedSource.Plans[2].Name = "不同来源内容"
			request(http.MethodPost, "/admin/plans/import", tokens[2], changedSource, http.StatusConflict)
			var beforeImportPlans, beforeImportSources int64
			require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Count(&beforeImportPlans).Error)
			require.NoError(t, db.Model(&model.BelloBuddyPlanSource{}).Count(&beforeImportSources).Error)
			brokenImport := importInput
			brokenImport.Namespace, brokenImport.Plans = "broken-source", importInput.Plans[1:]
			// 售后方案 2 无关联；改变为不存在的关联，整批导入应回滚。
			brokenImport.Plans = append([]service.BelloBuddyPlanImportItem(nil), brokenImport.Plans...)
			brokenImport.Plans[0].FilterSourceID = "missing-filter"
			var brokenBody map[string]common.RawMessage
			require.NoError(t, common.Unmarshal(brokenImport.Plans[0].Content, &brokenBody))
			brokenBody["filter_def"] = common.RawMessage(`{"id":"missing-filter"}`)
			brokenRaw, err := common.Marshal(brokenBody)
			require.NoError(t, err)
			brokenImport.Plans[0].Content = brokenRaw
			request(http.MethodPost, "/admin/plans/import", tokens[2], brokenImport, http.StatusNotFound)
			var afterImportPlans, afterImportSources int64
			require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Count(&afterImportPlans).Error)
			require.NoError(t, db.Model(&model.BelloBuddyPlanSource{}).Count(&afterImportSources).Error)
			assert.Equal(t, beforeImportPlans, afterImportPlans)
			assert.Equal(t, beforeImportSources, afterImportSources)
			// 同一来源的筛选方案已被管理员改为其他旧 ID，后续新增沟通来源不能误连。
			inconsistentImport := importInput
			inconsistentImport.Namespace = "inconsistent-filter-reference"
			inconsistentImport.Plans = []service.BelloBuddyPlanImportItem{importInput.Plans[2]}
			var inconsistent []service.BelloBuddyPlanImportResult
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/admin/plans/import", tokens[2], inconsistentImport, http.StatusOK), &inconsistent))
			require.NoError(t, db.Model(&model.BelloBuddyPlan{}).Where("id = ?", inconsistent[0].PlanID).Update("content", strings.Replace(string(importInput.Plans[2].Content), inconsistent[0].SourceID, "changed-legacy-id", 1)).Error)
			inconsistentImport.Plans = []service.BelloBuddyPlanImportItem{importInput.Plans[0]}
			request(http.MethodPost, "/admin/plans/import", tokens[2], inconsistentImport, http.StatusBadRequest)
			var rejectedSourceCount int64
			require.NoError(t, db.Model(&model.BelloBuddyPlanSource{}).Where("namespace = ?", inconsistentImport.Namespace).Count(&rejectedSourceCount).Error)
			assert.EqualValues(t, 1, rejectedSourceCount, "关联不一致不应遗留导入来源占位")
			if sourceRoot := os.Getenv("BELLOBUDDY_P2_SOURCE_ROOT"); sourceRoot != "" {
				t.Run("真实来源CLI导入", func(t *testing.T) {
					server := httptest.NewServer(engine)
					defer server.Close()
					mappingPath := filepath.Join(t.TempDir(), "mapping.json")
					for run := range 2 {
						command := exec.Command("node", "../tools/bellobuddy/import-plans.mjs", "--source-root", sourceRoot, "--base-url", server.URL, "--namespace", "p2-registered-live-source", "--mapping-output", mappingPath, "--apply")
						command.Env = append(os.Environ(), "DPIN_ACCESS_TOKEN="+tokens[2])
						output, err := command.CombinedOutput()
						require.NoError(t, err, "%s", output)
						var mapping struct {
							Plans []service.BelloBuddyPlanImportResult `json:"plans"`
						}
						require.NoError(t, common.Unmarshal(output, &mapping))
						require.Len(t, mapping.Plans, 3)
						stored, err := os.ReadFile(mappingPath)
						require.NoError(t, err)
						assert.Equal(t, string(output), string(stored))
						assert.NotContains(t, string(stored), tokens[2])
						for _, entry := range mapping.Plans {
							assert.Equal(t, run == 0, entry.Created)
							var detail model.BelloBuddyPlan
							require.NoError(t, db.First(&detail, entry.PlanID).Error)
							for _, fixture := range importInput.Plans {
								if fixture.SourceID == entry.SourceID {
									expected, err := common.Marshal(fixture.Content)
									require.NoError(t, err)
									assert.Equal(t, string(expected), detail.Content, "实际来源与完整基准正文一致")
								}
							}
							t.Logf("实际来源CLI，第%d次：%s %s → id=%d/version=%d，新增=%t", run+1, entry.Kind, entry.SourceID, entry.PlanID, entry.Version, entry.Created)
						}
					}
				})
			}
			require.NoError(t, db.AutoMigrate(tables...))
			var preserved model.BelloBuddyPlanSource
			require.NoError(t, db.Where("plan_id = ?", firstImport[0].PlanID).First(&preserved).Error)
			assert.Equal(t, importInput.Namespace, preserved.Namespace)
			preserved.ID = 0
			assert.Error(t, db.Create(&preserved).Error, "来源唯一约束在重复迁移后仍有效")
			// 同名职位必须由管理员逐项确认映射；跨用户共用机器人，不自动绑定其余同名职位。
			channel := model.Channel{Type: constant.ChannelTypeMaxKB, Key: "test-upstream-secret", Status: common.ChannelStatusEnabled, Name: "招聘机器人", Models: "recruitment-bot", Group: "default"}
			require.NoError(t, db.Create(&channel).Error)
			bindingInput := service.BelloBuddyBindingInput{SharedKey: "company-sales-support", Name: "共享售后岗位", ChannelID: channel.Id, Model: "recruitment-bot", Enabled: &enabled}
			request(http.MethodPost, "/admin/job-bindings", tokens[0], bindingInput, http.StatusForbidden)
			request(http.MethodPost, "/admin/job-bindings", patRaw, bindingInput, http.StatusForbidden)
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", channel.Id).Update("type", constant.ChannelTypeOpenAI).Error)
			request(http.MethodPost, "/admin/job-bindings", tokens[2], bindingInput, http.StatusBadRequest)
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", channel.Id).Update("type", constant.ChannelTypeMaxKB).Error)
			var binding model.BelloBuddyJobBinding
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/admin/job-bindings", tokens[2], bindingInput, http.StatusOK), &binding))
			request(http.MethodPost, "/admin/job-bindings", tokens[2], bindingInput, http.StatusConflict)
			mappedSync := service.BelloBuddySyncInput{DisplayName: "显式映射测试账号", Jobs: []service.BelloBuddyJobInput{{JobID: "target", Name: "映射测试岗位", City: "北京", Online: &enabled}, {JobID: "unconfirmed", Name: "映射测试岗位", City: "北京", Online: &enabled}}}
			mappedConfig := service.BelloBuddyJobConfigInput{ExpectedVersion: 1, FilterMode: "pass_all", CommunicationMode: "jump", GreetingLimit: &limit}
			for _, token := range tokens[:2] {
				request(http.MethodPost, "/accounts/mapped-account/jobs/sync", token, mappedSync, http.StatusOK)
				for _, jobID := range []string{"target", "unconfirmed"} {
					mappedConfig.JobID = jobID
					request(http.MethodPut, "/accounts/mapped-account/jobs/"+jobID+"/config", token, mappedConfig, http.StatusOK)
				}
			}
			candidatePath := "/admin/job-bindings/candidates?name=映射测试岗位&city=北京&unbound=true"
			request(http.MethodGet, candidatePath, tokens[0], nil, http.StatusForbidden)
			var candidates struct {
				Items []service.BelloBuddyJobCandidate `json:"items"`
				Total int                              `json:"total"`
			}
			require.NoError(t, common.Unmarshal(request(http.MethodGet, candidatePath, tokens[2], nil, http.StatusOK), &candidates))
			require.Len(t, candidates.Items, 4)
			mapping := service.BelloBuddyBindingJobsInput{ExpectedVersion: binding.Version}
			for _, candidate := range candidates.Items {
				assert.Equal(t, 0, candidate.BindingID)
				if candidate.JobID == "target" {
					mapping.Jobs = append(mapping.Jobs, service.BelloBuddyJobMappingInput{JobConfigID: candidate.JobConfigID, ExpectedVersion: candidate.Version})
				}
			}
			require.Len(t, mapping.Jobs, 2)
			mappingPath := fmt.Sprintf("/admin/job-bindings/%d/jobs", binding.ID)
			request(http.MethodPut, mappingPath, tokens[0], mapping, http.StatusForbidden)
			badMapping := mapping
			badMapping.Jobs = append([]service.BelloBuddyJobMappingInput(nil), mapping.Jobs...)
			badMapping.Jobs[1].ExpectedVersion++
			var beforeMapping service.BelloBuddyJobsConfig
			require.NoError(t, common.Unmarshal(request(http.MethodGet, "/accounts/mapped-account/jobs/config", tokens[0], nil, http.StatusOK), &beforeMapping))
			request(http.MethodPut, mappingPath, tokens[2], badMapping, http.StatusConflict)
			var afterMapping service.BelloBuddyJobsConfig
			require.NoError(t, common.Unmarshal(request(http.MethodGet, "/accounts/mapped-account/jobs/config", tokens[0], nil, http.StatusOK), &afterMapping))
			assert.Equal(t, beforeMapping, afterMapping, "任一职位版本冲突时跨用户映射全部回滚")
			request(http.MethodPut, mappingPath, tokens[2], mapping, http.StatusOK)
			request(http.MethodPut, mappingPath, tokens[2], mapping, http.StatusConflict)
			t.Run("管理员解绑与恢复", func(t *testing.T) {
				var originalJobs []model.BelloBuddyJob
				require.NoError(t, db.Where("binding_id = ?", binding.ID).Order("id").Find(&originalJobs).Error)
				require.Len(t, originalJobs, 2)
				var originalAccounts []model.BelloBuddyAccount
				require.NoError(t, db.Order("id").Find(&originalAccounts).Error)
				detach := service.BelloBuddyBindingJobsInput{Detach: true, ExpectedVersion: binding.Version}
				for _, job := range originalJobs {
					detach.Jobs = append(detach.Jobs, service.BelloBuddyJobMappingInput{JobConfigID: job.ID, ExpectedVersion: job.Version})
				}
				request(http.MethodPut, mappingPath, tokens[0], detach, http.StatusForbidden)
				request(http.MethodPut, mappingPath, patRaw, detach, http.StatusForbidden)
				stale := detach
				stale.Jobs = append([]service.BelloBuddyJobMappingInput(nil), detach.Jobs...)
				stale.Jobs[1].ExpectedVersion++
				request(http.MethodPut, mappingPath, tokens[2], stale, http.StatusConflict)
				var unbound model.BelloBuddyJob
				require.NoError(t, db.Where("job_id = ? AND binding_id = 0", "unconfirmed").First(&unbound).Error)
				mismatch := detach
				mismatch.Jobs = append([]service.BelloBuddyJobMappingInput(nil), detach.Jobs[:1]...)
				mismatch.Jobs = append(mismatch.Jobs, service.BelloBuddyJobMappingInput{JobConfigID: unbound.ID, ExpectedVersion: unbound.Version})
				request(http.MethodPut, mappingPath, tokens[2], mismatch, http.StatusConflict)
				var unchangedJobs []model.BelloBuddyJob
				require.NoError(t, db.Where("binding_id = ?", binding.ID).Order("id").Find(&unchangedJobs).Error)
				assert.Equal(t, originalJobs, unchangedJobs, "部分职位冲突时解绑整体回滚")
				var unchangedAccounts []model.BelloBuddyAccount
				require.NoError(t, db.Order("id").Find(&unchangedAccounts).Error)
				assert.Equal(t, originalAccounts, unchangedAccounts, "失败解绑不推进账号版本")
				request(http.MethodPut, mappingPath, tokens[2], detach, http.StatusOK)
				request(http.MethodPut, mappingPath, tokens[2], detach, http.StatusConflict)
				restore := service.BelloBuddyBindingJobsInput{ExpectedVersion: binding.Version}
				for _, before := range originalJobs {
					var after model.BelloBuddyJob
					require.NoError(t, db.First(&after, before.ID).Error)
					assert.Zero(t, after.BindingID)
					assert.Equal(t, before.Version+1, after.Version)
					after.BindingID, after.Version, after.UpdatedAt = before.BindingID, before.Version, before.UpdatedAt
					assert.Equal(t, before, after, "解绑保留全部职位业务配置")
					restore.Jobs = append(restore.Jobs, service.BelloBuddyJobMappingInput{JobConfigID: before.ID, ExpectedVersion: before.Version + 1})
				}
				var updatedAccounts []model.BelloBuddyAccount
				require.NoError(t, db.Order("id").Find(&updatedAccounts).Error)
				for i, before := range originalAccounts {
					mapped := false
					for _, job := range originalJobs {
						mapped = mapped || job.AccountID == before.ID
					}
					if mapped {
						assert.Equal(t, before.Version+1, updatedAccounts[i].Version)
					} else {
						assert.Equal(t, before, updatedAccounts[i])
					}
				}
				var untouched model.BelloBuddyJob
				require.NoError(t, db.First(&untouched, unbound.ID).Error)
				assert.Equal(t, unbound, untouched, "未确认职位保持不变")
				request(http.MethodPut, mappingPath, tokens[2], restore, http.StatusOK)
			})
			mappedRuntime := service.BelloBuddyRuntimeInput{JobIDs: []string{"target", "unconfirmed"}, RunnerVersion: "test-1", SchemaVersion: 1}
			for _, token := range tokens[:2] {
				body := request(http.MethodPost, "/accounts/mapped-account/runtime-config", token, mappedRuntime, http.StatusOK)
				assert.NotContains(t, string(body), "channel_id")
				assert.NotContains(t, string(body), "test-upstream-secret")
				require.NoError(t, common.Unmarshal(body, &snapshot))
				require.Len(t, snapshot.Jobs, 2)
				for _, configured := range snapshot.Jobs {
					if configured.JobID == "target" {
						assert.Equal(t, "BOT_CONFIGURED", configured.BotStatus)
						assert.Equal(t, binding.Version, configured.BotBindingVersion)
					} else {
						assert.Equal(t, "BOT_NOT_CONFIGURED", configured.BotStatus)
					}
				}
			}
			bindingInput.Enabled, bindingInput.ExpectedVersion = &disabled, binding.Version
			bindingPath := fmt.Sprintf("/admin/job-bindings/%d", binding.ID)
			require.NoError(t, common.Unmarshal(request(http.MethodPut, bindingPath, tokens[2], bindingInput, http.StatusOK), &binding))
			request(http.MethodPut, mappingPath, tokens[2], mapping, http.StatusConflict)
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/accounts/mapped-account/runtime-config", tokens[0], mappedRuntime, http.StatusOK), &snapshot))
			assert.Equal(t, "BOT_NOT_CONFIGURED", snapshot.Jobs[0].BotStatus, "机器人未配置不阻止本地流程启动")
			assert.EqualValues(t, 2, snapshot.Jobs[0].BotBindingVersion)
			bindingInput.Enabled, bindingInput.ExpectedVersion = &enabled, binding.Version
			request(http.MethodPut, bindingPath, tokens[2], bindingInput, http.StatusOK)
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", channel.Id).Update("type", constant.ChannelTypeOpenAI).Error)
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/accounts/mapped-account/runtime-config", tokens[0], mappedRuntime, http.StatusOK), &snapshot))
			assert.Equal(t, "BOT_UNAVAILABLE", snapshot.Jobs[0].BotStatus, "渠道类型改变不能把普通模型误当作岗位机器人")
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", channel.Id).Update("type", constant.ChannelTypeMaxKB).Error)
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", channel.Id).Update("status", common.ChannelStatusManuallyDisabled).Error)
			require.NoError(t, common.Unmarshal(request(http.MethodPost, "/accounts/mapped-account/runtime-config", tokens[0], mappedRuntime, http.StatusOK), &snapshot))
			assert.Equal(t, "BOT_UNAVAILABLE", snapshot.Jobs[0].BotStatus)
			require.NoError(t, db.AutoMigrate(tables...))
			var preservedBinding model.BelloBuddyJobBinding
			require.NoError(t, db.First(&preservedBinding, binding.ID).Error)
			assert.EqualValues(t, 3, preservedBinding.Version)
			preservedBinding.ID = 0
			assert.Error(t, db.Create(&preservedBinding).Error, "重复迁移保留共享岗位唯一性")
			t.Run("方案删除权限与历史保留", func(t *testing.T) {
				input := service.BelloBuddyPlanInput{Kind: "filter", Name: "删除权限回归", Enabled: &enabled, SchemaVersion: 1, Content: common.RawMessage(`{"id":"delete-access-test","name":"删除权限回归","schema_defs":["FilterDef"],"any_fails":[],"any_passes":[]}`)}
				own, err := service.SaveBelloBuddyPlan(users[0].Id, 0, false, input)
				require.NoError(t, err)
				path := fmt.Sprintf("/plans/%d", own.ID)
				adminPath := "/admin" + path
				payload := map[string]any{"expected_version": own.Version, "owner_id": users[1].Id}
				request(http.MethodDelete, path, "", payload, http.StatusUnauthorized)
				request(http.MethodDelete, path, patRaw, payload, http.StatusForbidden)
				request(http.MethodDelete, path, tokens[1], payload, http.StatusNotFound)
				request(http.MethodDelete, adminPath, tokens[0], payload, http.StatusForbidden)
				request(http.MethodDelete, adminPath, tokens[3], payload, http.StatusForbidden)
				request(http.MethodDelete, path, tokens[0], map[string]any{"expected_version": 0}, http.StatusBadRequest)
				request(http.MethodDelete, path, tokens[0], map[string]any{"expected_version": own.Version + 1}, http.StatusConflict)
				request(http.MethodDelete, path, tokens[0], payload, http.StatusOK)
				request(http.MethodGet, path, tokens[0], nil, http.StatusNotFound)
				request(http.MethodGet, adminPath, tokens[2], nil, http.StatusNotFound)
				input.ExpectedVersion = own.Version
				request(http.MethodPut, path, tokens[0], input, http.StatusNotFound)
				var historical model.BelloBuddyPlan
				require.NoError(t, db.Unscoped().First(&historical, own.ID).Error)
				assert.True(t, historical.DeletedAt.Valid)
				var audit model.AuditLog
				require.NoError(t, db.Where("action = ? AND user_id = ?", "bellobuddy.plan.delete", users[0].Id).Last(&audit).Error)
				assert.Contains(t, audit.Content, "bellobuddy.plan.delete")
				input.ExpectedVersion = 0
				for _, public := range []bool{false, true} {
					other, err := service.SaveBelloBuddyPlan(users[1].Id, 0, public, input)
					require.NoError(t, err)
					request(http.MethodDelete, fmt.Sprintf("/plans/%d", other.ID), tokens[0], map[string]any{"expected_version": other.Version}, http.StatusNotFound)
					request(http.MethodDelete, fmt.Sprintf("/admin/plans/%d", other.ID), tokens[2], map[string]any{"expected_version": other.Version}, http.StatusOK)
				}
				// Replaying the original source import must not resurrect a deleted plan.
				var filterSource service.BelloBuddyPlanImportItem
				for _, item := range importInput.Plans {
					if item.Kind == "filter" {
						filterSource = item
						break
					}
				}
				source := service.BelloBuddyPlanImportInput{Namespace: "delete-replay", Plans: []service.BelloBuddyPlanImportItem{filterSource}}
				var imported []service.BelloBuddyPlanImportResult
				require.NoError(t, common.Unmarshal(request(http.MethodPost, "/admin/plans/import", tokens[2], source, http.StatusOK), &imported))
				require.Len(t, imported, 1)
				request(http.MethodDelete, fmt.Sprintf("/admin/plans/%d", imported[0].PlanID), tokens[2], map[string]any{"expected_version": imported[0].Version}, http.StatusOK)
				request(http.MethodPost, "/admin/plans/import", tokens[2], source, http.StatusNotFound)
				request(http.MethodGet, fmt.Sprintf("/plans/%d", imported[0].PlanID), tokens[0], nil, http.StatusNotFound)
			})
			t.Run("用户态AI桥接", func(t *testing.T) {
				runBelloBuddyAIBridge(t, db, engine, users, tokens)
			})
			// 撤销会话后，持有原访问 Token 也无法获取方案。
			identity, _, err := service.ParseDashboardAccessToken(tokens[0])
			require.NoError(t, err)
			_, err = model.RevokeUserSession(users[0].Id, identity.SessionID, "test")
			require.NoError(t, err)
			request(http.MethodGet, privatePath, tokens[0], nil, http.StatusUnauthorized)
			request(http.MethodGet, "/capabilities", tokens[0], nil, http.StatusUnauthorized)
			request(http.MethodPost, "/ai/screen", tokens[0], nil, http.StatusUnauthorized)
			request(http.MethodPost, "/ai/reply", tokens[0], nil, http.StatusUnauthorized)
		})
	}
}

// 使用真实中继外的既有会话服务及控制器验证 Chromium Cookie 行为。
// /test/* 只存在于临时 httptest 服务器，不注册到应用路由。
func runBelloBuddyElectronAuthSpike(t *testing.T, db *gorm.DB, userID int) {
	t.Helper()
	oldSecure, oldTrusted := common.SessionCookieSecure, common.SessionCookieTrustedURLs
	t.Cleanup(func() {
		common.SessionCookieSecure, common.SessionCookieTrustedURLs = oldSecure, oldTrusted
	})
	script, err := filepath.Abs("../tools/bellobuddy/electron-auth-spike.cjs")
	require.NoError(t, err)
	for _, secure := range []bool{false, true} {
		t.Run(fmt.Sprintf("Secure=%t", secure), func(t *testing.T) {
			common.SessionCookieSecure, common.SessionCookieTrustedURLs = secure, nil
			gin.SetMode(gin.TestMode)
			engine := gin.New()
			engine.POST("/test/login", func(c *gin.Context) {
				bundle, err := service.CreateLoginSession(userID, "password", c.ClientIP(), c.Request.UserAgent())
				if err != nil {
					c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"success": false})
					return
				}
				service.WriteRefreshCookie(c, bundle.RefreshToken)
				c.JSON(http.StatusOK, gin.H{"success": true, "data": bundle})
			})
			engine.POST("/test/expire-grace", func(c *gin.Context) {
				result := db.Model(&model.UserSession{}).Where("sid = ? AND user_id = ?", c.GetHeader("X-Auth-Session"), userID).Update("previous_valid_until", time.Now().Unix()-1)
				if result.Error != nil || result.RowsAffected != 1 {
					c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"success": false})
					return
				}
				c.JSON(http.StatusOK, gin.H{"success": true})
			})
			var refreshCalls atomic.Int64
			var holdRefresh atomic.Bool
			refreshEntered, releaseRefresh := make(chan struct{}), make(chan struct{})
			engine.POST("/api/user/auth/refresh", middleware.SessionCookieOriginGuard(), func(c *gin.Context) {
				refreshCalls.Add(1)
				if holdRefresh.CompareAndSwap(true, false) {
					close(refreshEntered)
					select {
					case <-releaseRefresh:
					case <-c.Request.Context().Done():
						return
					}
				}
				controller.RefreshAuth(c)
			})
			engine.POST("/api/user/auth/logout", middleware.SessionCookieOriginGuard(), controller.AuthLogout)
			engine.GET("/api/user/self", middleware.UserAuth(), controller.GetSelf)
			engine.GET("/api/bellobuddy/spike", middleware.UserAuth(), middleware.BelloBuddySessionRequired(), func(c *gin.Context) {
				c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"user_id": c.GetInt("id")}})
			})
			engine.GET("/api/bellobuddy/spike/upstream", middleware.UserAuth(), middleware.BelloBuddySessionRequired(), func(c *gin.Context) {
				c.JSON(http.StatusUnauthorized, gin.H{"success": false, "code": "AI_UPSTREAM_REJECTED", "source": "upstream", "request_id": "spike-upstream"})
			})
			engine.GET("/api/bellobuddy/spike/quota", middleware.UserAuth(), middleware.BelloBuddySessionRequired(), func(c *gin.Context) {
				c.JSON(http.StatusForbidden, gin.H{"success": false, "code": "AI_QUOTA_EXHAUSTED", "source": "dpin", "request_id": "spike-quota"})
			})
			registerBelloBuddyRoutes(engine.Group("/api"))
			t.Cleanup(func() {
				require.NoError(t, db.Where("owner_id = ? AND name LIKE ?", userID, "__electron_plan_spike_%").Delete(&model.BelloBuddyPlan{}).Error)
			})
			engine.POST("/test/refresh-count", func(c *gin.Context) {
				c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"count": refreshCalls.Load()}})
			})
			engine.POST("/test/hold-refresh", func(c *gin.Context) {
				holdRefresh.Store(true)
				c.JSON(http.StatusOK, gin.H{"success": true})
			})
			engine.POST("/test/wait-refresh", func(c *gin.Context) {
				select {
				case <-refreshEntered:
					c.JSON(http.StatusOK, gin.H{"success": true})
				case <-c.Request.Context().Done():
				}
			})
			engine.POST("/test/release-refresh", func(c *gin.Context) {
				close(releaseRefresh)
				c.JSON(http.StatusOK, gin.H{"success": true})
			})
			var server *httptest.Server
			pin := ""
			if secure {
				server = httptest.NewTLSServer(engine)
				pin = fmt.Sprintf("%x", sha256.Sum256(server.Certificate().Raw))
			} else {
				server = httptest.NewServer(engine)
			}
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, os.Getenv("BELLOBUDDY_ELECTRON_BINARY"), script, server.URL, pin, t.TempDir())
			for _, entry := range os.Environ() {
				if !strings.HasPrefix(entry, "ELECTRON_RUN_AS_NODE=") {
					command.Env = append(command.Env, entry)
				}
			}
			output, err := command.CombinedOutput()
			require.NoError(t, err, "Electron 网络验证结果：%s", output)
			var result struct {
				Electron string   `json:"electron"`
				Protocol string   `json:"protocol"`
				Passed   []string `json:"passed"`
			}
			var found bool
			for line := range strings.SplitSeq(string(output), "\n") {
				if strings.HasPrefix(line, `{"electron":`) {
					require.NoError(t, common.UnmarshalJsonStr(line, &result))
					found = true
				}
			}
			require.True(t, found, "没有收到 Electron 的验证结果")
			assert.NotEmpty(t, result.Electron)
			assert.GreaterOrEqual(t, len(result.Passed), 16)
			t.Logf("Electron %s %s：%v", result.Electron, result.Protocol, result.Passed)
		})
	}
}

// 通过实际路由、原生中继和真实数据库保护授权、会话作用域及扣费/退款契约。
func runBelloBuddyAIBridge(t *testing.T, db *gorm.DB, engine *gin.Engine, users []model.User, sessions []string) {
	t.Helper()
	service.InitTokenEncoders()
	oldCount, oldTrust := constant.CountToken, operation_setting.GetQuotaSetting().TrustQuotaUSD
	constant.CountToken, operation_setting.GetQuotaSetting().TrustQuotaUSD = true, 0
	oldMemory, oldBatch, oldRetry := common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.RetryTimes
	oldRatio, oldCompletion := ratio_setting.ModelRatio2JSONString(), ratio_setting.CompletionRatio2JSONString()
	common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.RetryTimes = false, false, 2
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"gpt-6-luna":1,"bello-test-bot":1}`))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"gpt-6-luna":1,"bello-test-bot":1}`))
	t.Cleanup(func() {
		constant.CountToken, operation_setting.GetQuotaSetting().TrustQuotaUSD = oldCount, oldTrust
		common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.RetryTimes = oldMemory, oldBatch, oldRetry
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(oldRatio))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(oldCompletion))
	})
	service.InitHttpClient()
	oldLogDB, oldLogType := model.LOG_DB, common.LogDatabaseType()
	logDB, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "separate-consume-log.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.AuditLog{}))
	model.LOG_DB = logDB
	common.SetLogDatabaseType(common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		model.LOG_DB = oldLogDB
		common.SetLogDatabaseType(oldLogType)
		sqlLogDB, err := logDB.DB()
		require.NoError(t, err)
		require.NoError(t, sqlLogDB.Close())
	})
	for _, user := range users[:2] {
		require.NoError(t, db.Model(&model.User{}).Where("id = ?", user.Id).Updates(map[string]any{"quota": 1000000, "used_quota": 0, "setting": `{"billing_preference":"wallet_only"}`}).Error)
	}
	const appID = "00000000-0000-4000-8000-000000000001"
	const chatID = "00000000-0000-4000-8000-000000000002"
	var calls atomic.Int32
	var behavior atomic.Int32
	var reservationBefore atomic.Int64
	received := make(chan common.RawMessage, 32)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			w.WriteHeader(500)
			return
		}
		received <- body
		assert.Equal(t, "Bearer test-upstream-secret", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		if behavior.Load() != 0 {
			var reservedUser model.User
			if assert.NoError(t, db.First(&reservedUser, users[0].Id).Error) {
				assert.Less(t, reservedUser.Quota, int(reservationBefore.Load()), "请求已实际预扣，然后才能验证退款")
			}
		}
		if behavior.Load() == 2 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"test-upstream-secret","code":"upstream_denied"}}`)
			return
		}
		if status := behavior.Load(); status >= 100 {
			w.WriteHeader(int(status))
			_, _ = io.WriteString(w, `{"error":{"message":"synthetic provider failure","code":"provider_unavailable"}}`)
			return
		}
		if behavior.Load() == 8 {
			<-r.Context().Done()
			return
		}
		if r.URL.Path == "/v1/chat/completions" {
			content, finish := `{"answers":{"screen":"pass"}}`, "stop"
			if behavior.Load() == 6 {
				content = `{"answers":{"screen":"reject"}}`
			}
			if behavior.Load() == 4 {
				content = `{"answers":{"screen":"not-an-allowed-choice"}}`
			}
			if behavior.Load() == 5 {
				finish = "length"
			}
			_, _ = fmt.Fprintf(w, `{"model":"gpt-6-luna","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":%q}],"usage":{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15}}`, content, finish)
			return
		}
		assert.Equal(t, "/chat/api/"+appID+"/chat/completions", r.URL.Path)
		usage := `,"usage":{"prompt_tokens":20,"completion_tokens":5,"total_tokens":25,"usage_source":"upstream","cache_usage_source":"upstream","prompt_tokens_details":{"cached_tokens":0}}`
		if behavior.Load() == 1 {
			usage = ""
		}
		if behavior.Load() == 3 {
			usage = `,"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"usage_source":"upstream","cache_usage_source":"upstream","prompt_tokens_details":{"cached_tokens":0}}`
		}
		_, _ = io.WriteString(w, `{"dpin_scope":"`+r.Header.Get("X-DPIN-Scope")+`","id":"test-response","choices":[{"index":0,"chat_id":"`+chatID+`","message":{"role":"assistant","content":"测试建议文本"},"finish_reason":"stop"}]`+usage+`}`)
	}))
	t.Cleanup(upstream.Close)
	base, mapping := upstream.URL, `{"bello-test-bot":"`+appID+`"}`
	screen := model.Channel{Type: constant.ChannelTypeOpenAI, Key: "test-upstream-secret", Status: common.ChannelStatusEnabled, Name: "AI测试筛选", Models: service.BelloBuddyScreenModel, Group: "default", BaseURL: &base}
	reply := model.Channel{Type: constant.ChannelTypeMaxKB, Key: "test-upstream-secret", Status: common.ChannelStatusEnabled, Name: "AI测试岗位机器人", Models: "bello-test-bot", Group: "default", BaseURL: &base, ModelMapping: &mapping}
	for _, channel := range []*model.Channel{&screen, &reply} {
		require.NoError(t, db.Create(channel).Error)
		require.NoError(t, db.Create(&model.Ability{Group: "default", Model: channel.Models, ChannelId: channel.Id, Enabled: true}).Error)
	}
	wrong := model.Channel{Type: constant.ChannelTypeTypeSafe, Key: "wrong-key", Status: common.ChannelStatusEnabled, Name: "错误协议测试", Models: service.BelloBuddyScreenModel, Group: "default", BaseURL: &base}
	require.NoError(t, db.Create(&wrong).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "default", Model: wrong.Models, ChannelId: wrong.Id, Enabled: true, Priority: common.GetPointer(int64(1000))}).Error)
	filter := model.BelloBuddyPlan{Kind: "filter", Name: "AI桥接测试", Visibility: "public", Enabled: true, Content: `{"enable_ai_screening":true}`, SchemaVersion: 1, Version: 1}
	require.NoError(t, db.Create(&filter).Error)
	communication := model.BelloBuddyPlan{Kind: "communication", Name: "AI沟通测试", Visibility: "public", Enabled: true, Content: `{}`, FilterPlanID: filter.ID, SchemaVersion: 1, Version: 1}
	require.NoError(t, db.Create(&communication).Error)
	binding := model.BelloBuddyJobBinding{SharedKey: "ai-test-binding", KeyHash: model.BelloBuddyIdentityHash("ai-test-binding"), Name: "AI岗位", ChannelID: reply.Id, Model: reply.Models, Enabled: true, Version: 1}
	require.NoError(t, db.Create(&binding).Error)
	for _, user := range users[:2] {
		account := model.BelloBuddyAccount{UserID: user.Id, AccountKey: "ai-account", AccountHash: model.BelloBuddyIdentityHash("ai-account"), Platform: "boss", Version: 1}
		require.NoError(t, db.Create(&account).Error)
		for _, id := range []string{"ai-job", "ai-other-job"} {
			job := model.BelloBuddyJob{AccountID: account.ID, JobID: id, JobHash: model.BelloBuddyIdentityHash(id), Online: true, FilterMode: "plan", FilterPlanID: filter.ID, CommunicationMode: "plan", CommunicationID: communication.ID, BindingID: binding.ID, Version: 1}
			require.NoError(t, db.Create(&job).Error)
		}
	}
	invoke := func(path, session string, input service.BelloBuddyAIInput, status int, headers map[string]string) common.RawMessage {
		t.Helper()
		body, err := common.Marshal(input)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/bellobuddy/ai/"+path, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+session)
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
		assert.NotContains(t, w.Body.String(), "test-upstream-secret")
		assert.NotContains(t, w.Body.String(), chatID)
		return common.RawMessage(w.Body.Bytes())
	}
	// 能力列表按真实用户组与渠道协议计算，旧 JEV 渠道不能提供 GPT 精筛。
	capRequest := httptest.NewRequest(http.MethodGet, "/api/bellobuddy/capabilities", nil)
	capRequest.Header.Set("Authorization", "Bearer "+sessions[0])
	capResponse := httptest.NewRecorder()
	engine.ServeHTTP(capResponse, capRequest)
	require.Equal(t, 200, capResponse.Code)
	var caps struct {
		Data struct {
			Screen struct {
				Available bool     `json:"available"`
				Models    []string `json:"models"`
			} `json:"ai_screen"`
			Reply struct {
				Available bool     `json:"available"`
				Models    []string `json:"models"`
			} `json:"ai_reply"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(capResponse.Body.Bytes(), &caps))
	assert.True(t, caps.Data.Screen.Available)
	assert.Equal(t, []string{service.BelloBuddyScreenModel}, caps.Data.Screen.Models)
	assert.True(t, caps.Data.Reply.Available)
	assert.Equal(t, []string{reply.Models}, caps.Data.Reply.Models)
	input := service.BelloBuddyAIInput{AccountKey: "ai-account", JobID: "ai-job", JobVersion: 1, SchemaVersion: 1, CandidateID: "candidate-1", FilterPlanID: filter.ID, FilterVersion: 1, BindingVersion: 1}
	input.Request = common.RawMessage(`{"state":{"future_integer":9007199254740993,"history":[false,0,null]},"questions":{"screen":{"type":"choice","instructions":"依据当前方案筛选","criteria":{"pass":"符合","reject":"不符"},"future":{"zero":0}}},"answers":{}}`)
	invoke("screen", "local-only", input, 401, nil)
	invoke("screen", "nap_bellobuddy-personal-token-test", input, 403, nil)
	stale := input
	stale.JobVersion++
	invoke("screen", sessions[0], stale, 409, nil)
	result := invoke("screen", sessions[0], input, 200, map[string]string{"Sec-WebSocket-Protocol": "openai-insecure-api-key.attacker-key"})
	assert.Contains(t, string(result), `"screen":"pass"`)
	require.Len(t, received, 1)
	forwarded := <-received
	assert.Contains(t, string(forwarded), "9007199254740993")
	var gptRequest struct {
		Model    string
		Messages []struct{ Role, Content string }
	}
	require.NoError(t, common.Unmarshal(forwarded, &gptRequest))
	require.Len(t, gptRequest.Messages, 2)
	assert.Equal(t, service.BelloBuddyScreenModel, gptRequest.Model)
	assert.Contains(t, gptRequest.Messages[1].Content, `"future":{"zero":0}`)
	var owner model.User
	require.NoError(t, db.First(&owner, users[0].Id).Error)
	assert.Equal(t, 999985, owner.Quota)
	assert.Equal(t, 15, owner.UsedQuota)
	internal, err := model.GetOrCreateBelloBuddyRelayToken(users[0].Id)
	require.NoError(t, err)
	again, err := model.GetOrCreateBelloBuddyRelayToken(users[0].Id)
	require.NoError(t, err)
	assert.Equal(t, internal.Id, again.Id)
	assert.Equal(t, model.TokenManagedByBelloBuddy, internal.ManagedBy)
	assert.NotContains(t, string(result), internal.Key)
	assert.Equal(t, 15, internal.UsedQuota)
	// 普通令牌路由既不能消费应用内部 Key，也不能通过请求头伪造桥接标记。
	engine.POST("/v1/bello-test", middleware.TokenAuth(), func(c *gin.Context) { c.Status(200) })
	req := httptest.NewRequest(http.MethodPost, "/v1/bello-test", nil)
	req.Header.Set("Authorization", "Bearer "+internal.Key)
	req.Header.Set("bello_relay_internal", "true")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	assert.Equal(t, 403, w.Code)
	// 真实导出控制器：单个和批量查询均不得返回完整内部凭据。
	for _, batch := range []bool{false, true} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("id", users[0].Id)
		c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(internal.Id)}}
		c.Request = httptest.NewRequest(http.MethodPost, "/test-token-key", strings.NewReader(fmt.Sprintf(`{"ids":[1,%d]}`, internal.Id)))
		c.Request.Header.Set("Content-Type", "application/json")
		if batch {
			controller.GetTokenKeysBatch(c)
		} else {
			controller.GetTokenKey(c)
		}
		assert.Equal(t, 403, w.Code)
		assert.NotContains(t, w.Body.String(), internal.Key)
		assert.NotContains(t, w.Body.String(), "legacybellobuddyfixturecredential")
	}
	w = httptest.NewRecorder()
	managedContext, _ := gin.CreateTestContext(w)
	managedContext.Set("id", users[0].Id)
	managedContext.Request = httptest.NewRequest(http.MethodPut, "/test-token-update", strings.NewReader(fmt.Sprintf(`{"id":%d,"status":1,"unlimited_quota":true}`, internal.Id)))
	managedContext.Request.Header.Set("Content-Type", "application/json")
	controller.UpdateToken(managedContext)
	assert.Equal(t, 403, w.Code)
	// 原有普通用户凭据不受内部凭据限制影响。
	w = httptest.NewRecorder()
	normalContext, _ := gin.CreateTestContext(w)
	normalContext.Set("id", users[0].Id)
	normalContext.Params = gin.Params{{Key: "id", Value: "1"}}
	normalContext.Request = httptest.NewRequest(http.MethodPost, "/test-token-key", nil)
	controller.GetTokenKey(normalContext)
	assert.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "legacybellobuddyfixturecredential")
	// 请求不能覆盖服务端模型、计费乘数或渠道，禁用 AI 的方案不得调用。
	for _, raw := range []string{`{"model":"other","state":"x","questions":{}}`, `{"max_tokens":2147483648}`, `{"n":2}`, `{"channel_id":1}`} {
		bad := input
		bad.Request = common.RawMessage(raw)
		invoke("screen", sessions[0], bad, 400, nil)
	}
	require.NoError(t, db.Model(&filter).Update("content", `{"enable_ai_screening":false}`).Error)
	invoke("screen", sessions[0], input, 400, nil)
	require.NoError(t, db.Model(&filter).Update("content", `{"enable_ai_screening":true}`).Error)
	assert.EqualValues(t, 1, calls.Load())
	input.Request = nil
	input.Input = "首轮候选人上下文与问题"
	result = invoke("reply", sessions[0], input, 200, nil)
	<-received
	var response struct {
		Data struct {
			Reference string `json:"conversation_ref"`
			Text      string `json:"text"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(result, &response))
	require.NotEmpty(t, response.Data.Reference)
	assert.Equal(t, "测试建议文本", response.Data.Text)
	identity, _, err := service.ParseDashboardAccessToken(sessions[0])
	require.NoError(t, err)
	route, err := service.ResolveBelloBuddyAIRoute(identity, input, true)
	require.NoError(t, err)
	for _, dimension := range []string{"auth_version", "account", "binding_id", "binding_version", "channel", "channel_mapping"} {
		scope := route.Scope
		switch dimension {
		case "auth_version":
			scope.AuthVersion++
		case "account":
			scope.AccountID++
		case "binding_id":
			scope.BindingID++
		case "binding_version":
			scope.BindingVersion++
		case "channel":
			scope.ChannelID++
		case "channel_mapping":
			scope.ChannelSignature = "changed"
		}
		_, err := service.OpenBelloBuddyConversation(response.Data.Reference, scope)
		require.Error(t, err, dimension)
	}
	legacy := input
	legacy.ConversationRef = mutateBelloBuddyReference(t, response.Data.Reference, "version", 1)
	invoke("reply", sessions[0], legacy, 409, nil)
	expired := input
	expired.ConversationRef = expireBelloBuddyReference(t, response.Data.Reference)
	invoke("reply", sessions[0], expired, 409, nil)
	originalSecret := common.SessionSecret
	common.SessionSecret = "rotated-bellobuddy-conversation-secret"
	_, err = service.OpenBelloBuddyConversation(response.Data.Reference, route.Scope)
	require.Error(t, err)
	common.SessionSecret = originalSecret
	input.ConversationRef = response.Data.Reference
	invoke("reply", sessions[0], input, 200, nil)
	var next map[string]common.RawMessage
	require.NoError(t, common.Unmarshal(<-received, &next))
	assert.JSONEq(t, `"`+chatID+`"`, string(next["chat_id"]))
	for _, change := range []string{"candidate", "job", "user", "tamper", "binding"} {
		bad := input
		session := sessions[0]
		switch change {
		case "candidate":
			bad.CandidateID = "candidate-2"
		case "job":
			bad.JobID = "ai-other-job"
		case "user":
			session = sessions[1]
		case "tamper":
			bad.ConversationRef = "!" + bad.ConversationRef
		case "binding":
			bad.BindingVersion++
		}
		invoke("reply", session, bad, 409, nil)
	}
	assert.EqualValues(t, 3, calls.Load())
	// 固定渠道仍受能力记录和内部令牌模型限制约束，拒绝时不提交上游。
	require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", reply.Id).Update("enabled", false).Error)
	invoke("reply", sessions[0], input, 403, nil)
	require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", reply.Id).Update("enabled", true).Error)
	require.NoError(t, db.Model(internal).Updates(map[string]any{"model_limits_enabled": true, "model_limits": service.BelloBuddyScreenModel}).Error)
	invoke("reply", sessions[0], input, 403, nil)
	require.NoError(t, db.Model(internal).Update("model_limits_enabled", false).Error)
	// 上游可能已处理的失败不重试；缺少真实用量不透出建议文本，原生预扣全部退款。
	require.NoError(t, db.First(&owner, users[0].Id).Error)
	quotaBefore, usedBefore := owner.Quota, owner.UsedQuota
	assert.Equal(t, 999935, quotaBefore)
	assert.Equal(t, 65, usedBefore)
	reservationBefore.Store(int64(quotaBefore))
	behavior.Store(1)
	result = invoke("reply", sessions[0], input, 502, nil)
	<-received
	assert.Contains(t, string(result), `"source":"upstream"`)
	assert.NotContains(t, string(result), "测试建议文本")
	assert.EqualValues(t, 4, calls.Load())
	require.Eventually(t, func() bool {
		var user model.User
		var credential model.Token
		return db.First(&user, users[0].Id).Error == nil && db.First(&credential, internal.Id).Error == nil && user.Quota == quotaBefore && user.UsedQuota == usedBefore && credential.UsedQuota == usedBefore
	}, 2*time.Second, 10*time.Millisecond, "原生异步退款恢复钱包与令牌账本")
	behavior.Store(2)
	result = invoke("reply", sessions[0], input, 502, nil)
	<-received
	assert.Contains(t, string(result), `"source":"upstream"`)
	assert.EqualValues(t, 5, calls.Load())
	require.Eventually(t, func() bool {
		var user model.User
		var credential model.Token
		return db.First(&user, users[0].Id).Error == nil && db.First(&credential, internal.Id).Error == nil && user.Quota == quotaBefore && credential.UsedQuota == usedBefore
	}, 2*time.Second, 10*time.Millisecond)
	behavior.Store(0)
	require.NoError(t, db.Model(&owner).Update("quota", 0).Error)
	result = invoke("reply", sessions[0], input, 403, nil)
	assert.Contains(t, string(result), `"code":"AI_QUOTA_EXHAUSTED"`)
	assert.EqualValues(t, 5, calls.Load())
	require.NoError(t, db.Model(&owner).Update("quota", quotaBefore).Error)
	// 渠道映射变化使旧引用失效，绝不默默新建对话。
	changedMapping := `{"bello-test-bot":"00000000-0000-4000-8000-000000000003"}`
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", reply.Id).Update("model_mapping", changedMapping).Error)
	invoke("reply", sessions[0], input, 409, nil)
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", reply.Id).Update("model_mapping", mapping).Error)
	// 真实零用量可正常完成，并归还全部预扣；独立日志库保留准确用量。
	behavior.Store(3)
	reservationBefore.Store(int64(quotaBefore))
	result = invoke("reply", sessions[0], input, 200, nil)
	<-received
	assert.Contains(t, string(result), `"total_tokens":0`)
	require.NoError(t, db.First(&owner, users[0].Id).Error)
	assert.Equal(t, quotaBefore, owner.Quota)
	assert.Equal(t, usedBefore, owner.UsedQuota)
	var logs []model.Log
	require.NoError(t, logDB.Where("user_id = ? AND type = ?", users[0].Id, model.LogTypeConsume).Order("id").Find(&logs).Error)
	require.Len(t, logs, 4)
	assert.Equal(t, 12, logs[0].PromptTokens)
	assert.Equal(t, 3, logs[0].CompletionTokens)
	assert.Equal(t, 15, logs[0].Quota)
	for _, log := range logs[1:3] {
		assert.Equal(t, 20, log.PromptTokens)
		assert.Equal(t, 5, log.CompletionTokens)
		assert.Equal(t, 25, log.Quota)
	}
	assert.Zero(t, logs[3].PromptTokens)
	assert.Zero(t, logs[3].CompletionTokens)
	assert.Zero(t, logs[3].Quota)
	assert.Contains(t, logs[3].Content, "上游实际用量为零")
	assert.NotContains(t, logs[3].Content, "上游没有返回计费信息")
	// GPT HTTP 成功仍需完整且符合当前方案的分类，不允许异常答案放行。
	for _, mode := range []int32{4, 5} {
		require.NoError(t, db.First(&owner, users[0].Id).Error)
		reservationBefore.Store(int64(owner.Quota))
		behavior.Store(mode)
		screenInput := input
		screenInput.Input, screenInput.ConversationRef = "", ""
		screenInput.Request = common.RawMessage(`{"state":"synthetic record","questions":{"screen":{"type":"choice","instructions":"按方案筛选","criteria":{"pass":"符合","reject":"不符"}}}}`)
		failed := invoke("screen", sessions[0], screenInput, 502, nil)
		<-received
		assert.Contains(t, string(failed), `"code":"AI_UPSTREAM_RESPONSE_INVALID"`)
		assert.NotContains(t, string(failed), `"screen":"pass"`)
	}
	behavior.Store(0)
	t.Run("固定运行快照与续期", func(t *testing.T) {
		runBelloBuddyRuntimeSnapshot(t, db, engine, users, sessions, filter, communication, binding, reply, received)
	})
	t.Run("筛选指引优化", func(t *testing.T) {
		runBelloBuddyGuidanceOptimization(t, db, engine, sessions[0])
	})
	t.Run("GPT故障转JEV备用", func(t *testing.T) {
		var backupCalls, backupMode atomic.Int32
		backupServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			backupCalls.Add(1)
			assert.Equal(t, "/v1/systemone", r.URL.Path)
			assert.Equal(t, "Bearer test-jev-secret", r.Header.Get("Authorization"))
			var body map[string]common.RawMessage
			if !assert.NoError(t, common.DecodeJson(r.Body, &body)) {
				w.WriteHeader(400)
				return
			}
			assert.JSONEq(t, `"jev-latest"`, string(body["model"]))
			assert.NotContains(t, body, "answers", "客户端答案不能作为上游预置答案")
			assert.Contains(t, body, "state")
			assert.Contains(t, body, "questions")
			w.Header().Set("Content-Type", "application/json")
			if backupMode.Load() == 1 {
				w.WriteHeader(503)
				_, _ = io.WriteString(w, `{"error":{"message":"synthetic backup failure"}}`)
				return
			}
			choice := "pass"
			if backupMode.Load() == 2 {
				choice = "undefined-choice"
			}
			_, _ = fmt.Fprintf(w, `{"model":"jev-1.14.0","answers":{"screen":{"type":"choice","choice":%q,"confidence":0.9}},"usage":{"input_tokens":11,"output_tokens":4}}`, choice)
		}))
		defer backupServer.Close()
		backupBase, backupMapping := backupServer.URL, `{"gpt-6-luna":"jev-latest"}`
		backup := model.Channel{Type: constant.ChannelTypeTypeSafe, Key: "test-jev-secret", Status: common.ChannelStatusEnabled, Name: "JEV备用测试", Models: service.BelloBuddyScreenModel, Group: "default", BaseURL: &backupBase, ModelMapping: &backupMapping, Priority: common.GetPointer(int64(-10))}
		require.NoError(t, db.Create(&backup).Error)
		require.NoError(t, backup.AddAbilities(db))
		defer func() {
			behavior.Store(0)
			require.NoError(t, db.Where("channel_id = ?", backup.Id).Delete(&model.Ability{}).Error)
			require.NoError(t, db.Delete(&backup).Error)
		}()
		screenInput := input
		screenInput.Input, screenInput.ConversationRef = "", ""
		screenInput.Request = common.RawMessage(`{"state":"synthetic record","questions":{"screen":{"type":"choice","instructions":"按方案筛选","criteria":{"pass":"符合","reject":"不符"}}},"answers":{"screen":"reject"}}`)
		for _, tc := range []struct {
			name            string
			primary, backup int32
			status          int
			want            string
			backupCount     int32
		}{
			{"GPT正常优先", 0, 0, 200, `"screen":"pass"`, 0},
			{"GPT正常淘汰不切换", 6, 0, 200, `"screen":"reject"`, 0},
			{"GPT限流转备用", 429, 0, 200, `"model":"jev-1.14.0"`, 1},
			{"GPT故障转备用", 502, 0, 200, `"screen":"pass"`, 1},
			{"GPT鉴权故障转备用", 401, 0, 200, `"screen":"pass"`, 1},
			{"GPT余额故障转备用", 402, 0, 200, `"screen":"pass"`, 1},
			{"GPT请求错误不切换", 400, 0, 502, `"source":"upstream"`, 0},
			{"两渠道故障不放行", 502, 1, 502, `"source":"upstream"`, 1},
			{"备用无效答案不放行", 502, 2, 502, `"code":"AI_UPSTREAM_RESPONSE_INVALID"`, 1},
			{"GPT恢复后优先", 0, 0, 200, `"model":"gpt-6-luna"`, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				require.NoError(t, db.First(&owner, users[0].Id).Error)
				quota, used := owner.Quota, owner.UsedQuota
				reservationBefore.Store(int64(quota))
				beforePrimary, beforeBackup := calls.Load(), backupCalls.Load()
				behavior.Store(tc.primary)
				backupMode.Store(tc.backup)
				result := invoke("screen", sessions[0], screenInput, tc.status, nil)
				<-received
				assert.Contains(t, string(result), tc.want)
				assert.NotContains(t, string(result), "test-jev-secret")
				assert.Equal(t, beforePrimary+1, calls.Load())
				assert.Equal(t, beforeBackup+tc.backupCount, backupCalls.Load())
				if tc.status != 200 {
					assert.NotContains(t, string(result), `"screen":"pass"`)
				}
				if tc.primary == 502 && tc.backup == 1 || tc.primary == 400 {
					require.Eventually(t, func() bool {
						return db.First(&owner, users[0].Id).Error == nil && owner.Quota == quota && owner.UsedQuota == used
					}, 2*time.Second, 10*time.Millisecond, "失败请求完整退款")
				} else if tc.status == 200 {
					require.NoError(t, db.First(&owner, users[0].Id).Error)
					assert.Equal(t, quota-15, owner.Quota, "失败的GPT尝试不重复扣费")
					assert.Equal(t, used+15, owner.UsedQuota)
				}
			})
		}
		if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
			t.Run("GPT10秒超时后转备用", func(t *testing.T) {
				require.NoError(t, db.First(&owner, users[0].Id).Error)
				reservationBefore.Store(int64(owner.Quota))
				behavior.Store(8)
				beforePrimary, beforeBackup := calls.Load(), backupCalls.Load()
				body, err := common.Marshal(screenInput)
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				defer cancel()
				request := httptest.NewRequest(http.MethodPost, "/api/bellobuddy/ai/screen", strings.NewReader(string(body))).WithContext(ctx)
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Authorization", "Bearer "+sessions[0])
				response := httptest.NewRecorder()
				engine.ServeHTTP(response, request)
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				require.NoError(t, ctx.Err(), "GPT应在10秒结束等待，让JEV在调用方12秒期限内完成")
				result := response.Body.String()
				<-received
				assert.Contains(t, string(result), `"model":"jev-1.14.0"`)
				assert.Equal(t, beforePrimary+1, calls.Load())
				assert.Equal(t, beforeBackup+1, backupCalls.Load())
			})
		}
		behavior.Store(0)
		// 产品鉴权和余额限制在选择上游前生效，不能借备用渠道绕过。
		beforePrimary, beforeBackup := calls.Load(), backupCalls.Load()
		invoke("screen", "local-only", screenInput, 401, nil)
		require.NoError(t, db.First(&owner, users[0].Id).Error)
		quota := owner.Quota
		require.NoError(t, db.Model(&owner).Update("quota", 0).Error)
		invoke("screen", sessions[0], screenInput, 403, nil)
		require.NoError(t, db.Model(&owner).Update("quota", quota).Error)
		assert.Equal(t, beforePrimary, calls.Load())
		assert.Equal(t, beforeBackup, backupCalls.Load())
		// GPT停用后能力发现和筛选都可使用显式配置的JEV备用。
		require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", screen.Id).Update("enabled", false).Error)
		defer func() {
			require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", screen.Id).Update("enabled", true).Error)
		}()
		request := httptest.NewRequest(http.MethodGet, "/api/bellobuddy/capabilities", nil)
		request.Header.Set("Authorization", "Bearer "+sessions[0])
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		require.Equal(t, 200, response.Code)
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &caps))
		assert.True(t, caps.Data.Screen.Available)
		assert.Equal(t, []string{service.BelloBuddyScreenModel}, caps.Data.Screen.Models)
		result := invoke("screen", sessions[0], screenInput, 200, nil)
		assert.Contains(t, string(result), `"model":"jev-1.14.0"`)
		assert.Equal(t, beforePrimary, calls.Load())
		assert.Equal(t, beforeBackup+1, backupCalls.Load())
	})
	// 删除/禁用后关联保留，重新登录不能自动生成替代凭据。
	require.NoError(t, db.Model(internal).Update("status", common.TokenStatusDisabled).Error)
	invoke("reply", sessions[0], input, 403, nil)
	require.NoError(t, internal.Delete())
	_, err = model.GetOrCreateBelloBuddyRelayToken(users[0].Id)
	require.ErrorIs(t, err, model.ErrTokenInvalid)
	var identities int64
	require.NoError(t, db.Model(&model.BelloBuddyRelayIdentity{}).Where("user_id = ?", users[0].Id).Count(&identities).Error)
	assert.EqualValues(t, 1, identities)
}

// 接入前的 Token 表结构用于验证新增管理标识不改变已有凭据与账本。
type belloBuddyTokenBeforeBridge struct {
	Id                 int            `json:"id"`
	UserId             int            `json:"user_id" gorm:"index"`
	Key                string         `json:"key" gorm:"type:varchar(128);uniqueIndex"`
	Status             int            `json:"status" gorm:"default:1"`
	Name               string         `json:"name" gorm:"index" `
	CreatedTime        int64          `json:"created_time" gorm:"bigint"`
	AccessedTime       int64          `json:"accessed_time" gorm:"bigint"`
	ExpiredTime        int64          `json:"expired_time" gorm:"bigint;default:-1"` // -1 means never expired
	RemainQuota        int            `json:"remain_quota" gorm:"default:0"`
	UnlimitedQuota     bool           `json:"unlimited_quota"`
	ModelLimitsEnabled bool           `json:"model_limits_enabled"`
	ModelLimits        string         `json:"model_limits" gorm:"type:text"`
	AllowIps           *string        `json:"allow_ips" gorm:"default:''"`
	UsedQuota          int            `json:"used_quota" gorm:"default:0"` // used quota
	Group              string         `json:"group" gorm:"default:''"`
	CrossGroupRetry    bool           `json:"cross_group_retry"` // 跨分组重试，仅auto分组有效
	AutoGroups         string         `json:"-" gorm:"type:text"`
	DeletedAt          gorm.DeletedAt `gorm:"index"`
}

func (belloBuddyTokenBeforeBridge) TableName() string { return "tokens" }

// 签发一个拥有真实服务器认证标签但已过期的夹具，验证到期检查没有被跳过。
func expireBelloBuddyReference(t *testing.T, reference string) string {
	return mutateBelloBuddyReference(t, reference, "expires_at", common.GetTimestamp()-1)
}

func mutateBelloBuddyReference(t *testing.T, reference string, field string, value any) string {
	t.Helper()
	key := sha256.Sum256([]byte("dpin-bellobuddy-conversation-v1\x00" + common.SessionSecret))
	block, err := aes.NewCipher(key[:])
	require.NoError(t, err)
	aead, err := cipher.NewGCM(block)
	require.NoError(t, err)
	sealed, err := base64.RawURLEncoding.DecodeString(reference)
	require.NoError(t, err)
	nonce := sealed[:aead.NonceSize()]
	body, err := aead.Open(nil, nonce, sealed[aead.NonceSize():], []byte("bellobuddy-maxkb-v1"))
	require.NoError(t, err)
	var fields map[string]common.RawMessage
	require.NoError(t, common.Unmarshal(body, &fields))
	fields[field], err = common.Marshal(value)
	require.NoError(t, err)
	body, err = common.Marshal(fields)
	require.NoError(t, err)
	newNonce := make([]byte, aead.NonceSize())
	_, err = rand.Read(newNonce)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(aead.Seal(newNonce, newNonce, body, []byte("bellobuddy-maxkb-v1")))
}

// 通过实际产品路由验证旧快照继续、新读取生效，以及权限、会话、额度和机器人边界。
func runBelloBuddyRuntimeSnapshot(t *testing.T, db *gorm.DB, engine *gin.Engine, users []model.User, sessions []string, filter, communication model.BelloBuddyPlan, binding model.BelloBuddyJobBinding, channel model.Channel, received chan common.RawMessage) {
	t.Helper()
	request := func(method, path, session string, body any, status int, code string) common.RawMessage {
		t.Helper()
		raw, err := common.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(method, "/api/bellobuddy"+path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+session)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
		var response struct {
			Data common.RawMessage `json:"data"`
			Code string            `json:"code"`
		}
		require.NoError(t, common.Unmarshal(w.Body.Bytes(), &response))
		if code != "" {
			assert.Equal(t, code, response.Code)
		}
		assert.NotContains(t, w.Body.String(), "test-upstream-secret")
		return response.Data
	}
	var initialJob model.BelloBuddyJob
	require.NoError(t, db.Where("job_hash = ?", model.BelloBuddyIdentityHash("ai-job")).First(&initialJob).Error)
	t.Cleanup(func() {
		require.NoError(t, db.Model(&initialJob).Updates(map[string]any{"version": initialJob.Version, "filter_mode": initialJob.FilterMode, "filter_plan_id": initialJob.FilterPlanID, "communication_mode": initialJob.CommunicationMode, "communication_id": initialJob.CommunicationID, "binding_id": initialJob.BindingID, "greeting_limit": initialJob.GreetingLimit}).Error)
		require.NoError(t, db.Model(&filter).Updates(map[string]any{"version": filter.Version, "content": filter.Content, "visibility": filter.Visibility, "owner_id": filter.OwnerID, "enabled": filter.Enabled}).Error)
		require.NoError(t, db.Model(&communication).Updates(map[string]any{"version": communication.Version, "content": communication.Content, "filter_plan_id": communication.FilterPlanID}).Error)
	})
	// AI桥接旧夹具只需路由字段；启动快照使用完整可验证正文。
	filterContent := `{"id":"snapshot-filter","schema_defs":["FilterDef"],"name":"AI桥接测试","any_fails":[],"any_passes":[],"enable_ai_screening":true,"future":{"large":9007199254740993,"order":[false,0,null]}}`
	chatContent := `{"id":"snapshot-chat","schema_defs":["BeiliaoConfig"],"scheme_name":"AI沟通测试","filter_def":{"id":"snapshot-filter"},"future":{"missing_preserved":true}}`
	require.NoError(t, db.Model(&filter).Update("content", filterContent).Error)
	require.NoError(t, db.Model(&communication).Update("content", chatContent).Error)
	runtime := service.BelloBuddyRuntimeInput{JobIDs: []string{"ai-job"}, RunnerVersion: "snapshot-test", SchemaVersion: 1}
	fetch := func(session string) service.BelloBuddyRuntimeConfig {
		t.Helper()
		var config service.BelloBuddyRuntimeConfig
		require.NoError(t, common.Unmarshal(request("POST", "/accounts/ai-account/runtime-config", session, runtime, 200, ""), &config))
		require.NotEmpty(t, config.SnapshotRef)
		assert.Equal(t, config.FetchedAt+service.BelloBuddyRuntimeSnapshotTTL, config.SnapshotExpiresAt)
		return config
	}
	snapshot := fetch(sessions[0])
	require.Len(t, snapshot.Plans, 2)
	assert.Equal(t, filterContent, string(snapshot.Plans[0].Content))
	assert.Equal(t, chatContent, string(snapshot.Plans[1].Content))
	assert.NotContains(t, snapshot.SnapshotRef, "snapshot-filter")
	screen := service.BelloBuddyAIInput{SnapshotRef: snapshot.SnapshotRef, AccountKey: "ai-account", JobID: "ai-job", JobVersion: 1, SchemaVersion: 1, CandidateID: "snapshot-candidate", FilterPlanID: filter.ID, FilterVersion: 1, Request: common.RawMessage(`{"state":{},"questions":{"screen":{"type":"choice","instructions":"快照筛选","criteria":{"pass":"符合","reject":"不符"}}},"answers":{}}`)}
	reply := screen
	reply.Request, reply.Input = nil, "快照沟通上下文"
	reply.CommunicationPlanID, reply.CommunicationVersion, reply.BindingVersion = communication.ID, 1, 1
	// 获取快照后一轮刷新 Access Token 仍属同一产品会话，可继续使用。
	identity, _, err := service.ParseDashboardAccessToken(sessions[0])
	require.NoError(t, err)
	_, err = service.ResolveBelloBuddyAIRoute(identity, screen, false)
	require.NoError(t, err)
	changedIdentity := identity
	changedIdentity.UserAuthVersion++
	_, err = service.ResolveBelloBuddyAIRoute(changedIdentity, screen, false)
	require.ErrorIs(t, err, service.ErrBelloBuddySnapshotInvalid)
	bundle, err := service.CreateLoginSession(users[0].Id, "password", "127.0.0.1", "snapshot-test")
	require.NoError(t, err)
	request("POST", "/ai/screen", bundle.AccessToken, screen, 409, "RUNTIME_SNAPSHOT_INVALID")
	request("POST", "/ai/screen", sessions[1], screen, 409, "RUNTIME_SNAPSHOT_INVALID")
	refreshConfig := fetch(bundle.AccessToken)
	refreshed, _, err := service.RefreshLoginSession(bundle.RefreshToken, bundle.Session.SID, "127.0.0.1", "snapshot-test")
	require.NoError(t, err)
	bundle = refreshed
	request("POST", "/accounts/ai-account/runtime-snapshot/renew", bundle.AccessToken, map[string]string{"snapshot_ref": refreshConfig.SnapshotRef}, 200, "")
	for _, dimension := range []string{"account", "job", "job_version", "filter_version", "tamper", "oversized"} {
		bad := screen
		switch dimension {
		case "account":
			bad.AccountKey = "other-account"
		case "job":
			bad.JobID = "ai-other-job"
		case "job_version":
			bad.JobVersion++
		case "filter_version":
			bad.FilterVersion++
		case "tamper":
			bad.SnapshotRef = "!" + bad.SnapshotRef
		case "oversized":
			bad.SnapshotRef = strings.Repeat("x", 513<<10)
		}
		request("POST", "/ai/screen", sessions[0], bad, 409, "RUNTIME_SNAPSHOT_INVALID")
	}
	for _, dimension := range []string{"communication_id", "communication_version", "binding_version"} {
		bad := reply
		switch dimension {
		case "communication_id":
			bad.CommunicationPlanID++
		case "communication_version":
			bad.CommunicationVersion++
		case "binding_version":
			bad.BindingVersion++
		}
		request("POST", "/ai/reply", sessions[0], bad, 409, "RUNTIME_SNAPSHOT_INVALID")
	}
	expired := screen
	expired.SnapshotRef = retimeBelloBuddySnapshot(t, snapshot.SnapshotRef, common.GetTimestamp()-1)
	request("POST", "/ai/screen", sessions[0], expired, 409, "RUNTIME_SNAPSHOT_EXPIRED")
	expiredReply := reply
	expiredReply.SnapshotRef = expired.SnapshotRef
	request("POST", "/ai/reply", sessions[0], expiredReply, 409, "RUNTIME_SNAPSHOT_EXPIRED")
	renewPath := "/accounts/ai-account/runtime-snapshot/renew"
	request("POST", renewPath, sessions[0], map[string]string{"snapshot_ref": expired.SnapshotRef}, 409, "RUNTIME_SNAPSHOT_EXPIRED")
	request("POST", renewPath, sessions[1], map[string]string{"snapshot_ref": snapshot.SnapshotRef}, 409, "RUNTIME_SNAPSHOT_INVALID")
	request("POST", renewPath, bundle.AccessToken, map[string]string{"snapshot_ref": snapshot.SnapshotRef}, 409, "RUNTIME_SNAPSHOT_INVALID")
	request("POST", "/accounts/other-account/runtime-snapshot/renew", sessions[0], map[string]string{"snapshot_ref": snapshot.SnapshotRef}, 409, "RUNTIME_SNAPSHOT_INVALID")
	originalSecret := common.SessionSecret
	common.SessionSecret = "rotated-runtime-snapshot-secret"
	_, err = service.ResolveBelloBuddyAIRoute(identity, screen, false)
	assert.ErrorIs(t, err, service.ErrBelloBuddySnapshotInvalid)
	common.SessionSecret = originalSecret
	// 普通配置、完整正文和关联均更新；本次请求仍使用签发时的版本和AI开关。
	limit := 0
	_, err = service.SaveBelloBuddyJobConfigs(users[0].Id, "ai-account", []service.BelloBuddyJobConfigInput{{JobID: "ai-job", ExpectedVersion: 1, FilterMode: "pass_all", CommunicationMode: "jump", GreetingLimit: &limit}})
	require.NoError(t, err)
	enabled := true
	newFilter := strings.Replace(filterContent, `"enable_ai_screening":true`, `"enable_ai_screening":false`, 1)
	_, err = service.SaveBelloBuddyPlan(users[0].Id, filter.ID, true, service.BelloBuddyPlanInput{Kind: "filter", Name: filter.Name, Enabled: &enabled, SchemaVersion: 1, ExpectedVersion: 1, Content: common.RawMessage(newFilter)})
	require.NoError(t, err)
	newChat := `{"id":"snapshot-chat","schema_defs":["BeiliaoConfig"],"scheme_name":"AI沟通测试","future":{"missing_preserved":false}}`
	_, err = service.SaveBelloBuddyPlan(users[0].Id, communication.ID, true, service.BelloBuddyPlanInput{Kind: "communication", Name: communication.Name, Enabled: &enabled, SchemaVersion: 1, ExpectedVersion: 1, Content: common.RawMessage(newChat)})
	require.NoError(t, err)
	next := fetch(sessions[0])
	assert.EqualValues(t, 2, next.Jobs[0].Version)
	assert.Equal(t, "pass_all", next.Jobs[0].FilterMode)
	assert.Equal(t, "jump", next.Jobs[0].CommunicationMode)
	assert.Empty(t, next.Plans)
	legacy := screen
	legacy.SnapshotRef = ""
	request("POST", "/ai/screen", sessions[0], legacy, 409, "VERSION_CONFLICT")
	request("POST", "/ai/screen", sessions[0], screen, 200, "")
	<-received
	request("POST", "/ai/reply", sessions[0], reply, 200, "")
	<-received
	// 临近到期续期保持旧配置，即便数据库已保存新版正文和特殊模式。
	nearExpiry := retimeBelloBuddySnapshot(t, snapshot.SnapshotRef, common.GetTimestamp()+60)
	var renewed service.BelloBuddyRuntimeSnapshot
	require.NoError(t, common.Unmarshal(request("POST", renewPath, sessions[0], map[string]string{"snapshot_ref": nearExpiry}, 200, ""), &renewed))
	assert.Greater(t, renewed.SnapshotExpiresAt, common.GetTimestamp()+60)
	assert.NotEqual(t, nearExpiry, renewed.SnapshotRef)
	screen.SnapshotRef, reply.SnapshotRef = renewed.SnapshotRef, renewed.SnapshotRef
	request("POST", "/ai/screen", sessions[0], screen, 200, "")
	<-received
	request("POST", "/ai/reply", sessions[0], reply, 200, "")
	<-received
	// 下一次选择真实新版方案后读取，AI关闭应生效；旧快照仍为开启状态。
	_, err = service.SaveBelloBuddyJobConfigs(users[0].Id, "ai-account", []service.BelloBuddyJobConfigInput{{JobID: "ai-job", ExpectedVersion: 2, FilterMode: "plan", FilterPlanID: filter.ID, CommunicationMode: "plan", CommunicationID: communication.ID, GreetingLimit: &limit}})
	require.NoError(t, err)
	next = fetch(sessions[0])
	assert.Equal(t, newFilter, string(next.Plans[0].Content))
	assert.Equal(t, newChat, string(next.Plans[1].Content))
	newScreen := screen
	newScreen.SnapshotRef, newScreen.JobVersion, newScreen.FilterVersion = next.SnapshotRef, 3, 2
	request("POST", "/ai/screen", sessions[0], newScreen, 400, "INVALID_REQUEST")
	// 实时撤权不被旧凭证绕过；续期同样执行权限检查。
	require.NoError(t, db.Model(&filter).Update("enabled", false).Error)
	request("POST", "/ai/screen", sessions[0], screen, 404, "RESOURCE_NOT_FOUND")
	request("POST", "/ai/reply", sessions[0], reply, 404, "RESOURCE_NOT_FOUND")
	request("POST", renewPath, sessions[0], map[string]string{"snapshot_ref": screen.SnapshotRef}, 404, "RESOURCE_NOT_FOUND")
	require.NoError(t, db.Model(&filter).Updates(map[string]any{"enabled": true, "visibility": "private", "owner_id": users[1].Id}).Error)
	request("POST", "/ai/screen", sessions[0], screen, 404, "RESOURCE_NOT_FOUND")
	request("POST", renewPath, sessions[0], map[string]string{"snapshot_ref": screen.SnapshotRef}, 404, "RESOURCE_NOT_FOUND")
	require.NoError(t, db.Model(&filter).Updates(map[string]any{"visibility": "public", "owner_id": 0}).Error)
	require.NoError(t, db.Model(&binding).Update("version", 2).Error)
	request("POST", "/ai/reply", sessions[0], reply, 409, "BOT_BINDING_CHANGED")
	require.NoError(t, db.Model(&binding).Update("version", 1).Error)
	var job model.BelloBuddyJob
	require.NoError(t, db.Where("job_hash = ?", model.BelloBuddyIdentityHash("ai-job")).First(&job).Error)
	require.NoError(t, db.Model(&job).Update("binding_id", 0).Error)
	request("POST", "/ai/reply", sessions[0], reply, 409, "BOT_BINDING_CHANGED")
	require.NoError(t, db.Model(&job).Update("binding_id", binding.ID).Error)
	oldMapping := channel.GetModelMapping()
	require.NoError(t, db.Model(&channel).Update("model_mapping", `{"bello-test-bot":"00000000-0000-4000-8000-000000000003"}`).Error)
	request("POST", "/ai/reply", sessions[0], reply, 409, "BOT_BINDING_CHANGED")
	require.NoError(t, db.Model(&channel).Update("model_mapping", oldMapping).Error)
	require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", channel.Id).Update("enabled", false).Error)
	request("POST", "/ai/reply", sessions[0], reply, 403, "AI_RESOURCE_FORBIDDEN")
	require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", channel.Id).Update("enabled", true).Error)
	var owner model.User
	require.NoError(t, db.First(&owner, users[0].Id).Error)
	quotaBefore := owner.Quota
	require.NoError(t, db.Model(&owner).Update("quota", 0).Error)
	request("POST", "/ai/screen", sessions[0], screen, 403, "AI_QUOTA_EXHAUSTED")
	request("POST", "/ai/reply", sessions[0], reply, 403, "AI_QUOTA_EXHAUSTED")
	require.NoError(t, db.Model(&owner).Update("quota", quotaBefore).Error)
	revoked := fetch(bundle.AccessToken)
	revokedIdentity, _, err := service.ParseDashboardAccessToken(bundle.AccessToken)
	require.NoError(t, err)
	_, err = model.RevokeUserSession(users[0].Id, revokedIdentity.SessionID, "snapshot-test")
	require.NoError(t, err)
	bad := screen
	bad.SnapshotRef, bad.JobVersion, bad.FilterVersion = revoked.SnapshotRef, 3, 2
	request("POST", "/ai/screen", bundle.AccessToken, bad, 401, "")
	request("POST", renewPath, bundle.AccessToken, map[string]string{"snapshot_ref": revoked.SnapshotRef}, 401, "")
	require.NoError(t, db.Delete(&job).Error)
	request("POST", "/ai/screen", sessions[0], screen, 404, "RESOURCE_NOT_FOUND")
	request("POST", renewPath, sessions[0], map[string]string{"snapshot_ref": screen.SnapshotRef}, 404, "RESOURCE_NOT_FOUND")
	require.NoError(t, db.Create(&job).Error)
	assert.Empty(t, received, "所有拒绝分支不得提交AI上游")
}

// 重签精确的服务端有效时间夹具，避免等待或修改全局时钟。
func retimeBelloBuddySnapshot(t *testing.T, reference string, expiresAt int64) string {
	t.Helper()
	key := sha256.Sum256([]byte("dpin-bellobuddy-runtime-snapshot-v1\x00" + common.SessionSecret))
	block, err := aes.NewCipher(key[:])
	require.NoError(t, err)
	aead, err := cipher.NewGCM(block)
	require.NoError(t, err)
	sealed, err := base64.RawURLEncoding.DecodeString(reference)
	require.NoError(t, err)
	body, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], []byte("bellobuddy-runtime-v1"))
	require.NoError(t, err)
	var fields map[string]common.RawMessage
	require.NoError(t, common.Unmarshal(body, &fields))
	fields["expires_at"], err = common.Marshal(expiresAt)
	require.NoError(t, err)
	fields["issued_at"], err = common.Marshal(expiresAt - service.BelloBuddyRuntimeSnapshotTTL)
	require.NoError(t, err)
	body, err = common.Marshal(fields)
	require.NoError(t, err)
	nonce := make([]byte, aead.NonceSize())
	_, err = rand.Read(nonce)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, body, []byte("bellobuddy-runtime-v1")))
}
