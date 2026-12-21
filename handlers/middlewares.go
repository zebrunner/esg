package handlers

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/cachemaps/loginlimiter"
	"github.com/zebrunner/esg/cachemaps/mapper"
	"github.com/zebrunner/esg/cachemaps/utilsmap"
	"github.com/zebrunner/esg/config"
	"github.com/zebrunner/esg/db"
	"github.com/zebrunner/esg/utils"
)

const (
	AuthWorkspaceKey = "_authWorkspace"
	AdminAuthKey     = "_adminAuth"
	AdminTargetKey   = "_adminTarget"
)

const (
	SecurityEventField     = "security_event"
	EventLoginFailed       = "login_failed"
	EventLoginRateLimited  = "login_rate_limited"
	EventAdminLoginFailed  = "admin_login_failed"
	EventAdminAction       = "admin_action"
	EventWorkspaceMismatch = "workspace_mismatch"
	EventInvalidID         = "invalid_id"
	EventScannerProbe      = "scanner_probe"
	EventUnknownRoute      = "unknown_route"
)

const maxLoggedValueLength = 200

var (
	scannerPathParts = []string{
		"/.env", "/.git", "/.svn", "/.aws", "/.ssh", "/.ds_store", "/.htaccess", "/.htpasswd",
		"/wp-", "/wordpress", "/phpmyadmin", "/pma", "/vendor/phpunit", "/actuator",
		"/cgi-bin", "/server-status", "/config.json", "/debug/", "/console",
	}
	scannerPathSuffixes = []string{
		".php", ".asp", ".aspx", ".jsp", ".cgi", ".sql", ".bak", ".zip", ".tar.gz",
	}
)

func UnknownRoute(c *gin.Context) {
	path := c.Request.URL.Path
	event := EventUnknownRoute
	if isScannerPath(path) {
		event = EventScannerProbe
	}

	securityLog(c, event).WithFields(log.Fields{
		"method":     c.Request.Method,
		"path":       truncate(path),
		"user_agent": truncate(c.Request.UserAgent()),
	}).Info("Request to unknown route")
}

func isScannerPath(path string) bool {
	lowerPath := strings.ToLower(path)
	for _, part := range scannerPathParts {
		if strings.Contains(lowerPath, part) {
			return true
		}
	}
	for _, suffix := range scannerPathSuffixes {
		if strings.HasSuffix(lowerPath, suffix) {
			return true
		}
	}
	return false
}

func truncate(value string) string {
	if len(value) > maxLoggedValueLength {
		return value[:maxLoggedValueLength]
	}
	return value
}

func securityLog(c *gin.Context, event string) *log.Entry {
	fields := log.Fields{
		SecurityEventField: event,
		"client":           c.ClientIP(),
	}
	if workspace := c.GetString(AuthWorkspaceKey); workspace != "" {
		fields["workspace"] = workspace
	}
	return log.WithFields(fields)
}

func AdminAudit(c *gin.Context) {
	c.Next()
	if !c.GetBool(AdminAuthKey) {
		return
	}

	entry := securityLog(c, EventAdminAction).WithFields(log.Fields{
		"method": c.Request.Method,
		"path":   truncate(c.Request.URL.Path),
		"status": c.Writer.Status(),
	})
	target := c.GetString(AdminTargetKey)
	if target == "" {
		target = c.Param("username")
	}
	if target == "" {
		target = c.Query("workspace")
	}
	if target != "" {
		entry = entry.WithField("target", truncate(target))
	}
	entry.Info("Admin action")
}

func APIError(c *gin.Context) {
	c.Next()
	if c.Errors.Last() == nil {
		return
	}

	for _, err := range c.Errors {
		log.WithFields(log.Fields{
			"client": c.ClientIP(),
		}).WithError(err).Warn("API error received")
	}

	var apiErr *utils.APIError

	publicError := c.Errors.ByType(gin.ErrorTypePublic).Last()
	if publicError != nil {
		passedApiErr, ok := publicError.Err.(*utils.APIError)
		if ok {
			apiErr = passedApiErr
		}
	}

	if apiErr == nil {
		log.Debug("APIError(): intercepted error is either not public or not Api Error type. Setting default values...")
		apiErr = utils.InternalApiErr("internal server error", c.Errors.Last())
	}

	if apiErr.Status >= http.StatusInternalServerError {
		apiErr.ErrorID = uuid.NewString()
		log.WithError(apiErr.Cause).WithFields(log.Fields{
			"error_id": apiErr.ErrorID,
			"client":   c.ClientIP(),
			"method":   c.Request.Method,
			"path":     truncate(c.Request.URL.Path),
		}).Error(apiErr.Message)
	}

	log.WithFields(log.Fields{
		"client":   c.ClientIP(),
		"status":   apiErr.Status,
		"response": apiErr.Message,
	}).Warn("Error response response")

	apiErr.SendEncodedResponse(c)
}

func SeleniumError(c *gin.Context) {
	c.Next()

	if c.Errors.Last() == nil {
		return
	}

	l := log.NewEntry(log.StandardLogger())
	enableDebug := true

	if mapperEntity, ok := c.Get(config.RouterUUID); ok {
		if m, ok := mapperEntity.(*mapper.Mapper); ok {
			// Capabilities.EnableDebug by default - false
			enableDebug = m.Capabilities.EnableDebug.ToPrimitive()
			l = l.WithField(config.RouterUUID, m.RouterUUID)
			if current := m.CurrentUUID(); current != m.RouterUUID {
				l = l.WithField(config.ChildUUIDKey, current)
			}
			if m.TaskId != "" {
				l = l.WithField(config.TaskIdKey, m.TaskId)
			}
			if m.SessionID != "" {
				l = l.WithField(config.SessionIdKey, m.SessionID)
			}
		}
	}

	for _, err := range c.Errors {
		l.WithError(err).Debug("Selenium error received")
	}

	var seErr *utils.SeleniumError

	publicError := c.Errors.ByType(gin.ErrorTypePublic).Last()
	if publicError != nil {
		passedSeErr, ok := publicError.Err.(*utils.SeleniumError)
		if ok {
			seErr = passedSeErr
		}
	}

	if seErr == nil {
		l.Debug("SeleniumError(): intercepted error is either not public or not Selenium type error. Setting default values...")
		seErr = utils.UnknownErr(fmt.Errorf("internal server error"))
	}

	l.WithFields(log.Fields{
		"status":  seErr.ResponseStatus,
		"error":   seErr.Error(),
		"debug":   enableDebug,
		"request": fmt.Sprintf("%s: %s", c.Request.Method, c.Request.URL.Path),
	}).Warn("Error sent to selenium")

	seErr.SendEncodedResponse(c, enableDebug)
}

func ValidateGenericMapperPresence(c *gin.Context) {
	uuid := c.Param("uuid")

	var seErr *utils.SeleniumError
	mapperEntity, err := mapper.Find(uuid)

	if err != nil || mapperEntity == nil {
		seErr = utils.NoSuchSessionErr(fmt.Errorf("session timed out or not found"))
	} else if mapperEntity.Status == mapper.Stopped {
		seErr = utils.SessionStoppedErr(fmt.Errorf("%s", mapperEntity.StopReason))
	}

	if seErr != nil {
		log.WithField(config.RouterUUID, uuid).WithError(seErr).Error("can't access session")

		c.Error(seErr).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	c.Set(config.RouterUUID, mapperEntity)
	c.Next()
}

func ValidateMapperPresence(c *gin.Context) {
	uuid := c.Param("uuid")

	var seErr *utils.SeleniumError
	mapperEntity, err := mapper.Find(uuid)
	if err != nil || mapperEntity == nil {
		seErr = utils.NoSuchSessionErr(fmt.Errorf("session timed out or not found"))
	} else if mapperEntity.Status == mapper.Queued {
		seErr = utils.NoSuchSessionErr(fmt.Errorf("session creation is in queue"))
	} else if mapperEntity.Status == mapper.Stopped {
		seErr = utils.SessionStoppedErr(fmt.Errorf("%s", mapperEntity.StopReason))
	}

	if seErr != nil {
		log.WithField(config.RouterUUID, uuid).WithError(seErr).Error("can't access session")

		c.Error(seErr).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	c.Set(config.RouterUUID, mapperEntity)
	c.Next()
}

// Must be used only after ValidateMapperPresence() func
func ValidateSessionStatus(c *gin.Context) {
	mapperEntity := c.MustGet(config.RouterUUID).(*mapper.Mapper)
	if mapperEntity.SessionID == "" {
		seErr := utils.NoSuchSessionErr(fmt.Errorf("session not found"))
		c.Error(seErr).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	c.Next()
}

func APIAuthentication(c *gin.Context) {
	username, password, ok := c.Request.BasicAuth()
	if !ok {
		log.WithField("client", c.ClientIP()).Warn("Auth credentials not found")

		c.Error(utils.AuthApiErr("auth credentials not found")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	if loginlimiter.Blocked(c.Request.Context(), c.ClientIP(), username) {
		securityLog(c, EventLoginRateLimited).WithField("user", username).Warn("Too many failed login attempts")

		c.Error(utils.TooManyRequestsApiErr("too many failed login attempts")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	apiErr := db.CheckAuth(username, password)
	if apiErr != nil {
		if apiErr.Status == http.StatusInternalServerError {
			log.WithError(apiErr).WithFields(log.Fields{
				"client": c.ClientIP(),
				"user":   username,
			}).Warn("Failed to authenticate user")

			c.Error(utils.InternalApiErr("failed to check credentials", apiErr)).SetType(gin.ErrorTypePublic)
		} else {
			securityLog(c, EventLoginFailed).WithError(apiErr).WithField("user", username).Warn("Failed to authenticate user")

			loginlimiter.RecordFailure(c.Request.Context(), c.ClientIP(), username)
			c.Error(utils.AuthApiErr("invalid username or password")).SetType(gin.ErrorTypePublic)
		}
		c.Abort()
		return
	}

	workspace, err := db.GetWorkspace(username)
	if err != nil {
		log.WithError(err).WithField("client", c.ClientIP()).Warn("Failed to resolve workspace")

		c.Error(utils.AuthApiErr("invalid username or password")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	c.Set(AuthWorkspaceKey, workspace)
}

func UpdateLastAccessTime(c *gin.Context) {
	mapperEntity := c.MustGet(config.RouterUUID).(*mapper.Mapper)

	accessedAt := time.Now()
	mapperEntity.AccessedAt = &accessedAt
	_, err := mapper.UpdateAccessedAt(mapperEntity.RouterUUID, accessedAt)
	if err != nil {
		log.WithField(config.SessionIdKey, mapperEntity.SessionID).WithField(config.RouterUUID, mapperEntity.RouterUUID).WithError(err).Error("Failed to update last access time")
	}

	c.Set(config.RouterUUID, mapperEntity)
	c.Next()
}

func LowLvlAuthentication(c *gin.Context) {
	username, password, ok := c.Request.BasicAuth()
	if !ok {
		securityLog(c, EventAdminLoginFailed).Warn("Auth credentials not found")

		c.Error(utils.AuthApiErr("auth credentials not found")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	accessKey := os.Getenv("API_ACCESS_KEY")
	if accessKey == "" {
		log.WithField("client", c.ClientIP()).Error("Admin API is disabled because API_ACCESS_KEY is not set")

		c.Error(utils.AuthApiErr("admin API is disabled")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	usernameValid := secureEqual(username, "root")
	passwordValid := secureEqual(password, accessKey)
	if !usernameValid || !passwordValid {
		securityLog(c, EventAdminLoginFailed).WithField("user", username).Warn("Failed to authenticate user")

		c.Error(utils.AuthApiErr("provided credentials not valid")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	c.Set(AdminAuthKey, true)
}

func secureEqual(actual, expected string) bool {
	actualHash := sha256.Sum256([]byte(actual))
	expectedHash := sha256.Sum256([]byte(expected))
	return subtle.ConstantTimeCompare(actualHash[:], expectedHash[:]) == 1
}

// #1056: Small chance of double shaping on generic task abort
func LockGenericTaskCache(c *gin.Context) {
	mapperEntity := c.MustGet(config.RouterUUID).(*mapper.Mapper)

	for {
		if ok := utilsmap.AcquireLock(mapperEntity.RouterUUID); ok {
			break
		}
		time.Sleep(10 * time.Second)
	}

	c.Next()

	err := utilsmap.ReleaseLock(mapperEntity.RouterUUID)
	if err != nil {
		log.WithField(config.RouterUUID, mapperEntity.RouterUUID).WithError(err).Error("Failed to release lock for mapper cache!")
	}
}
