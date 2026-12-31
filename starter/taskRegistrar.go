package starter

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/cachemaps/mapper"
	"github.com/zebrunner/esg/cachemaps/resourcesToAllocate"
	"github.com/zebrunner/esg/capabilities"
	"github.com/zebrunner/esg/config"
	"github.com/zebrunner/esg/environment"
	"github.com/zebrunner/esg/service"
	"github.com/zebrunner/esg/utils"
)

const runTaskTimeout = 2 * time.Minute

type registerWaitRequest struct {
	mu                sync.Mutex
	attempts          int
	lastFailure       *utils.ClientError
	NonEssentialErrCh chan error
	EssentialErrCh    chan error
	ResponseCh        chan string
}

func registrationFailure(err error, caps *capabilities.Capabilities) *utils.ClientError {
	noCapacity := func(details string) *utils.ClientError {
		return &utils.ClientError{Message: "No free capacity in the ESG cluster.", Details: details, ClientCause: true}
	}
	reason := err.Error()
	switch reason {
	case "RESOURCE:MEMORY", "RESOURCE:CPU":
		return noCapacity(fmt.Sprintf("No server has enough free resources (%s). Required: %d CPU units, %d MiB of memory.", reason, caps.Cpu.ToPrimitive(), caps.Memory.ToPrimitive()))
	case "RESOURCE:ENI", "RESOURCE:PORTS":
		return noCapacity(fmt.Sprintf("No server has free network ports or interfaces (%s).", reason))
	}
	if strings.Contains(reason, "Tasks provisioning capacity limit exceeded") {
		return noCapacity("AWS limit of tasks waiting for a server is reached.")
	}
	if isPermanentAwsError(err) {
		return &utils.ClientError{Message: "Failed to start because of an ESG configuration error. Contact your ESG administrator.", Details: utils.AwsErrorMessage(err) + "."}
	}
	if strings.Contains(reason, "ThrottlingException: Rate exceeded") {
		return &utils.ClientError{Details: "AWS request rate limit is reached."}
	}
	var awsErr smithy.APIError
	if errors.As(err, &awsErr) {
		return &utils.ClientError{Details: utils.AwsErrorMessage(err) + "."}
	}
	return &utils.ClientError{Details: fmt.Sprintf("AWS could not start the task: %s.", utils.CleanDetails(reason))}
}

func isPermanentAwsError(err error) bool {
	var awsErr smithy.APIError
	if !errors.As(err, &awsErr) {
		return false
	}
	switch awsErr.ErrorCode() {
	case "AccessDeniedException", "ClusterNotFoundException":
		return true
	}
	return false
}

func sleepOrDone(ctx context.Context, duration time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(duration):
	}
}

// getPlacementStrategy returns the placement strategy based on retry attempt
// Attempts 0-1: binpack by memory
// Attempts 2-3: binpack by cpu
// Attempts 4+: no placement strategy (let ECS decide)
func getPlacementStrategy(attempt int) ([]ecsTypes.PlacementStrategy, string) {
	switch {
	case attempt < 2:
		return []ecsTypes.PlacementStrategy{
			{
				Field: aws.String("memory"),
				Type:  ecsTypes.PlacementStrategyTypeBinpack,
			},
		}, "binpack:memory"
	case attempt < 4:
		return []ecsTypes.PlacementStrategy{
			{
				Field: aws.String("cpu"),
				Type:  ecsTypes.PlacementStrategyTypeBinpack,
			},
		}, "binpack:cpu"
	default:
		return nil, "none"
	}
}

func registerTask(ctx context.Context, env *environment.ExecutionEnvironment, routerUUID string, waitRequest *registerWaitRequest) {
	svc := ecs.NewFromConfig(service.AwsCfg)

	l := log.WithFields(log.Fields{config.RouterUUID: routerUUID, "family": env.TaskDefinitionFamily, "capacityProvider": env.CapacityProvider})
	l = utils.WithLaunchUUID(l, env.Capabilities.LaunchUUID.ToPrimitive())
	family, err := env.GetFamilyRevision()
	if err != nil {
		utils.SendToChanIfNotBlocked(waitRequest.EssentialErrCh, fmt.Errorf("image not found: '%s'", env.TaskDefinitionFamily))
		l.WithError(err).Debug("Task definition lookup failed")

		return
	}

	// TODO: explicitly minimize errors range to wait only by well-known reasons aka RESOURCE:CPU etc
	// [VD] "i" retry should be ~15 if instances can be started in 1 min and 25 if ~2 min
	var essentialError error
	var resourceAllocationEntity *resourcesToAllocate.ResourcesToAllocate
	var lastPlacementStrategy string
	reportedFailures := make(map[string]bool)
out:
	for i := 0; true; i++ {
		attemptID := uuid.New().String()[:8]
		placementStrategy, strategyName := getPlacementStrategy(i)

		// Log only when placement strategy changes (skip first attempt)
		if i > 0 && strategyName != lastPlacementStrategy {
			l.WithFields(log.Fields{"attempt": i + 1, "strategy": strategyName}).Debug("Placement strategy changed")
		}
		lastPlacementStrategy = strategyName

		l := l.WithFields(log.Fields{"registrationAttempt": i + 1, "attemptID": attemptID, "strategy": strategyName})

		runTaskInput := &ecs.RunTaskInput{
			Cluster:                  aws.String(config.Conf.AwsCluster),
			TaskDefinition:           aws.String(family),
			Overrides:                &ecsTypes.TaskOverride{ContainerOverrides: env.ContainerOverrides()},
			PlacementStrategy:        placementStrategy,
			CapacityProviderStrategy: []ecsTypes.CapacityProviderStrategyItem{{CapacityProvider: aws.String(env.CapacityProvider)}},
			Tags:                     service.BuildRunTaskTags(),
		}

		var outputErr error = nil
		var sleepRateLimit time.Duration = 0

		select {
		case <-ctx.Done():
			essentialError = fmt.Errorf("timed out waiting for task register")
			break out
		default:
		}

		waitRequest.mu.Lock()
		waitRequest.attempts++
		waitRequest.mu.Unlock()
		runCtx, cancelRun := context.WithTimeout(context.WithoutCancel(ctx), runTaskTimeout)
		resultRunTask, err := svc.RunTask(runCtx, runTaskInput)
		cancelRun()
		if err != nil {
			outputErr = err
			sleepRateLimit = time.Duration(5+rand.Intn(10)) * time.Second

			errStr := err.Error()
			if strings.Contains(errStr, "ClientException: TaskDefinition not found") {
				essentialError = fmt.Errorf("image not found: '%s'", env.TaskDefinitionFamily)
				break out
			} else if isPermanentAwsError(err) {
				l.WithError(err).Error("Failed to start the task, check ESG permissions in AWS")
				essentialError = registrationFailure(err, env.Capabilities)
				break out
			} else if strings.Contains(errStr, "Tasks provisioning capacity limit exceeded") || strings.Contains(errStr, "ThrottlingException: Rate exceeded") {
				sleepRateLimit = time.Duration(15+rand.Intn(15)) * time.Second
			}
		} else if len(resultRunTask.Failures) != 0 {
			outputErr = fmt.Errorf("%s", aws.ToString(resultRunTask.Failures[0].Reason))
			sleepRateLimit = time.Duration(5+(rand.Intn(15))) * time.Second
		} else if len(resultRunTask.Tasks) == 0 {
			outputErr = fmt.Errorf("response doesn't contain tasks")
			sleepRateLimit = time.Duration(5+(rand.Intn(5))) * time.Second
		}

		if outputErr == nil {
			l.Debug("ECS accepted the task registration")
			taskArn := aws.ToString(resultRunTask.Tasks[0].TaskArn)
			if ctx.Err() != nil {
				stopUnusedTask(l, taskArn)
			} else {
				select {
				case waitRequest.ResponseCh <- taskArn:
				case <-ctx.Done():
					stopUnusedTask(l, taskArn)
				}
			}

			if resourceAllocationEntity != nil {
				go func(rta *resourcesToAllocate.ResourcesToAllocate) {
					err := resourcesToAllocate.RemoveEntity(rta)
					if err != nil {
						l.WithError(err).Error("Failed to remove the capacity request from Redis")
					}
				}(resourceAllocationEntity)
			}
			return
		}

		newFailure := false
		if ctx.Err() == nil {
			failure := registrationFailure(outputErr, env.Capabilities)
			failureKey := outputErr.Error()
			var awsErr smithy.APIError
			if errors.As(outputErr, &awsErr) {
				failureKey = awsErr.ErrorCode()
			} else if err != nil {
				failureKey = failure.Details
			}
			newFailure = !reportedFailures[failureKey]
			reportedFailures[failureKey] = true
			waitRequest.mu.Lock()
			waitRequest.lastFailure = failure
			waitRequest.mu.Unlock()
		}
		retryLog := l.WithError(outputErr).WithField("retryAfter", sleepRateLimit)
		if newFailure {
			retryLog.Warn("ECS could not start the task, retrying")
		} else {
			retryLog.Debug("Retrying task registration")
		}
		if resourceAllocationEntity == nil {
			resourceAllocationEntity = env.GetAllocationResources(routerUUID)
			go func(rta *resourcesToAllocate.ResourcesToAllocate) {
				err := resourcesToAllocate.AddEntity(rta)
				if err != nil {
					l.WithError(err).Error("Failed to save the capacity request in Redis")
				}
			}(resourceAllocationEntity)
		}

		sleepOrDone(ctx, sleepRateLimit)
	}

	utils.SendToChanIfNotBlocked(waitRequest.EssentialErrCh, essentialError)

	if resourceAllocationEntity != nil {
		go func(rta *resourcesToAllocate.ResourcesToAllocate) {
			err := resourcesToAllocate.RemoveEntity(rta)
			if err != nil {
				l.WithError(err).Error("Failed to remove the capacity request from Redis")
			}
		}(resourceAllocationEntity)
	}
}

func stopUnusedTask(l *log.Entry, taskArn string) {
	taskId := taskArn[strings.LastIndex(taskArn, "/")+1:]
	l = l.WithField(config.TaskIdKey, taskId)
	l.Info("Stopping a task that was registered after startup ended")
	if err := service.StopTaskForcibly(context.Background(), taskId, mapper.TaskStartupFailure); err != nil {
		l.WithError(err).Error("Failed to stop the unused task, it may still be running")
	}
}

func WaitForTaskRegister(ctx context.Context, env *environment.ExecutionEnvironment, routerUUID string) *registerWaitRequest {
	waitReq := registerWaitRequest{
		NonEssentialErrCh: make(chan error),
		EssentialErrCh:    make(chan error),
		ResponseCh:        make(chan string),
	}

	go registerTask(ctx, env, routerUUID, &waitReq)

	return &waitReq
}
