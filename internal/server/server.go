package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Cong0707/sso/internal/config"
	"github.com/Cong0707/sso/internal/model"
	"github.com/Cong0707/sso/internal/security"
	"github.com/Cong0707/sso/internal/upstream"
	"github.com/gin-gonic/gin"
	"github.com/go-oauth2/oauth2/v4"
	oauthErrors "github.com/go-oauth2/oauth2/v4/errors"
	"github.com/go-oauth2/oauth2/v4/generates"
	"github.com/go-oauth2/oauth2/v4/manage"
	"github.com/go-oauth2/oauth2/v4/server"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

const sessionCookie = "sso_session"

type Server struct {
	Cfg               config.Config
	DB                *gorm.DB
	OAuth             *server.Server
	Clients           *clientStore
	Tokens            oauth2.TokenStore
	UpstreamProviders *upstream.Registry
	OIDCKey           *rsa.PrivateKey
	OIDCKeyID         string
	Redis             *redis.Client
	outboxCancel      context.CancelFunc
	outboxDone        chan struct{}
}

func New(cfg config.Config, db *gorm.DB) (*Server, error) {
	tokenStore := newDatabaseTokenStore(db, cfg.MasterKey)
	signingKeyPath := cfg.OIDCSigningKeyFile
	if signingKeyPath == "" {
		if cfg.DataDir != "" {
			signingKeyPath = filepath.Join(cfg.DataDir, "oidc-signing.pem")
		} else {
			signingKeyPath = filepath.Join(filepath.Dir(cfg.DatabaseDSN), "oidc-signing.pem")
		}
	}
	allowKeyGeneration := cfg.AllowKeyGeneration || cfg.DatabaseDriver == "sqlite" || cfg.DatabaseDriver == "sqlite3"
	key, err := loadSigningKey(signingKeyPath, allowKeyGeneration)
	if err != nil {
		return nil, err
	}

	publicKeyDER := x509.MarshalPKCS1PublicKey(&key.PublicKey)
	keyHash := sha256.Sum256(publicKeyDER)
	redisClient, err := newRedisClient(cfg)
	if err != nil {
		return nil, err
	}
	initialized := false
	defer func() {
		if !initialized && redisClient != nil {
			_ = redisClient.Close()
		}
	}()
	app := &Server{Cfg: cfg, DB: db, Clients: &clientStore{db: db}, Tokens: tokenStore, UpstreamProviders: upstream.NewRegistry(), OIDCKey: key, OIDCKeyID: "sso-" + base64.RawURLEncoding.EncodeToString(keyHash[:8]), Redis: redisClient}
	manager := manage.NewDefaultManager()
	manager.SetAuthorizeCodeExp(5 * time.Minute)
	manager.SetAuthorizeCodeTokenCfg(&manage.Config{AccessTokenExp: 15 * time.Minute, RefreshTokenExp: 30 * 24 * time.Hour, IsGenerateRefresh: true})
	manager.SetRefreshTokenCfg(&manage.RefreshingConfig{AccessTokenExp: 15 * time.Minute, RefreshTokenExp: 30 * 24 * time.Hour, IsGenerateRefresh: true, IsRemoveAccess: true, IsRemoveRefreshing: true})
	manager.MapAuthorizeGenerate(generates.NewAuthorizeGenerate())
	manager.MapAccessGenerate(generates.NewAccessGenerate())
	manager.MapClientStorage(app.Clients)
	manager.MapTokenStorage(tokenStore)
	manager.SetValidateURIHandler(func(registered, requested string) error {
		if registered != requested {
			return oauthErrors.ErrInvalidRedirectURI
		}
		return nil
	})
	manager.SetExtractExtensionHandler(func(req *oauth2.TokenGenerateRequest, token oauth2.ExtendableTokenInfo) {
		if req.Request != nil {
			if nonce := req.Request.FormValue("nonce"); nonce != "" {
				token.GetExtension().Set("nonce", nonce)
			}
			if req.Request.FormValue("response_type") != "" {
				token.GetExtension().Set("auth_time", strconv.FormatInt(time.Now().Unix(), 10))
			}
		}
	})

	oauthServer := server.NewServer(server.NewConfig(), manager)
	oauthServer.Config.ForcePKCE = true
	oauthServer.Config.AllowedCodeChallengeMethods = []oauth2.CodeChallengeMethod{oauth2.CodeChallengeS256}
	oauthServer.SetAllowedResponseType(oauth2.Code)
	oauthServer.SetAllowedGrantType(oauth2.AuthorizationCode, oauth2.Refreshing)
	oauthServer.SetClientInfoHandler(clientInfoHandler)
	oauthServer.SetUserAuthorizationHandler(app.oauthUserAuthorization)
	oauthServer.SetClientAuthorizedHandler(app.oauthClientAuthorized)
	oauthServer.SetClientScopeHandler(app.oauthClientScope)
	oauthServer.SetExtensionFieldsHandler(app.oidcExtensionFields)
	oauthServer.SetInternalErrorHandler(func(err error) (response *oauthErrors.Response) {
		return &oauthErrors.Response{Error: err}
	})
	app.OAuth = oauthServer

	if err := seedProviders(db, cfg); err != nil {
		return nil, err
	}
	if err := seedSettings(db, cfg); err != nil {
		return nil, err
	}
	if err := validateCaptchaSettings(app.setting(settingCaptchaMode, "none"), nil, app.setting); err != nil {
		return nil, fmt.Errorf("invalid captcha settings: %w", err)
	}
	app.startLifecycleDispatcher()
	initialized = true
	return app, nil
}

func (s *Server) Close() error {
	if s.outboxCancel != nil {
		s.outboxCancel()
		<-s.outboxDone
	}
	if s.Redis == nil {
		return nil
	}
	return s.Redis.Close()
}

func (s *Server) Router() *gin.Engine {
	router := gin.New()
	_ = router.SetTrustedProxies(s.Cfg.TrustedProxies)
	router.Use(gin.LoggerWithConfig(gin.LoggerConfig{SkipQueryString: true}), gin.Recovery(), s.requestContext)
	router.GET("/livez", s.liveness)
	router.GET("/readyz", s.readiness)
	router.GET("/healthz", s.readiness)
	router.GET("/.well-known/openid-configuration", s.oidcDiscovery)
	router.GET("/oauth/jwks.json", s.jwks)
	router.GET("/oauth/authorize", s.oauthAuthorize)
	router.POST("/oauth/authorize", s.oauthAuthorize)
	router.POST("/oauth/token", s.oauthToken)
	router.POST("/oauth/revoke", s.oauthRevoke)
	router.POST("/oauth/introspect", s.oauthIntrospect)
	router.GET("/oauth/userinfo", s.oauthUserInfo)
	router.POST("/oauth/userinfo", s.oauthUserInfo)
	router.GET("/oauth/upstream/:kind/start", s.upstreamStart)
	router.GET("/oauth/upstream/:kind/callback", s.upstreamCallback)
	router.GET("/media/avatars/:file", s.avatarFile)

	api := router.Group("/api")
	api.GET("/auth/config", s.authConfig)
	api.GET("/auth/me", s.currentUser)
	api.POST("/auth/identify", s.identify)
	api.POST("/auth/register/prepare", s.registerPrepare)
	api.POST("/auth/register/complete", s.registerComplete)
	api.POST("/auth/login/password", s.loginPassword)
	api.POST("/auth/login/mfa", s.loginMFA)
	api.POST("/auth/password-reset/prepare", s.passwordResetPrepare)
	api.POST("/auth/password-reset/complete", s.passwordResetComplete)
	api.POST("/auth/email/resend", s.resendVerificationCode)
	api.POST("/auth/telegram", s.telegramLogin)
	api.POST("/auth/logout", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.logout)
	api.POST("/auth/logout-all", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.logoutAll)
	api.GET("/oauth/consent", s.requireAuth, s.requireSession, s.oauthConsentInfo)
	api.POST("/oauth/consent", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.oauthConsent)
	api.GET("/dashboard", s.requireAuth, s.requirePATScope("profile"), s.dashboard)
	api.GET("/apps", s.requireAuth, s.requirePATScope("apps:read"), s.listApps)
	api.POST("/apps", s.requireAuth, s.requirePATScope("apps:write"), s.requireCSRF, s.sensitiveRateLimit, s.createApp)
	api.GET("/apps/:id", s.requireAuth, s.requirePATScope("apps:read"), s.getApp)
	api.PATCH("/apps/:id", s.requireAuth, s.requirePATScope("apps:write"), s.requireCSRF, s.sensitiveRateLimit, s.updateApp)
	api.DELETE("/apps/:id", s.requireAuth, s.requirePATScope("apps:write"), s.requireCSRF, s.sensitiveRateLimit, s.deleteApp)
	api.POST("/apps/:id/rotate-secret", s.requireAuth, s.requirePATScope("apps:write"), s.requireCSRF, s.sensitiveRateLimit, s.rotateAppSecret)
	api.GET("/authorizations", s.requireAuth, s.requirePATScope("audit:read"), s.listAuthorizations)
	api.GET("/grants", s.requireAuth, s.requirePATScope("grants:read"), s.listGrants)
	api.DELETE("/grants/:id", s.requireAuth, s.requirePATScope("grants:write"), s.requireCSRF, s.sensitiveRateLimit, s.revokeGrant)
	// Downstream services (new-api) persist language preference here so SSO
	// remains the single source of truth. Authenticated by the lifecycle HMAC.
	api.PUT("/internal/locale", s.internalUpdateLocale)
	api.GET("/profile", s.requireAuth, s.requirePATScope("profile"), s.profile)
	api.PATCH("/profile", s.requireAuth, s.requirePATScope("profile:write"), s.requireCSRF, s.sensitiveRateLimit, s.updateProfile)
	api.POST("/profile/emails/prepare", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.prepareProfileEmail)
	api.POST("/profile/emails/complete", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.completeProfileEmail)
	api.DELETE("/profile/bindings/email/:id", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.deleteOwnEmailBinding)
	api.DELETE("/profile/bindings/upstream/:id", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.deleteOwnUpstreamBinding)
	api.POST("/profile/avatar", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.uploadAvatar)
	api.POST("/profile/password", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.changePassword)
	api.POST("/profile/mfa/setup", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.setupMFA)
	api.POST("/profile/mfa/enable", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.enableMFA)
	api.POST("/profile/mfa/disable", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.disableMFA)
	api.GET("/profile/sessions", s.requireAuth, s.requireSession, s.listSessions)
	api.DELETE("/profile/sessions/:id", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.revokeSession)
	api.GET("/profile/tokens", s.requireAuth, s.requireSession, s.listPATs)
	api.POST("/profile/tokens", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.createPAT)
	api.DELETE("/profile/tokens/:id", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.revokePAT)
	api.GET("/profile/audit", s.requireAuth, s.requirePATScope("audit:read"), s.listAudit)
	api.GET("/profile/export", s.requireAuth, s.requireSession, s.exportData)
	api.DELETE("/profile", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.deleteAccount)
	api.POST("/profile/merge/start", s.requireAuth, s.requireSession, s.requireCSRF, s.sensitiveRateLimit, s.startAccountMerge)
	api.GET("/providers", s.listProviders)
	api.Any("/cap/*proxyPath", s.capProxy)

	admin := api.Group("/admin", s.requireAuth, s.requireSession, s.requireAdmin)
	admin.GET("/users", s.adminListUsers)
	admin.GET("/users/:id", s.adminGetUser)
	admin.PATCH("/users/:id", s.requireCSRF, s.sensitiveRateLimit, s.adminUpdateUser)
	admin.DELETE("/users/:id/mfa", s.requireCSRF, s.sensitiveRateLimit, s.adminResetMFA)
	admin.GET("/channels", s.adminListChannels)
	admin.GET("/channels/:kind/bindings", s.adminListChannelBindings)
	admin.DELETE("/bindings/email/:id", s.requireCSRF, s.sensitiveRateLimit, s.adminDeleteEmailBinding)
	admin.DELETE("/bindings/upstream/:id", s.requireCSRF, s.sensitiveRateLimit, s.adminDeleteUpstreamBinding)
	admin.GET("/settings", s.adminGetSettings)
	admin.PATCH("/settings", s.requireCSRF, s.sensitiveRateLimit, s.adminUpdateSettings)
	admin.POST("/settings/email/test", s.requireCSRF, s.sensitiveRateLimit, s.adminTestEmail)
	admin.GET("/providers", s.adminListProviders)
	admin.PATCH("/providers/:id", s.requireCSRF, s.sensitiveRateLimit, s.adminUpdateProvider)
	admin.POST("/providers/:id/test", s.requireCSRF, s.sensitiveRateLimit, s.adminTestProvider)
	admin.GET("/lifecycle/events", s.adminListLifecycleEvents)
	admin.POST("/lifecycle/events/:id/retry", s.requireCSRF, s.sensitiveRateLimit, s.adminRetryLifecycleEvent)

	router.NoRoute(s.serveWeb)
	return router
}

func (s *Server) requestContext(c *gin.Context) {
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("X-Frame-Options", "DENY")
	c.Header("Referrer-Policy", "same-origin")
	c.Header("Content-Security-Policy", "default-src 'self'; img-src 'self' data: https:; style-src 'self' 'unsafe-inline'; script-src 'self' 'wasm-unsafe-eval' https://challenges.cloudflare.com https://telegram.org; worker-src 'self' blob:; frame-src https://challenges.cloudflare.com https://oauth.telegram.org https://telegram.org; connect-src 'self' https://challenges.cloudflare.com")
	c.Header("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	if s.Cfg.CookieSecure {
		c.Header("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
	c.Next()
}

func (s *Server) liveness(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok", "service": "xem-sso"})
}

func (s *Server) readiness(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	sqlDB, err := s.DB.DB()
	if err != nil || sqlDB.PingContext(ctx) != nil || model.SchemaReady(s.DB) != nil || s.OIDCKey == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable"})
		return
	}
	if s.Cfg.RateLimitEnabled && (s.Redis == nil || s.Redis.Ping(ctx).Err() != nil) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "service": "xem-sso", "schema_version": model.CurrentSchemaVersion})
}

func (s *Server) serveWeb(c *gin.Context) {
	path := c.Request.URL.Path
	if strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/oauth/") {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "接口不存在"})
		return
	}
	if path == "/" || strings.HasPrefix(path, "/dashboard") || strings.HasPrefix(path, "/apps") || strings.HasPrefix(path, "/authorizations") || strings.HasPrefix(path, "/grants") || strings.HasPrefix(path, "/profile") || strings.HasPrefix(path, "/admin") || strings.HasPrefix(path, "/consent") || strings.HasPrefix(path, "/login") || strings.HasPrefix(path, "/register") || strings.HasPrefix(path, "/forgot-password") {
		path = "/index.html"
	}
	file := filepath.Join(s.Cfg.WebDir, filepath.Clean(strings.TrimPrefix(path, "/")))
	if stat, err := os.Stat(file); err == nil && !stat.IsDir() {
		c.File(file)
		return
	}
	index := filepath.Join(s.Cfg.WebDir, "index.html")
	if _, err := os.Stat(index); err == nil {
		c.File(index)
		return
	}
	c.String(http.StatusNotFound, "SSO frontend is not built. Run npm install && npm run build in web/.")
}

func (s *Server) currentUser(c *gin.Context) {
	user, session, err := s.sessionUser(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "未登录"})
		return
	}
	if _, err := s.initializeUnknownLocale(c, user, ""); err != nil {
		s.serveError(c, http.StatusInternalServerError, "初始化语言偏好失败")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"user": publicUser(user), "csrf_token": session.CSRFToken}})
}

func (s *Server) requireAuth(c *gin.Context) {
	user, session, err := s.sessionUser(c)
	if err != nil {
		patUser, pat, patErr := s.patUser(c)
		if patErr != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "登录已失效"})
			c.Abort()
			return
		}
		c.Set("user", patUser)
		c.Set("pat", pat)
		c.Next()
		return
	}
	c.Set("user", user)
	c.Set("session", session)
	c.Next()
}

func (s *Server) requireSession(c *gin.Context) {
	if _, ok := c.Get("session"); !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "此操作需要浏览器登录会话"})
		c.Abort()
		return
	}
	c.Next()
}

func (s *Server) requirePATScope(required ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		value, ok := c.Get("pat")
		if !ok {
			c.Next()
			return
		}
		pat := value.(*model.PersonalAccessToken)
		allowed := make(map[string]bool)
		for _, scope := range strings.Fields(pat.Scopes) {
			allowed[scope] = true
		}
		for _, scope := range required {
			if !allowed[scope] {
				c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "PAT 权限不足"})
				c.Abort()
				return
			}
		}
		c.Next()
	}
}

func (s *Server) requireAdmin(c *gin.Context) {
	if s.user(c).Role != "admin" {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "需要管理员权限"})
		c.Abort()
		return
	}
	c.Next()
}

func (s *Server) requireCSRF(c *gin.Context) {
	if _, ok := c.Get("pat"); ok {
		c.Next()
		return
	}
	session, ok := c.MustGet("session").(*model.Session)
	if !ok || session.CSRFToken == "" || c.GetHeader("X-CSRF-Token") != session.CSRFToken {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "CSRF 校验失败"})
		c.Abort()
		return
	}
	c.Next()
}

func (s *Server) patUser(c *gin.Context) (*model.User, *model.PersonalAccessToken, error) {
	authorization := c.GetHeader("Authorization")
	if !strings.HasPrefix(authorization, "Bearer sso_pat_") {
		return nil, nil, errors.New("missing PAT")
	}
	raw := strings.TrimPrefix(authorization, "Bearer ")
	var pat model.PersonalAccessToken
	if err := s.DB.Where("token_hash = ? AND revoked_at IS NULL", security.HashToken(raw)).First(&pat).Error; err != nil {
		return nil, nil, err
	}
	if pat.ExpiresAt != nil && pat.ExpiresAt.Before(time.Now()) {
		return nil, nil, errors.New("expired PAT")
	}
	var user model.User
	if err := s.DB.First(&user, pat.UserID).Error; err != nil || user.Status != "active" {
		return nil, nil, errors.New("invalid PAT user")
	}
	now := time.Now()
	_ = s.DB.Model(&pat).Update("last_used_at", &now).Error
	return &user, &pat, nil
}

func (s *Server) sessionUser(c *gin.Context) (*model.User, *model.Session, error) {
	raw, err := c.Cookie(sessionCookie)
	if err != nil || raw == "" {
		return nil, nil, errors.New("missing session")
	}
	var session model.Session
	if err := s.DB.Where("token_hash = ? AND revoked_at IS NULL", security.HashToken(raw)).First(&session).Error; err != nil {
		return nil, nil, err
	}
	if session.ExpiresAt.Before(time.Now()) {
		now := time.Now()
		s.DB.Model(&session).Update("revoked_at", &now)
		return nil, nil, errors.New("expired session")
	}
	var user model.User
	if err := s.DB.First(&user, session.UserID).Error; err != nil || user.Status != "active" {
		return nil, nil, errors.New("invalid user")
	}
	s.DB.Model(&session).Updates(map[string]any{"last_seen_at": time.Now(), "ip": clientIP(c), "user_agent": c.Request.UserAgent()})
	return &user, &session, nil
}

func (s *Server) createSession(c *gin.Context, user *model.User) (model.Session, error) {
	token, err := security.RandomToken(32)
	if err != nil {
		return model.Session{}, err
	}
	csrf, err := security.RandomToken(24)
	if err != nil {
		return model.Session{}, err
	}
	now := time.Now()
	session := model.Session{UserID: user.ID, TokenHash: security.HashToken(token), CSRFToken: csrf, DeviceName: deviceName(c.Request.UserAgent()), IP: clientIP(c), UserAgent: c.Request.UserAgent(), LastSeenAt: now, ExpiresAt: now.Add(s.Cfg.SessionTTL)}
	if err := s.DB.Create(&session).Error; err != nil {
		return model.Session{}, err
	}
	cookie := &http.Cookie{Name: sessionCookie, Value: token, Path: "/", HttpOnly: true, Secure: s.Cfg.CookieSecure, SameSite: http.SameSiteLaxMode, Expires: session.ExpiresAt}
	http.SetCookie(c.Writer, cookie)
	return session, nil
}

func (s *Server) revokeCurrentSession(c *gin.Context) {
	if session, ok := c.Get("session"); ok {
		now := time.Now()
		s.DB.Model(session.(*model.Session)).Update("revoked_at", &now)
	}
	cookie := &http.Cookie{Name: sessionCookie, Value: "", Path: "/", HttpOnly: true, Secure: s.Cfg.CookieSecure, SameSite: http.SameSiteLaxMode, MaxAge: -1}
	http.SetCookie(c.Writer, cookie)
}

func (s *Server) user(c *gin.Context) *model.User       { return c.MustGet("user").(*model.User) }
func (s *Server) session(c *gin.Context) *model.Session { return c.MustGet("session").(*model.Session) }
func publicUser(user *model.User) gin.H {
	return gin.H{"id": user.ID, "username": user.Username, "display_name": user.DisplayName, "avatar_url": user.AvatarURL, "locale": projectedLocale(user), "mfa_enabled": user.MFAEnabled, "password_configured": user.PasswordConfigured, "role": user.Role, "status": user.Status, "security_email_enabled": user.SecurityEmailEnabled, "created_at": user.CreatedAt, "last_login_at": user.LastLoginAt}
}

func (s *Server) isBootstrapAdminEmail(email string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	for _, allowed := range s.Cfg.BootstrapAdminEmails {
		if email == allowed {
			return true
		}
	}
	return false
}
func clientIP(c *gin.Context) string {
	return c.ClientIP()
}
func deviceName(userAgent string) string {
	if userAgent == "" {
		return "未知设备"
	}
	if strings.Contains(userAgent, "Windows") {
		return "Windows 浏览器"
	}
	if strings.Contains(userAgent, "Mac OS") {
		return "macOS 浏览器"
	}
	if strings.Contains(userAgent, "Android") {
		return "Android 浏览器"
	}
	if strings.Contains(userAgent, "iPhone") {
		return "iPhone 浏览器"
	}
	return "浏览器设备"
}

func loadSigningKey(path string, allowGenerate bool) (*rsa.PrivateKey, error) {
	if data, err := os.ReadFile(path); err == nil {
		block, _ := pem.Decode(data)
		if block == nil {
			return nil, errors.New("invalid OIDC signing key")
		}
		key, parseErr := x509.ParsePKCS1PrivateKey(block.Bytes)
		if parseErr != nil {
			return nil, fmt.Errorf("parse OIDC signing key: %w", parseErr)
		}
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if !allowGenerate {
		return nil, fmt.Errorf("OIDC signing key file %q does not exist; mount a shared key or set SSO_ALLOW_KEY_GENERATION=true for development", path)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generate OIDC signing key: %w", err)
	}
	data := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

func (s *Server) audit(c *gin.Context, action string, userID uint64, metadata string) {
	_ = s.DB.Create(&model.AuditEvent{UserID: userID, Action: action, IP: clientIP(c), UserAgent: c.Request.UserAgent(), Metadata: metadata}).Error
}

func idString(id uint64) string { return strconv.FormatUint(id, 10) }

func (s *Server) serveError(c *gin.Context, status int, message string) {
	c.JSON(status, gin.H{"success": false, "message": message})
}

func validateURL(raw string, allowEmpty bool) bool {
	if strings.TrimSpace(raw) == "" {
		return allowEmpty
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.Fragment == ""
}
