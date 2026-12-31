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
	"github.com/redis/go-redis/v9"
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

	launchUUIDKey = "launchUUID"
	referenceKey  = "reference"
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

func requestReference(c *gin.Context) string {
	entity, _ := c.Get(config.RouterUUID)
	if m, ok := entity.(*mapper.Mapper); ok {
		return m.RouterUUID
	}
	for _, param := range []string{"uuid", "task", "session"} {
		if id, err := uuid.Parse(c.Param(param)); err == nil {
			return id.String()
		}
	}
	id := c.GetString(referenceKey)
	if id == "" {
		id = uuid.NewString()
		c.Set(referenceKey, id)
	}
	return id
}

func logFailure(l *log.Entry, status int, message string) {
	if status >= http.StatusInternalServerError {
		l.Error(message)
	} else if status == http.StatusNotFound {
		l.Info(message)
	} else {
		l.Warn(message)
	}
}

func APIError(c *gin.Context) {
	c.Next()
	if c.Errors.Last() == nil {
		return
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
		log.WithError(c.Errors.Last()).Warn("Unexpected error in an API request")
		apiErr = utils.InternalApiErr("Internal ESG error.", c.Errors.Last())
	}

	l := log.NewEntry(log.StandardLogger())
	for _, param := range []string{"task", "session"} {
		if id := c.Param(param); id != "" {
			l = l.WithField(config.RouterUUID, id)
		}
	}
	entity, _ := c.Get(config.RouterUUID)
	m, ok := entity.(*mapper.Mapper)
	if ok {
		l = m.LogEntry()
	}
	reference := requestReference(c)
	l = l.WithFields(log.Fields{
		referenceKey: utils.Reference(reference),
		"client":     c.ClientIP(),
		"status":     apiErr.Status,
		"route":      c.FullPath(),
	})
	if user, _, ok := c.Request.BasicAuth(); ok {
		l = l.WithField("user", user)
	}
	if apiErr.Status >= http.StatusInternalServerError {
		l = l.WithField("errorId", reference)
	}
	if apiErr.Cause != nil {
		l = l.WithField("cause", apiErr.Cause)
	}
	if ok && m.Status == mapper.Queued {
		l.Debug("Task is queued")
	} else {
		logFailure(l.WithError(apiErr), apiErr.Status, "API request failed")
	}

	apiErr.SendEncodedResponse(c, reference)
}

func SeleniumError(c *gin.Context) {
	c.Next()

	if c.Errors.Last() == nil {
		return
	}

	l := log.NewEntry(log.StandardLogger())
	queued := false
	if id := c.Param("uuid"); id != "" {
		l = l.WithField(config.RouterUUID, id)
	}
	l = utils.WithLaunchUUID(l, c.GetString(launchUUIDKey))
	enableDebug := true

	if mapperEntity, ok := c.Get(config.RouterUUID); ok {
		if m, ok := mapperEntity.(*mapper.Mapper); ok {
			// Capabilities.EnableDebug by default - false
			queued = m.Status == mapper.Queued
			enableDebug = m.Capabilities != nil && m.Capabilities.EnableDebug.ToPrimitive()
			l = m.LogEntry()
		}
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
		l.WithError(c.Errors.Last()).Warn("Unexpected error in a client request")
		seErr = utils.UnknownErr(fmt.Errorf("Internal ESG error."))
	}

	if user, _, ok := c.Request.BasicAuth(); ok {
		l = l.WithField("user", user)
	}
	reference := requestReference(c)
	l = l.WithFields(log.Fields{
		referenceKey: utils.Reference(reference),
		"client":     c.ClientIP(),
		"status":     seErr.ResponseStatus,
		"error":      seErr.Error(),
		"request":    fmt.Sprintf("%s %s", c.Request.Method, c.FullPath()),
	})
	if queued {
		l.Debug("Session is queued")
	} else if seErr.ResponseStatus == http.StatusConflict && c.FullPath() == "/tasks/:uuid" {
		l.Debug("Run has already stopped")
	} else {
		logFailure(l, seErr.ResponseStatus, fmt.Sprintf("Client request failed (HTTP %d)", seErr.ResponseStatus))
	}

	seErr.SendEncodedResponse(c, enableDebug, reference)
}

func findSession(id string) (*mapper.Mapper, error) {
	if !isValidUUID(id) {
		return nil, redis.Nil
	}
	return mapper.Find(id)
}

func ValidateGenericMapperPresence(c *gin.Context) {
	var seErr *utils.SeleniumError
	mapperEntity, err := findSession(c.Param("uuid"))

	if err != nil && !mapper.IsNotFound(err) {
		seErr = utils.UnknownErr(fmt.Errorf("ESG session storage is not available."))
	} else if err != nil || mapperEntity == nil {
		seErr = utils.NoSuchSessionErr(fmt.Errorf("Session not found or expired."))
	} else if mapperEntity.Status == mapper.Stopped {
		seErr = utils.SessionStoppedErr(fmt.Errorf("%s", mapperEntity.StopMessage()))
	}

	if seErr != nil {
		if mapperEntity != nil {
			c.Set(config.RouterUUID, mapperEntity)
		}

		c.Error(seErr).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	c.Set(config.RouterUUID, mapperEntity)
	c.Next()
}

func ValidateMapperPresence(c *gin.Context) {
	var seErr *utils.SeleniumError
	mapperEntity, err := findSession(c.Param("uuid"))
	if err != nil && !mapper.IsNotFound(err) {
		seErr = utils.UnknownErr(fmt.Errorf("ESG session storage is not available."))
	} else if err != nil || mapperEntity == nil {
		seErr = utils.NoSuchSessionErr(fmt.Errorf("Session not found or expired."))
	} else if mapperEntity.StopReason == mapper.TaskCrashed && c.Request.Method == http.MethodDelete && c.FullPath() == "/session/:uuid" {
		c.JSON(http.StatusOK, gin.H{"value": nil})
		c.Abort()
		return
	} else if mapperEntity.Status == mapper.Queued {
		seErr = utils.NoSuchSessionErr(fmt.Errorf("Session is still starting."))
	} else if mapperEntity.Status == mapper.Stopped {
		seErr = utils.SessionStoppedErr(fmt.Errorf("%s", mapperEntity.StopMessage()))
	}

	if seErr != nil {
		if mapperEntity != nil {
			c.Set(config.RouterUUID, mapperEntity)
		}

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
		seErr := utils.NoSuchSessionErr(fmt.Errorf("Session not found or not ready."))
		c.Error(seErr).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	c.Next()
}

func APIAuthentication(c *gin.Context) {
	username, password, ok := c.Request.BasicAuth()
	if !ok {
		c.Error(utils.AuthApiErr("Username and password are required.")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	if loginlimiter.Blocked(c.Request.Context(), c.ClientIP(), username) {
		securityLog(c, EventLoginRateLimited).WithField("user", username).Warn("Too many failed login attempts")

		c.Error(utils.TooManyRequestsApiErr("Too many failed login attempts. Try again later.")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	apiErr := db.CheckAuth(username, password)
	if apiErr != nil {
		if apiErr.Status >= http.StatusInternalServerError {
			c.Error(apiErr).SetType(gin.ErrorTypePublic)
		} else {
			securityLog(c, EventLoginFailed).WithError(apiErr).WithField("user", username).Warn("Failed to authenticate user")

			loginlimiter.RecordFailure(c.Request.Context(), c.ClientIP(), username)
			c.Error(utils.AuthApiErr(loginFailureMessage(apiErr))).SetType(gin.ErrorTypePublic)
		}
		c.Abort()
		return
	}

	workspace, err := db.GetWorkspace(username)
	if err != nil {
		log.WithError(err).WithField("client", c.ClientIP()).Warn("Failed to resolve workspace")

		c.Error(utils.AuthApiErr("Wrong username or password.")).SetType(gin.ErrorTypePublic)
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
		mapperEntity.LogEntry().WithError(err).Error("Failed to save the last session activity time")
	}

	c.Set(config.RouterUUID, mapperEntity)
	c.Next()
}

func LowLvlAuthentication(c *gin.Context) {
	username, password, ok := c.Request.BasicAuth()
	if !ok {
		securityLog(c, EventAdminLoginFailed).Warn("Auth credentials not found")

		c.Error(utils.AuthApiErr("Username and password are required.")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	accessKey := os.Getenv("API_ACCESS_KEY")
	if accessKey == "" {
		log.WithField("client", c.ClientIP()).Error("Admin API is disabled because API_ACCESS_KEY is not set")

		c.Error(utils.AuthApiErr("Admin API is disabled.")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	usernameValid := secureEqual(username, "root")
	passwordValid := secureEqual(password, accessKey)
	if !usernameValid || !passwordValid {
		securityLog(c, EventAdminLoginFailed).WithField("user", username).Warn("Failed to authenticate user")

		c.Error(utils.AuthApiErr("Wrong username or password.")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	c.Set(AdminAuthKey, true)
}

func loginFailureMessage(apiErr *utils.APIError) string {
	if apiErr == db.ErrUserDeactivated {
		return apiErr.Message
	}
	return "Wrong username or password."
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
		mapperEntity.LogEntry().WithError(err).Error("Failed to release the session lock")
	}
}
