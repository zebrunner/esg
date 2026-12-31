package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/zebrunner/esg/cachemaps"
	"github.com/zebrunner/esg/cachemaps/mapper"
	"github.com/zebrunner/esg/cachemaps/utilsmap"
	envtype "github.com/zebrunner/esg/environment/envType"
	"github.com/zebrunner/esg/selenium"
	"github.com/zebrunner/esg/service"
	"github.com/zebrunner/esg/utils"

	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/config"

	"github.com/zebrunner/esg/zebrunner"
)

func stopLostTasks(ctx context.Context, svc *ecs.Client, wg *sync.WaitGroup) {
	defer wg.Done()

	// still use ServiceStartupTimeout for timer, however the task will be removed if it has been running for LostTaskCooldownTimeout
	timer := utils.CreateTimer(config.Conf.ServiceStartupTimeout/2 + 1*time.Minute)

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer():
			routerUuids, err := cachemaps.GetKeys(cachemaps.TASK)
			if err != nil {
				log.WithError(err).Warn("Failed to list tracked tasks in Redis")
				continue
			}

			mapperEntities, err := mapper.FindAll(routerUuids)
			if err != nil {
				log.WithError(err).Warn("Failed to read sessions from Redis")
				continue
			}

			taskIds := make([]string, 0)
			for _, mapperEntity := range mapperEntities {
				if mapperEntity.TaskId != "" {
					taskIds = append(taskIds, mapperEntity.TaskId)
				}
			}

			taskArns, err := service.GetClusterTasksArn(ctx, svc)
			if err != nil {
				log.WithError(err).Error("Failed to list tasks in the ECS cluster")
				continue
			}

			tasksToDescribe := make([]string, 0)

			for _, taskArn := range taskArns {
				isFound := false
				for _, key := range taskIds {
					taskId := strings.Split(taskArn, "/")[2]
					if key == taskId {
						isFound = true
						break
					}
				}

				if !isFound {
					tasksToDescribe = append(tasksToDescribe, taskArn)
				}
			}

			if len(tasksToDescribe) == 0 {
				// no need to print any log message because it should happen in 99.99% cases.
				continue
			}

			tasks, err := service.DescribeTasks(ctx, tasksToDescribe)
			if err != nil {
				log.WithError(err).Warn("Failed to get ECS details for tasks without a session")
				continue
			}

			for _, task := range tasks {
				if aws.ToString(task.LastStatus) == "RUNNING" && aws.ToString(task.DesiredStatus) != "STOPPED" {
					if time.Since(aws.ToTime(task.StartedAt)) <= config.Conf.LostTaskCooldownTimeout {
						continue
					}

					if task.Group != nil && *task.Group == "service:linux-exporter" {
						continue
					}

					taskId := strings.Split(aws.ToString(task.TaskArn), "/")[2]
					l := log.WithField(config.TaskIdKey, taskId)
					l.Warn("Stopping a running task that has no session in Redis")

					err := service.StopTaskForcibly(ctx, taskId, mapper.TaskLost)
					if err != nil {
						l.WithError(err).Error("Failed to stop the task")
					}
				}
			}
		}
	}
}

func isTestExecutor(m mapper.Mapper) bool {
	return m.Capabilities != nil && strings.EqualFold(m.Capabilities.PlatformName.ToPrimitive(), envtype.GENERIC.String())
}

func crashMessage(task *ecsTypes.Task) string {
	for _, container := range task.Containers {
		if aws.ToString(container.Name) == "executor" && container.ExitCode != nil && *container.ExitCode == 0 {
			return zebrunner.ExecutorFinishedMessage
		}
	}
	return utils.DescribeTaskFailure(task).Message
}

func logExecutorResult(m *mapper.Mapper, task *ecsTypes.Task) {
	for _, container := range task.Containers {
		if aws.ToString(container.Name) != "executor" || container.ExitCode == nil {
			continue
		}
		l := m.LogEntry().WithField("exitCode", *container.ExitCode)
		if *container.ExitCode == 0 {
			l.Info("Test executor finished successfully")
		} else {
			l.WithFields(utils.TaskStopFields(task)).Warn("Test executor finished with an error")
		}
		return
	}
	m.LogEntry().WithFields(utils.TaskStopFields(task)).Warn("Test executor finished, but AWS did not report its exit code")
}

func abortExecutorLaunch(m mapper.Mapper, message string) {
	if !isTestExecutor(m) {
		return
	}
	launchUUID := m.Capabilities.LaunchUUID.ToPrimitive()
	if launchUUID == "" {
		return
	}

	zebrunner.QueueAbortLaunch(m.RouterUUID, m.Workspace, launchUUID, utils.WithReference(message, m.RouterUUID))
}

func closeCrashedSession(m mapper.Mapper) {
	if m.SessionID == "" {
		return
	}
	if err := cachemaps.RemoveFromSet(cachemaps.SESSION, m.RouterUUID); err != nil {
		m.LogEntry().WithError(err).Warn("Failed to remove the crashed session from the active sessions")
	}
	if err := mapper.ExpireChildren(m.Children, 5*time.Minute); err != nil {
		m.LogEntry().WithError(err).Warn("Failed to expire child session ids")
	}
}

func stopUnhealthyTasks(ctx context.Context, svc *ecs.Client, wg *sync.WaitGroup) {
	defer wg.Done()

	timer := utils.CreateTimer(10 * time.Minute)
	unhealthyTasks := make(map[string]bool)

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer():
			routerUuids, err := cachemaps.GetKeys(cachemaps.TASK)
			if err != nil {
				log.WithError(err).Warn("Failed to list tracked tasks in Redis")
				continue
			}

			mapperEntities, err := mapper.FindAll(routerUuids)
			if err != nil {
				log.WithError(err).Warn("Failed to read sessions from Redis")
				continue
			}

			taskIds := make([]string, 0)
			for _, mapperEntity := range mapperEntities {
				if mapperEntity.TaskId != "" {
					taskIds = append(taskIds, mapperEntity.TaskId)
				}
			}

			if len(taskIds) <= 0 {
				continue
			}

			tasks := service.GetTasksByTaskIds(ctx, taskIds, svc)

			if len(tasks) <= 0 {
				continue
			}

			taskIdMapperMap := make(map[string]mapper.Mapper)
			for _, mapperEntity := range mapperEntities {
				if mapperEntity.TaskId != "" {
					taskIdMapperMap[mapperEntity.TaskId] = mapperEntity
				}
			}

			previousUnhealthy := unhealthyTasks
			unhealthyTasks = make(map[string]bool)
			for _, task := range tasks {
				taskId := strings.Split(aws.ToString(task.TaskArn), "/")[2]
				l := log.WithField(config.TaskIdKey, taskId)
				// stop zombie and UNHEALTHY tasks that are not pending for stop.
				// resource usage register and taskId mark for removal is performed only for stopped tasks
				if aws.ToString(task.LastStatus) == "RUNNING" && aws.ToString(task.DesiredStatus) != "STOPPED" {
					mapperEntity, ok := taskIdMapperMap[taskId]
					if !ok {
						l.Warn("Running task has no session in Redis")
						continue
					}

					if mapperEntity.Status == mapper.Queued {
						continue
					}

					l = mapperEntity.LogEntry()
					if task.HealthStatus == ecsTypes.HealthStatusUnhealthy {
						unhealthyTasks[taskId] = true
					}
					if unhealthyTasks[taskId] && previousUnhealthy[taskId] {
						l.Warn("Stopping task after a failed health check")
						err := service.StopTask(ctx, mapperEntity, mapper.TaskUnhealthy)
						if err != nil {
							l.WithError(err).Error("Failed to stop the task")
						} else {
							mapperEntity.StopReason = mapper.TaskUnhealthy
							abortExecutorLaunch(mapperEntity, mapperEntity.StopMessage())
						}
					} else {
						maxTimeout := time.Duration(mapperEntity.Capabilities.MaxTimeout) * time.Second
						if task.CreatedAt != nil && time.Since(*task.CreatedAt) > maxTimeout {
							l.WithFields(log.Fields{"maxTimeout": maxTimeout, "duration": time.Since(*task.CreatedAt)}).Warn("Stopping task at its execution time limit")
							err := service.StopTask(ctx, mapperEntity, mapper.TaskMaxTimeout)
							if err != nil {
								l.WithError(err).Error("Failed to stop the task at its time limit, retrying")
								err := service.StopTaskForcibly(ctx, mapperEntity.TaskId, mapper.TaskMaxTimeout)
								if err != nil {
									l.WithError(err).Error("Failed to stop the task at its time limit")
									continue
								}
							}
							mapperEntity.StopReason = mapper.TaskMaxTimeout
							abortExecutorLaunch(mapperEntity, mapperEntity.StopMessage())
						}
					}
				}
			}
		}
	}
}

func trackResourceUsage(ctx context.Context, svc *ecs.Client, wg *sync.WaitGroup) {
	defer wg.Done()

	timer := utils.CreateTimer(1 * time.Minute)

	for {
		select {

		case <-ctx.Done():
			return
		case <-timer():

			routerUuids, err := cachemaps.GetKeys(cachemaps.TASK)
			if err != nil {
				log.WithError(err).Warn("Failed to list tracked tasks in Redis")
				continue
			}

			mapperEntities, err := mapper.FindAll(routerUuids)
			if err != nil {
				log.WithError(err).Warn("Failed to read sessions from Redis")
				continue
			}

			taskIds := make([]string, 0)
			for _, mapperEntity := range mapperEntities {
				if mapperEntity.TaskId != "" {
					taskIds = append(taskIds, mapperEntity.TaskId)
				}
			}

			if len(taskIds) <= 0 {
				continue
			}

			tasks := service.GetTasksByTaskIds(ctx, taskIds, svc)

			if len(tasks) <= 0 {
				continue
			}

			taskIdMapperMap := make(map[string]mapper.Mapper)
			for _, mapperEntity := range mapperEntities {
				if mapperEntity.TaskId != "" {
					taskIdMapperMap[mapperEntity.TaskId] = mapperEntity
				}
			}

			// analyze tasks response
			tasksCacheToUpdate := make(map[string]mapper.Mapper)
			tasksToTrack := make(map[*mapper.Mapper]*ecsTypes.Task)
			for i := range tasks {
				task := &tasks[i]
				taskId := strings.Split(aws.ToString(task.TaskArn), "/")[2]
				l := log.WithField(config.TaskIdKey, taskId)

				// tracking task only when execution is stopped
				if aws.ToString(task.LastStatus) != "STOPPED" {
					continue
				}

				// for tracking task should be cached
				cachedTask, ok := taskIdMapperMap[taskId]
				if !ok {
					l.Debug("Stopped task has no session in Redis")
					continue
				}

				// already tracked
				if cachedTask.UsageTracked {
					continue
				}

				if cachedTask.Status != mapper.Stopped {
					// cypress is not marked as stopped in cache after finish
					if cachedTask.Status == mapper.Cypress {
						cachedTask.Status = mapper.Stopped
						cachedTask.StopReason = mapper.TaskFinished
					} else if cachedTask.Status != mapper.Active || task.StoppedAt == nil || time.Since(*task.StoppedAt) <= 2*time.Minute {
						continue
					} else {
						current, err := mapper.Find(cachedTask.RouterUUID)
						if err != nil || current.Status != mapper.Active {
							continue
						}
						cachedTask = *current
						cachedTask.Status = mapper.Stopped
						cachedTask.StopReason = mapper.TaskCrashed
						cachedTask.StopDetails = crashMessage(task)
						message := "Task stopped unexpectedly while its session was active"
						if isTestExecutor(cachedTask) {
							message = "Test executor stopped unexpectedly"
						}
						cachedTask.LogEntry().WithFields(utils.TaskStopFields(task)).Error(message)
					}
				}

				// track resources usage for STOPPED tasks
				cachedTask.UsageTracked = true
				tasksCacheToUpdate[cachedTask.RouterUUID] = cachedTask

				tasksToTrack[&cachedTask] = task
			}

			// Set tracked status and expiration time 5 minutes to be able to return taskId and stop reason for task
			err = mapper.WriteShapedEntities(tasksCacheToUpdate, 5*time.Minute)
			if err != nil {
				log.WithError(err).Error("Failed to mark finished tasks as reported in Redis")
			} else {
				for cachedTask, task := range tasksToTrack {
					if cachedTask.ReadyAt != nil {
						cachedTask.LogExecutionSummary(task)
					}
					if isTestExecutor(*cachedTask) && cachedTask.StopReason == mapper.TaskFinished && cachedTask.StopDetails == "" {
						logExecutorResult(cachedTask, task)
					}
					if cachedTask.StopReason == mapper.TaskCrashed {
						abortExecutorLaunch(*cachedTask, cachedTask.StopMessage())
						closeCrashedSession(*cachedTask)
					}
				}
				for cachedTask, task := range tasksToTrack {
					// Don't track Unhealthy/StartupFailure/Lost tasks and crashed test executors
					if cachedTask.StopReason == mapper.TaskStartupFailure ||
						cachedTask.StopReason == mapper.TaskUnhealthy ||
						cachedTask.StopReason == mapper.TaskLost ||
						(cachedTask.StopReason == mapper.TaskCrashed && isTestExecutor(*cachedTask)) {
						l := cachedTask.LogEntry()
						if !config.Conf.SingleTenant {
							l = l.WithField("workspace", cachedTask.Workspace)
						}
						l.WithField("stopReason", cachedTask.StopReason).Debug("Skipping resource usage reporting")
						continue
					}
					zebrunner.TrackResourcesUsage(cachedTask, task)
				}
			}
		}
	}
}

func stopIdleSessions(ctx context.Context, wg *sync.WaitGroup) {
	defer wg.Done()

	timer := utils.CreateTimer(config.Conf.IdleTimeout)

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer():
			routerUuids, err := cachemaps.GetKeys(cachemaps.SESSION)
			if err != nil {
				log.WithError(err).Error("Failed to list active sessions in Redis")
				continue
			}

			mapperEntities, err := mapper.FindAll(routerUuids)
			if err != nil {
				log.WithError(err).Error("Failed to read active sessions from Redis")
				continue
			}

			var sessionsWg sync.WaitGroup
			for _, mapperEntity := range mapperEntities {
				idle := mapperEntity.IsIdle()

				if !idle {
					continue
				}

				l := mapperEntity.LogEntry()
				if !config.Conf.SingleTenant {
					l = l.WithField("workspace", mapperEntity.Workspace)
				}

				// get actual record of the session and validate idle timeout one more time
				mapperEntity, err := mapper.Find(mapperEntity.RouterUUID)
				if err != nil {
					l.WithError(err).Error("Failed to read the session from Redis")
					continue
				}

				idle = mapperEntity.IsIdle()
				if !idle {
					continue
				}

				sessionsWg.Add(1)
				go func(m *mapper.Mapper, l *log.Entry, wg *sync.WaitGroup) {
					defer wg.Done()

					selenium.CloseSession(m)

					err = service.StopTask(ctx, *m, mapper.SessionIdleTimeout)
					if err != nil {
						l.WithError(err).Error("Failed to stop the idle session")
					} else {
						l.WithFields(log.Fields{"idleTimeoutSeconds": m.IdleTimeout, "idleDuration": time.Since(*m.AccessedAt)}).Info("Session closed after inactivity")
					}
				}(mapperEntity, l, &sessionsWg)
			}
			sessionsWg.Wait()

		}
	}
}

func main() {
	defer func() {
		config.CloseConnections()
	}()

	flag.Parse()
	config.LoadFromEnv()

	log.SetLevel(config.Conf.ParseLogLevel())
	config.Conf.LogStartup("scaler")
	config.Conf.CheckZebrunnerSettings()

	initCtx, initCancel := context.WithTimeout(context.Background(), service.AwsCallTimeout)
	defer initCancel()

	_, err := service.InitAwsConfig(initCtx)
	if err != nil {
		utils.ExitWithError(err, "Failed to init AWS config", log.NewEntry(log.StandardLogger()))
	}

	err = config.InitRedisClusterConnection()
	if err != nil {
		utils.ExitWithError(err, "Failed to init redis connection", log.NewEntry(log.StandardLogger()))
	}

	mapper.InitMapperWorkers()
	err = utilsmap.ScalerVersion.Set(config.Version)
	if err != nil {
		log.WithError(err).Error("Failed to save the scaler version in Redis")
	}

	scalersMap, err := service.InitScalingData(initCtx)
	if err != nil {
		utils.ExitWithError(err, "Failed to init scaling data", log.NewEntry(log.StandardLogger()))
	}

	workerCtx, cancel := context.WithCancel(context.Background())

	service.StartScalers(workerCtx, scalersMap)

	go func() {
		exit := make(chan os.Signal, 1)
		signal.Notify(exit, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)
		<-exit
		log.Info("Shutdown scaler ...")
		cancel()
	}()

	var wg sync.WaitGroup

	svc := ecs.NewFromConfig(service.AwsCfg)

	wg.Add(1)
	go stopIdleSessions(workerCtx, &wg)

	wg.Add(1)
	go stopLostTasks(workerCtx, svc, &wg)

	wg.Add(1)
	go stopUnhealthyTasks(workerCtx, svc, &wg)

	wg.Add(1)
	go trackResourceUsage(workerCtx, svc, &wg)

	wg.Add(1)
	go zebrunner.SendDeliveries(workerCtx, &wg)

	log.Info("Service started")

	wg.Wait()
	log.Info("Scaler exited")
}
