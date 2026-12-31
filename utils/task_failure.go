package utils

import (
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
)

func FindPullFailure(task *ecsTypes.Task) *ecsTypes.Container {
	for i := range task.Containers {
		if strings.Contains(aws.ToString(task.Containers[i].Reason), "CannotPull") {
			return &task.Containers[i]
		}
	}
	return nil
}

func DescribeTaskFailure(task *ecsTypes.Task) *ClientError {
	if container := FindPullFailure(task); container != nil {
		return describePullFailure(aws.ToString(container.Image), aws.ToString(container.Reason))
	}
	stoppedReason := aws.ToString(task.StoppedReason)
	if strings.Contains(stoppedReason, "CannotPull") {
		return describePullFailure("", stoppedReason)
	}

	serverStopped := strings.Contains(stoppedReason, "Host EC2")
	switch task.StopCode {
	case ecsTypes.TaskStopCodeSpotInterruption, ecsTypes.TaskStopCodeTerminationNotice, ecsTypes.TaskStopCodeInfrastructureHealth:
		serverStopped = true
	}
	if serverStopped {
		return &ClientError{
			Message:     "Server was shut down during the run.",
			ClientCause: true,
			Details:     fmt.Sprintf("Server was shut down during the run (%s).", task.StopCode) + detailsSuffix("AWS reason", stoppedReason),
		}
	}

	for _, container := range task.Containers {
		if strings.Contains(aws.ToString(container.Reason), "OutOfMemory") {
			name := aws.ToString(container.Name)
			limit := ""
			if memory := aws.ToString(container.Memory); memory != "" && memory != "0" {
				limit = fmt.Sprintf(" (limit %s MiB)", memory)
			}
			return &ClientError{
				Message:     fmt.Sprintf("%s ran out of memory%s. Increase memory for this run.", clientContainerName(name), limit),
				Details:     fmt.Sprintf("Container %s ran out of memory%s.", name, limit),
				ClientCause: true,
			}
		}
	}

	for _, container := range task.Containers {
		reason := aws.ToString(container.Reason)
		if strings.Contains(reason, "CannotStartContainer") || strings.Contains(reason, "CannotCreateContainer") {
			message := fmt.Sprintf("%s failed to start.", clientContainerName(aws.ToString(container.Name)))
			return &ClientError{Message: message, Details: message + detailsSuffix("AWS reason", reason), ClientCause: true}
		}
	}

	if task.StopCode == ecsTypes.TaskStopCodeUserInitiated {
		return &ClientError{
			Message: "Run was stopped before it finished.",
			Details: "Run was stopped before it finished." + detailsSuffix("Stopped in AWS", stoppedReason),
		}
	}

	for _, name := range []string{"clone", "executor", "browser"} {
		for _, container := range task.Containers {
			if aws.ToString(container.Name) == name && container.ExitCode != nil && *container.ExitCode != 0 {
				return &ClientError{
					Message:     describeExit(name, *container.ExitCode),
					Details:     fmt.Sprintf("Container %s stopped with exit code %d.", name, *container.ExitCode) + detailsSuffix("AWS reason", aws.ToString(container.Reason)),
					ClientCause: true,
					CloneFailed: name == "clone",
				}
			}
		}
	}

	details := make([]string, 0)
	for _, container := range task.Containers {
		if container.HealthStatus == ecsTypes.HealthStatusUnhealthy {
			details = append(details, fmt.Sprintf("Container %s is unhealthy.", aws.ToString(container.Name)))
		}
		if reason := aws.ToString(container.Reason); reason != "" {
			details = append(details, fmt.Sprintf("Container %s stopped.", aws.ToString(container.Name))+detailsSuffix("AWS reason", reason))
		}
	}
	if len(details) == 0 {
		details = append(details, "Unknown reason."+detailsSuffix("AWS reason", stoppedReason))
	}
	return &ClientError{Message: "Run stopped unexpectedly.", Details: strings.Join(details, " ")}
}

func FindExecutionFailure(task *ecsTypes.Task) *ClientError {
	switch task.StopCode {
	case ecsTypes.TaskStopCodeUserInitiated, ecsTypes.TaskStopCodeSpotInterruption,
		ecsTypes.TaskStopCodeTerminationNotice, ecsTypes.TaskStopCodeInfrastructureHealth:
		return DescribeTaskFailure(task)
	}
	for _, container := range task.Containers {
		cloneFailed := aws.ToString(container.Name) == "clone" && aws.ToInt32(container.ExitCode) != 0
		outOfMemory := aws.ToString(container.Name) == "executor" && strings.Contains(aws.ToString(container.Reason), "OutOfMemory")
		if cloneFailed || outOfMemory {
			return DescribeTaskFailure(task)
		}
	}
	return nil
}

func IsCloneResultKnown(task *ecsTypes.Task) bool {
	if aws.ToString(task.LastStatus) == "STOPPED" {
		return true
	}
	for _, container := range task.Containers {
		if aws.ToString(container.Name) == "clone" {
			return container.ExitCode != nil
		}
	}
	return true
}

func clientContainerName(name string) string {
	switch name {
	case "executor":
		return "Test executor"
	case "browser":
		return "Browser"
	}
	return "Container " + name
}

func detailsSuffix(label, details string) string {
	if details == "" {
		return ""
	}
	return fmt.Sprintf(" %s: %s.", label, CleanDetails(details))
}

func describePullFailure(image, reason string) *ClientError {
	name := "container image"
	if image != "" {
		name = fmt.Sprintf("image %s", image)
	}

	lower := strings.ToLower(reason)
	cause := "unknown registry error."
	switch {
	case containsAny(lower, "toomanyrequests", "rate limit"):
		cause = "registry download limit reached."
	case containsAny(lower, "access denied", "accessdenied", "denied:", "unauthorized", "authorization", "authentication", "403 forbidden", "401 unauthorized"):
		cause = "access denied. Check the image name and registry permissions."
	case containsAny(lower, "not found", "manifest unknown", "does not exist", "no matching manifest"):
		cause = "not found. Check the image name and tag."
	case containsAny(lower, "timeout", "no such host", "connection refused", "deadline exceeded"):
		cause = "registry is not responding."
	case containsAny(lower, "no space left"):
		cause = "no free disk space on the ESG server."
	}
	message := fmt.Sprintf("Failed to pull %s: %s", name, cause)
	return &ClientError{Message: message, Details: message + detailsSuffix("Registry response", reason), ClientCause: true}
}

func describeExit(container string, exitCode int32) string {
	switch container {
	case "clone":
		return "Git clone failed. Check the repository URL, branch, and access token."
	case "browser":
		return fmt.Sprintf("Browser stopped unexpectedly (exit code %d).", exitCode)
	}
	hint := ""
	switch exitCode {
	case 126:
		hint = " (the launch command is not executable)"
	case 127:
		hint = " (command not found)"
	case 137:
		hint = " (the process was killed)"
	}
	return fmt.Sprintf("Test executor stopped with exit code %d%s. Check the executor log.", exitCode, hint)
}

func containsAny(text string, parts ...string) bool {
	for _, part := range parts {
		if strings.Contains(text, part) {
			return true
		}
	}
	return false
}
