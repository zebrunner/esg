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
			Message:     "The server that was running this session was shut down. The test did not cause this.",
			ClientCause: true,
			Details:     fmt.Sprintf("AWS shut down the server that was running this session (%s).", task.StopCode) + detailsSuffix("AWS reason", stoppedReason),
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
				Message:     fmt.Sprintf("The %s ran out of memory%s. Increase the memory setting for this run.", clientContainerName(name), limit),
				Details:     fmt.Sprintf("The %s container ran out of memory and was stopped%s.", name, limit),
				ClientCause: true,
			}
		}
	}

	for _, container := range task.Containers {
		reason := aws.ToString(container.Reason)
		if strings.Contains(reason, "CannotStartContainer") || strings.Contains(reason, "CannotCreateContainer") {
			message := fmt.Sprintf("The %s container could not start.", clientContainerName(aws.ToString(container.Name)))
			return &ClientError{Message: message, Details: message + detailsSuffix("AWS reason", reason), ClientCause: true}
		}
	}

	if task.StopCode == ecsTypes.TaskStopCodeUserInitiated {
		return &ClientError{
			Message: "The run was stopped before it finished.",
			Details: "The run was stopped in AWS before it finished." + detailsSuffix("AWS reason", stoppedReason),
		}
	}

	for _, name := range []string{"clone", "executor", "browser"} {
		for _, container := range task.Containers {
			if aws.ToString(container.Name) == name && container.ExitCode != nil && *container.ExitCode != 0 {
				return &ClientError{
					Message:     describeExit(name, *container.ExitCode),
					Details:     fmt.Sprintf("The %s container stopped with exit code %d.", name, *container.ExitCode) + detailsSuffix("AWS reason", aws.ToString(container.Reason)),
					ClientCause: true,
					CloneFailed: name == "clone",
				}
			}
		}
	}

	details := make([]string, 0)
	for _, container := range task.Containers {
		if container.HealthStatus == ecsTypes.HealthStatusUnhealthy {
			details = append(details, fmt.Sprintf("The %s container did not become healthy.", aws.ToString(container.Name)))
		}
		if reason := aws.ToString(container.Reason); reason != "" {
			details = append(details, fmt.Sprintf("The %s container stopped.", aws.ToString(container.Name))+detailsSuffix("AWS reason", reason))
		}
	}
	if len(details) == 0 {
		details = append(details, "The run stopped for an unknown reason."+detailsSuffix("AWS reason", stoppedReason))
	}
	return &ClientError{Message: "The run stopped unexpectedly.", Details: strings.Join(details, " ")}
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

func IsExecutionResultKnown(task *ecsTypes.Task) bool {
	if aws.ToString(task.LastStatus) == "STOPPED" {
		return true
	}
	if task.StopCode == "" {
		return false
	}
	for _, container := range task.Containers {
		name := aws.ToString(container.Name)
		if (name == "clone" || name == "executor") && container.ExitCode == nil {
			return false
		}
	}
	return true
}

func clientContainerName(name string) string {
	if name == "executor" {
		return "test executor"
	}
	return name
}

func detailsSuffix(label, details string) string {
	if details == "" {
		return ""
	}
	return fmt.Sprintf(" %s: %s.", label, CleanDetails(details))
}

func describePullFailure(image, reason string) *ClientError {
	name := "The container image"
	if image != "" {
		name = fmt.Sprintf("The container image %s", image)
	}

	lower := strings.ToLower(reason)
	cause := "could not be downloaded."
	switch {
	case containsAny(lower, "toomanyrequests", "rate limit"):
		cause = "could not be downloaded because its registry limits the number of downloads."
	case containsAny(lower, "access denied", "accessdenied", "denied:", "unauthorized", "authorization", "authentication", "403 forbidden", "401 unauthorized"):
		cause = "could not be downloaded because its registry denied access. Check the image name and the registry permissions."
	case containsAny(lower, "not found", "manifest unknown", "does not exist", "no matching manifest"):
		cause = "was not found. Check the image name and tag."
	case containsAny(lower, "timeout", "no such host", "connection refused", "deadline exceeded"):
		cause = "could not be downloaded because its registry did not respond."
	case containsAny(lower, "no space left"):
		cause = "could not be downloaded because the ESG server has no free disk space."
	}
	message := fmt.Sprintf("%s %s", name, cause)
	return &ClientError{Message: message, Details: message + detailsSuffix("Registry answer", reason), ClientCause: true}
}

func describeExit(container string, exitCode int32) string {
	switch container {
	case "clone":
		return "The Git repository or additional files could not be downloaded. Check the repository URL, branch, and access token."
	case "browser":
		return fmt.Sprintf("The browser stopped unexpectedly (exit code %d).", exitCode)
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
	return fmt.Sprintf("The test executor stopped with exit code %d%s. Check the executor log for details.", exitCode, hint)
}

func containsAny(text string, parts ...string) bool {
	for _, part := range parts {
		if strings.Contains(text, part) {
			return true
		}
	}
	return false
}
