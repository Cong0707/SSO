package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Cong0707/sso/internal/model"
	"github.com/Cong0707/sso/internal/security"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// internalUpdateLocale lets a downstream application (new-api) persist the
// user's language preference in SSO, which is the single source of truth.
// Authentication is the same HMAC secret used for the lifecycle webhook.
func (s *Server) internalUpdateLocale(c *gin.Context) {
	secret := strings.TrimSpace(s.Cfg.LifecycleWebhookSecret)
	if secret == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "internal locale endpoint is not configured"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 4096))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "failed to read payload"})
		return
	}
	if len(body) == 0 || !security.ConstantTimeHMACMatch([]byte(secret), c.GetHeader("X-Xem-Signature-SHA256"), string(body)) {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "invalid signature"})
		return
	}
	var input struct {
		Subject string `json:"sub"`
		Locale  string `json:"locale"`
	}
	if err := json.Unmarshal(body, &input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "invalid payload"})
		return
	}
	input.Subject = strings.TrimSpace(input.Subject)
	if input.Subject == "" || len(input.Subject) > 255 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "invalid subject"})
		return
	}
	locale := normalizeProfileLocale(input.Locale)
	var user model.User
	err = s.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Select("id", "status", "role", "locale", "locale_source", "identity_version", "merged_into_user_id").Where("id = ?", input.Subject).First(&user).Error; err != nil {
			return err
		}
		if user.Status != "active" || user.MergedIntoUserID != nil {
			return gorm.ErrRecordNotFound
		}
		if err := tx.Model(&model.User{}).Where("id = ?", user.ID).
			Updates(map[string]any{"locale": locale, "locale_source": model.LocaleSourceUser}).Error; err != nil {
			return err
		}
		return s.recordLifecycleEvent(tx, user.ID, "profile.updated", map[string]any{"locale": locale})
	})
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "user not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "failed to update locale"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "locale": locale})
}
