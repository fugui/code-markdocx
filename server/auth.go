package server

import (
	"log"
	"net/http"
	"strings"
	"time"

	commonAudit "code-common/backend/audit"
	commonAuth "code-common/backend/auth"
	commonModels "code-common/backend/models"
	"code-markdocx/config"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

const standaloneTokenExpireDuration = 24 * time.Hour

// requireAuthenticatedUser 强制校验平台共享 JWT 并确保 UserID > 0，绝不允许匿名或伪造上下文穿透。
func (h *Handlers) requireAuthenticatedUser() gin.HandlerFunc {
	return func(c *gin.Context) {
		tokenString := commonAuth.ExtractToken(c)
		if tokenString == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authorization header or token missing"})
			c.Abort()
			return
		}
		claims, err := commonAuth.ParseToken(tokenString, h.cfg.Auth.JWTSecret)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid token signature"})
			c.Abort()
			return
		}
		if claims.UserID == 0 {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "登录凭据缺少有效用户标识"})
			c.Abort()
			return
		}

		c.Set(commonAuth.ContextClaims, claims)
		commonAuth.SetUserContext(c, &commonAuth.UserContext{
			UserID:     claims.UserID,
			Username:   claims.Username,
			Name:       claims.Name,
			Email:      claims.Email,
			EmployeeID: claims.EmployeeID,
			Roles:      claims.Roles,
		})
		c.Next()
	}
}

func requireOwnerContext(c *gin.Context) (uint, string, string, bool) {
	uc := commonAuth.GetUserContext(c)
	if uc == nil || uc.UserID == 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "请先登录后再访问文档转换服务"})
		return 0, "", "", false
	}
	name := strings.TrimSpace(uc.Name)
	if name == "" {
		name = strings.TrimSpace(uc.Username)
	}
	if name == "" {
		name = strings.TrimSpace(uc.Email)
	}
	return uc.UserID, name, strings.TrimSpace(uc.Email), true
}

func formatOperatorDisplay(userID uint, name, email string) string {
	switch {
	case name != "" && email != "":
		return name + "(" + email + ")"
	case name != "":
		return name
	case email != "":
		return email
	default:
		return "uid:" + strings.TrimSpace(uintToStr(userID))
	}
}

func uintToStr(v uint) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// GetAuthConfig 返回认证模式开关（免密，供独立运行模式下 UnifiedLogin 读取）。
func (h *Handlers) GetAuthConfig(c *gin.Context) {
	authCfg := h.cfg.Auth
	passwordEnabled := authCfg.StandaloneMode || authCfg.PasswordLoginEnabled
	c.JSON(http.StatusOK, gin.H{
		"oauth2_enabled":         authCfg.OAuth2.Enabled,
		"password_login_enabled": passwordEnabled,
		"standalone_mode":        authCfg.StandaloneMode,
	})
}

// Login 独立部署模式下的账密登录接口（免密入口，仅在显式开启且共享 users 表存在时可用）。
func (h *Handlers) Login(c *gin.Context) {
	authCfg := h.cfg.Auth
	if !authCfg.StandaloneMode && !authCfg.PasswordLoginEnabled {
		c.JSON(http.StatusForbidden, gin.H{"error": "本地直接登录已停用，请通过 CodeBench 统一门户访问"})
		return
	}
	if h.db == nil || !h.db.Migrator().HasTable(&commonModels.User{}) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "当前实例未挂载共享用户表，请通过 CodeBench 门户登录"})
		return
	}

	var req struct {
		Username string `json:"username"`
		Email    string `json:"email"`
		Password string `json:"password" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数不合法"})
		return
	}

	identifier := strings.ToLower(strings.TrimSpace(req.Username))
	if identifier == "" {
		identifier = strings.ToLower(strings.TrimSpace(req.Email))
	}
	if identifier == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请输入用户名或邮箱"})
		return
	}

	var user commonModels.User
	if err := h.db.Where("LOWER(username) = ? OR LOWER(email) = ?", identifier, identifier).First(&user).Error; err != nil {
		commonAudit.SetAuditContext(c, config.ModuleKey, "login", commonModels.AuditLevelP2,
			"登录失败: 账号不存在", "user", "", identifier, nil, nil)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "用户名或密码错误"})
		return
	}
	if !user.IsActive {
		c.JSON(http.StatusForbidden, gin.H{"error": "当前账号已被禁用，请联系管理员"})
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(req.Password)); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "用户名或密码错误"})
		return
	}

	roles := user.GetRoles()
	token, err := commonAuth.GenerateTokenWithEmployeeID(
		user.ID,
		user.Username,
		user.Email,
		user.Name,
		user.EmployeeID,
		user.IsSuperAdmin(),
		roles,
		h.cfg.Auth.JWTSecret,
		standaloneTokenExpireDuration,
	)
	if err != nil {
		log.Printf("[%s] 生成登录凭证失败: %v", config.ServiceName, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "生成登录凭证失败"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"token": token,
		"user": gin.H{
			"user_id":     user.ID,
			"username":    user.Username,
			"name":        user.Name,
			"email":       user.Email,
			"employee_id": user.EmployeeID,
			"roles":       roles,
		},
	})
}

// GetMe 返回当前已认证用户的身份信息。
func (h *Handlers) GetMe(c *gin.Context) {
	uc := commonAuth.GetUserContext(c)
	if uc == nil || uc.UserID == 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"user_id":     uc.UserID,
		"username":    uc.Username,
		"name":        uc.Name,
		"email":       uc.Email,
		"employee_id": uc.EmployeeID,
		"roles":       uc.Roles,
	})
}
