package handlers

import (
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/cachemaps/mapper"
	"github.com/zebrunner/esg/cachemaps/utilsmap"
	"github.com/zebrunner/esg/config"
	"github.com/zebrunner/esg/db"
	"github.com/zebrunner/esg/utils"
)

const (
	launchUUIDKey = "launchUUID"
	referenceKey  = "reference"
)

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
		apiErr = utils.UnknownApiErr("An unknown error occurred in ESG. Give the reference ID to your ESG administrator.")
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
		seErr = utils.UnknownErr(fmt.Errorf("An unknown error occurred in ESG. Give the reference ID to your ESG administrator."))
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
	} else {
		logFailure(l, seErr.ResponseStatus, fmt.Sprintf("ESG answered a client request with an error (HTTP %d)", seErr.ResponseStatus))
	}

	seErr.SendEncodedResponse(c, enableDebug, reference)
}

func ValidateGenericMapperPresence(c *gin.Context) {
	uuid := c.Param("uuid")

	var seErr *utils.SeleniumError
	mapperEntity, err := mapper.Find(uuid)

	if err != nil && !mapper.IsNotFound(err) {
		seErr = utils.UnknownErr(fmt.Errorf("The session is not available because ESG cannot reach its session storage."))
	} else if err != nil || mapperEntity == nil {
		seErr = utils.NoSuchSessionErr(fmt.Errorf("The session was not found. It may have ended some time ago, or the session ID is wrong."))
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
	uuid := c.Param("uuid")

	var seErr *utils.SeleniumError
	mapperEntity, err := mapper.Find(uuid)
	if err != nil && !mapper.IsNotFound(err) {
		seErr = utils.UnknownErr(fmt.Errorf("The session is not available because ESG cannot reach its session storage."))
	} else if err != nil || mapperEntity == nil {
		seErr = utils.NoSuchSessionErr(fmt.Errorf("The session was not found. It may have ended some time ago, or the session ID is wrong."))
	} else if mapperEntity.Status == mapper.Queued {
		seErr = utils.NoSuchSessionErr(fmt.Errorf("The session is still starting and cannot receive commands yet."))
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
		seErr := utils.NoSuchSessionErr(fmt.Errorf("The session was not found or is not ready."))
		c.Error(seErr).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	c.Next()
}

func APIAuthentication(c *gin.Context) {
	username, password, ok := c.Request.BasicAuth()
	if !ok {
		c.Error(utils.AuthApiErr("Provide a username and password.")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	apiErr := db.CheckAuth(username, password)
	if apiErr != nil {
		c.Error(apiErr).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}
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
		c.Error(utils.AuthApiErr("Provide a username and password.")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}

	if username != "root" || password != os.Getenv("API_ACCESS_KEY") {
		c.Error(utils.AuthApiErr("The username or password is incorrect.")).SetType(gin.ErrorTypePublic)
		c.Abort()
		return
	}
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
