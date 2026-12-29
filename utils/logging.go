package utils

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
)

func WithLaunchUUID(l *log.Entry, launchUUID string) *log.Entry {
	if id, err := uuid.Parse(launchUUID); err == nil && id != uuid.Nil {
		return l.WithField("launchUUID", id.String())
	}
	return l
}

func TraceLogFromating(param gin.LogFormatterParams) string {
	path, _, _ := strings.Cut(param.Path, "?")
	log.WithFields(log.Fields{
		"code":    param.StatusCode,
		"latency": param.Latency,
		"client":  param.ClientIP,
		"method":  param.Method,
		"path":    path,
	}).Trace("HTTP request completed")
	return ""
}
