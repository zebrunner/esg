package utils

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

type APIError struct {
	Status  int
	Message string
	Cause   error
}

func (apiErr *APIError) Error() string {
	return apiErr.Message
}

func (apiErr *APIError) SendEncodedResponse(c *gin.Context, referenceID string) {
	response := gin.H{
		"error": WithReference(apiErr.Message, referenceID),
	}
	if apiErr.Status >= http.StatusInternalServerError {
		response["errorId"] = referenceID
	}
	c.JSON(apiErr.Status, response)
}

func InternalApiErr(message string, cause error) *APIError {
	return &APIError{
		Status:  http.StatusInternalServerError,
		Message: message,
		Cause:   cause,
	}
}

func AuthApiErr(message string) *APIError {
	return &APIError{
		Status:  http.StatusUnauthorized,
		Message: message,
	}
}

func TooManyRequestsApiErr(message string) *APIError {
	return &APIError{
		Status:  http.StatusTooManyRequests,
		Message: message,
	}
}

func InvalidApiRequestErr(message string) *APIError {
	return &APIError{
		Status:  http.StatusBadRequest,
		Message: fmt.Sprintf("Invalid request body: %v", message),
	}
}

func NotFoundApiErr(message string) *APIError {
	return &APIError{
		Status:  http.StatusNotFound,
		Message: message,
	}
}

type SeleniumError struct {
	ResponseStatus int
	Name           string
	MainErr        error
	DebugInfo      []string
}

func Reference(id string) string {
	reference, _, _ := strings.Cut(id, "-")
	return reference
}

func WithReference(message, id string) string {
	return fmt.Sprintf("%s. Reference ID %s.", strings.TrimSuffix(message, "."), Reference(id))
}

func (seErr *SeleniumError) Error() string {
	return fmt.Sprintf("%s: %s", seErr.Name, seErr.Message(true))
}

func (seErr *SeleniumError) Message(enableDebug bool) string {
	message := seErr.MainErr.Error()
	if !enableDebug {
		return message
	}
	for _, info := range seErr.DebugInfo {
		if strings.HasPrefix(info, strings.TrimSuffix(message, ".")) {
			message = info
		} else if !strings.Contains(message, strings.TrimSuffix(info, ".")) {
			message = strings.TrimSuffix(message, ".") + ". " + info
		}
	}
	return message
}

func (seErr *SeleniumError) SendEncodedResponse(c *gin.Context, enableDebug bool, referenceID string) {
	c.JSON(seErr.ResponseStatus, gin.H{
		"value": gin.H{
			"error":   seErr.Name,
			"message": WithReference(seErr.Message(enableDebug), referenceID),
		},
	})
}

func CreationErr(err error, extraInfo ...string) *SeleniumError {
	return &SeleniumError{
		ResponseStatus: http.StatusInternalServerError,
		Name:           "session not created",
		MainErr:        err,
		DebugInfo:      extraInfo,
	}
}

func InvalidArgErr(err error, extraInfo ...string) *SeleniumError {
	return &SeleniumError{
		ResponseStatus: http.StatusBadRequest,
		Name:           "invalid argument",
		MainErr:        err,
		DebugInfo:      extraInfo,
	}
}

func UnknownErr(err error, extraInfo ...string) *SeleniumError {
	return &SeleniumError{
		ResponseStatus: http.StatusInternalServerError,
		Name:           "unknown error",
		MainErr:        err,
		DebugInfo:      extraInfo,
	}
}

func NoSuchSessionErr(err error, extraInfo ...string) *SeleniumError {
	return &SeleniumError{
		ResponseStatus: http.StatusNotFound,
		Name:           "invalid session id",
		MainErr:        err,
		DebugInfo:      extraInfo,
	}
}

func SessionStoppedErr(err error, extraInfo ...string) *SeleniumError {
	return &SeleniumError{
		ResponseStatus: http.StatusConflict,
		Name:           "session stopped",
		MainErr:        err,
		DebugInfo:      extraInfo,
	}
}

func TooManyRequestsErr(err error, extraInfo ...string) *SeleniumError {
	return &SeleniumError{
		ResponseStatus: http.StatusTooManyRequests,
		Name:           "too many requests",
		MainErr:        err,
		DebugInfo:      extraInfo,
	}
}

func AuthErr(err error, extraInfo ...string) *SeleniumError {
	return &SeleniumError{
		ResponseStatus: http.StatusUnauthorized,
		Name:           "invalid credentials",
		MainErr:        err,
		DebugInfo:      extraInfo,
	}
}
