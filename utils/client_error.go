package utils

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/aws/smithy-go"
)

const maxDetailsLength = 400

var urlCredentials = regexp.MustCompile(`://[^/@\s]+@`)

type ClientError struct {
	Message     string
	Details     string
	Cause       error
	ClientCause bool
	CloneFailed bool
}

func (e *ClientError) Error() string {
	if e.Details != "" {
		return e.Details
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return e.Message
}

func (e *ClientError) Unwrap() error {
	return e.Cause
}

func AsClientError(err error, message string) *ClientError {
	var clientErr *ClientError
	if errors.As(err, &clientErr) {
		return clientErr
	}
	return &ClientError{Message: message, Details: strings.TrimSuffix(message, ".") + ". " + CleanDetails(err.Error()) + ".", Cause: err}
}

func CleanDetails(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	text = urlCredentials.ReplaceAllString(text, "://***@")
	return Truncate(strings.TrimSuffix(text, "."), maxDetailsLength)
}

func AwsErrorMessage(err error) string {
	var awsErr smithy.APIError
	if !errors.As(err, &awsErr) {
		return "ESG could not get a valid answer from AWS"
	}
	switch code := awsErr.ErrorCode(); code {
	case "ClientException", "InvalidParameterException":
		return "AWS rejected the request: " + CleanDetails(awsErr.ErrorMessage())
	case "AccessDeniedException", "UnauthorizedOperation", "UnrecognizedClientException", "ExpiredTokenException":
		return fmt.Sprintf("The ESG server does not have the required AWS permissions (%s)", code)
	default:
		return fmt.Sprintf("AWS returned the error %s", code)
	}
}
