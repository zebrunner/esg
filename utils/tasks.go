package utils

import (
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	log "github.com/sirupsen/logrus"
)

func IsTaskFinishedSuccessfully(task *ecsTypes.Task) (bool, *ecsTypes.Container) {
	for i := range task.Containers {
		container := &task.Containers[i]
		// if container's exit code is nil it means that container doesn't even started
		if container.ExitCode == nil || *container.ExitCode != 0 {
			return false, container
		}
	}

	return true, nil
}

func GetContainerExitReason(container *ecsTypes.Container) string {
	reason := ""
	if container.Name == nil {
		return reason
	}

	reason = fmt.Sprintf("Container '%s' stopped.", aws.ToString(container.Name))
	if container.ExitCode != nil {
		reason = fmt.Sprintf("%s Exit code: %v.", reason, *container.ExitCode)
	}
	if container.Reason != nil {
		reason = fmt.Sprintf("%s Reason: %v.", reason, aws.ToString(container.Reason))
	}

	return reason
}

func TaskStopFields(task *ecsTypes.Task) log.Fields {
	fields := log.Fields{}
	if task.StopCode != "" {
		fields["stopCode"] = task.StopCode
	}
	if task.StoppedReason != nil {
		fields["ecsReason"] = *task.StoppedReason
	}
	if arn := aws.ToString(task.ContainerInstanceArn); arn != "" {
		fields["containerInstance"] = arn[strings.LastIndex(arn, "/")+1:]
	}

	containers := make([]string, 0)
	for _, container := range task.Containers {
		details := make([]string, 0)
		if container.HealthStatus == ecsTypes.HealthStatusUnhealthy {
			details = append(details, "unhealthy")
		}
		if container.ExitCode != nil && *container.ExitCode != 0 {
			details = append(details, fmt.Sprintf("exit code %d", *container.ExitCode))
		} else if container.ExitCode == nil && aws.ToString(task.LastStatus) == "STOPPED" {
			details = append(details, "no exit code")
		}
		if reason := aws.ToString(container.Reason); reason != "" {
			details = append(details, reason)
		}
		if len(details) > 0 {
			containers = append(containers, aws.ToString(container.Name)+": "+strings.Join(details, ", "))
		}
	}
	if len(containers) > 0 {
		fields["containers"] = strings.Join(containers, "; ")
	}
	return fields
}
