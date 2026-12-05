package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDPinDesktopSession(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}, &model.Channel{}, &model.Ability{}))
	oldDB, oldRedis, oldSecret := model.DB, common.RedisEnabled, common.SessionSecret
	oldSecure, oldTrusted := common.SessionCookieSecure, common.SessionCookieTrustedURLs
	model.DB, common.RedisEnabled, common.SessionSecret = db, false, "dpin-desktop-session-fixture"
	common.SessionCookieSecure, common.SessionCookieTrustedURLs = true, []string{"https://panel.example"}
	t.Cleanup(func() {
		model.DB, common.RedisEnabled, common.SessionSecret = oldDB, oldRedis, oldSecret
		common.SessionCookieSecure, common.SessionCookieTrustedURLs = oldSecure, oldTrusted
		_ = sqlDB.Close()
	})
	require.NoError(t, i18n.Init())
	user := model.User{Username: "dpin-desktop-fixture", Role: common.RoleRootUser, Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1}
	require.NoError(t, db.Create(&user).Error)
	bundle, err := service.CreateLoginSession(user.Id, "password", "192.0.2.25", "DPin fixture")
	require.NoError(t, err)

	gin.SetMode(gin.TestMode)
	engine := gin.New()
	SetApiRouter(engine)
	const panel = "https://panel.example"
	request := func(method, target, token string, headers map[string]string, cookie string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		req.RemoteAddr = "192.0.2.25:12345"
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: service.RefreshCookieName, Value: cookie})
		}
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		result := httptest.NewRecorder()
		engine.ServeHTTP(result, req)
		return result
	}
	type refreshResponse struct {
		Data struct {
			service.AuthBundle
			Mode string `json:"session_mode"`
		} `json:"data"`
	}
	refreshRoute := panel + "/api/user/auth/refresh"
	response := request(http.MethodPost, refreshRoute, "", map[string]string{
		"Origin": "https://other.example", "X-DPin-Session": "desktop-v1",
	}, bundle.RefreshToken)
	require.Equal(t, http.StatusForbidden, response.Code)
	response = request(http.MethodPost, refreshRoute, "", map[string]string{
		"Origin": panel, "X-DPin-Session": "desktop-v1",
	}, bundle.RefreshToken)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var desktop refreshResponse
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &desktop))
	require.Equal(t, "desktop-v1", desktop.Data.Mode)
	require.NotEmpty(t, desktop.Data.AccessToken)
	assert.Equal(t, bundle.Session.SID, desktop.Data.Session.SID)
	assert.Equal(t, bundle.Session.ExpiresAt, desktop.Data.AccessExpiresAt)
	assert.Greater(t, desktop.Data.AccessExpiresAt, time.Now().Add(24*time.Hour).Unix())
	cookies := response.Result().Cookies()
	require.NotEmpty(t, cookies)
	rotatedCookie := cookies[0]
	require.Equal(t, service.RefreshCookieName, rotatedCookie.Name)
	assert.True(t, rotatedCookie.Secure && rotatedCookie.HttpOnly)

	for _, route := range []string{"/api/user/self", "/api/bellobuddy/capabilities"} {
		assert.Equal(t, http.StatusOK, request(http.MethodGet, panel+route, desktop.Data.AccessToken, nil, "").Code, route)
	}
	for _, route := range []string{"/api/user/sessions", "/api/bellobuddy/admin/plans"} {
		assert.Equal(t, http.StatusUnauthorized, request(http.MethodGet, panel+route, desktop.Data.AccessToken, nil, "").Code, route)
	}
	response = request(http.MethodGet, "http://panel.example/api/bellobuddy/capabilities", desktop.Data.AccessToken, map[string]string{"X-Forwarded-Proto": "https"}, "")
	assert.Equal(t, http.StatusUnauthorized, response.Code)

	response = request(http.MethodPost, panel+"/api/user/auth/logout", desktop.Data.AccessToken, map[string]string{"Origin": panel}, "")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	for _, token := range []string{desktop.Data.AccessToken, bundle.AccessToken} {
		assert.Equal(t, http.StatusUnauthorized, request(http.MethodGet, panel+"/api/bellobuddy/capabilities", token, nil, "").Code)
	}
	assert.Equal(t, http.StatusUnauthorized, request(http.MethodPost, refreshRoute, "", map[string]string{"Origin": panel}, rotatedCookie.Value).Code)

	browser, err := service.CreateLoginSession(user.Id, "password", "192.0.2.25", "Browser fixture")
	require.NoError(t, err)
	for _, legacy := range []struct {
		url     string
		headers map[string]string
	}{
		{refreshRoute, map[string]string{"Origin": panel}},
		{"http://panel.example/api/user/auth/refresh", map[string]string{
			"Origin": "http://panel.example", "X-DPin-Session": "desktop-v1", "X-Forwarded-Proto": "https",
		}},
	} {
		response = request(http.MethodPost, legacy.url, "", legacy.headers, browser.RefreshToken)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var short refreshResponse
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &short))
		assert.Empty(t, short.Data.Mode)
		assert.LessOrEqual(t, short.Data.AccessExpiresAt, time.Now().Add(15*time.Minute).Unix())
	}

	t.Run("existing HTTP deployment", func(t *testing.T) {
		common.SessionCookieSecure, common.SessionCookieTrustedURLs = false, nil
		const httpPanel = "http://panel.example"
		const httpRefresh = httpPanel + "/api/user/auth/refresh"
		const httpLogout = httpPanel + "/api/user/auth/logout"
		login, err := service.CreateLoginSession(user.Id, "password", "192.0.2.25", "DPin HTTP fixture")
		require.NoError(t, err)
		httpHeaders := map[string]string{"X-DPin-Session": "desktop-v1"}
		assert.Equal(t, http.StatusForbidden, request(http.MethodPost, httpRefresh, "", httpHeaders, login.RefreshToken).Code)
		httpHeaders["Origin"] = "http://other.example"
		assert.Equal(t, http.StatusForbidden, request(http.MethodPost, httpRefresh, "", httpHeaders, login.RefreshToken).Code)

		httpHeaders["Origin"] = httpPanel
		response := request(http.MethodPost, httpRefresh, "", httpHeaders, login.RefreshToken)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var desktop refreshResponse
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &desktop))
		require.Equal(t, "desktop-v1", desktop.Data.Mode)
		assert.Equal(t, login.Session.ExpiresAt, desktop.Data.AccessExpiresAt)
		token := desktop.Data.AccessToken
		expectedRoute := httpPanel + "/api/bellobuddy/capabilities"
		assert.Equal(t, http.StatusOK, request(http.MethodGet, expectedRoute, token, nil, "").Code)
		assert.Equal(t, http.StatusUnauthorized, request(http.MethodGet, httpPanel+"/api/bellobuddy/admin/plans", token, nil, "").Code)

		httpHeaders["Origin"] = "http://other.example"
		assert.Equal(t, http.StatusForbidden, request(http.MethodPost, httpLogout, token, httpHeaders, "").Code)
		httpHeaders["Origin"] = httpPanel
		require.Equal(t, http.StatusOK, request(http.MethodPost, httpLogout, token, httpHeaders, "").Code)
		assert.Equal(t, http.StatusUnauthorized, request(http.MethodGet, expectedRoute, token, nil, "").Code)
	})
}
