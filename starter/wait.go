package starter

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/cachemaps/mapper"
	"github.com/zebrunner/esg/config"
	"github.com/zebrunner/esg/service"
	"github.com/zebrunner/esg/utils"
)

var taskWaiter *waitWorker
var mutex = &sync.RWMutex{}

func InitWaitWorker() {
	taskWaiter = &waitWorker{
		requests: make(map[string]*waitRequest, 2500),
	}
	go taskWaiter.start()
}

type waitRequest struct {
	ctx               context.Context
	taskId            string
	EssentialErrCh    chan error
	NonEssentialErrCh chan error
	ResponseCh        chan *ecsTypes.Task
	lastStatus        atomic.Value
	serverFoundAt     atomic.Pointer[time.Time]
}

type waitWorker struct {
	requests map[string]*waitRequest
}

func (w *waitWorker) activeRequests() map[string]*waitRequest {
	mutex.Lock()
	defer mutex.Unlock()

	active := make(map[string]*waitRequest, len(w.requests))
	for taskId, request := range w.requests {
		if request.ctx.Err() != nil {
			delete(w.requests, taskId)
			continue
		}
		active[taskId] = request
	}
	return active
}

func (w *waitWorker) remove(taskId string) {
	mutex.Lock()
	defer mutex.Unlock()
	delete(w.requests, taskId)
}

func (w *waitWorker) start() {
	svc := ecs.NewFromConfig(service.AwsCfg)

	var (
		ctx    context.Context
		cancel context.CancelFunc
	)

	for {
		time.Sleep(5 * time.Second)

		if cancel != nil {
			cancel()
		}
		ctx, cancel = context.WithTimeout(context.Background(), service.AwsCallTimeout)

		requests := w.activeRequests()
		if len(requests) == 0 {
			continue
		}

		// Construct pages with 100 or fewer elements for requests. 100 is an AWS limitation for Describe* requests
		var taskIds []string
		for k := range requests {
			taskIds = append(taskIds, k)
		}

		pages := utils.Paginate(taskIds, 100)

		// Send DescribeTasks requests and process errors
		var tasks []ecsTypes.Task
		for _, page := range pages {
			describeTasksInput := &ecs.DescribeTasksInput{
				Cluster: aws.String(config.Conf.AwsCluster),
				Tasks:   page,
			}
			output, err := svc.DescribeTasks(ctx, describeTasksInput)
			if err != nil {
				log.WithError(err).Error("Failed to get the status of starting tasks from ECS")
				continue
			}

			for _, failure := range output.Failures {
				l := log.WithFields(log.Fields{"task": aws.ToString(failure.Arn), "reason": aws.ToString(failure.Reason)})
				if aws.ToString(failure.Reason) == "MISSING" {
					l.Debug("ECS does not know a starting task yet")
				} else {
					l.Warn("ECS could not return the status of a starting task")
				}
			}

			tasks = append(tasks, output.Tasks...)
		}

		// Send responses for running tasks
		for i := range tasks {
			task := &tasks[i]
			taskId := strings.Split(aws.ToString(task.TaskArn), "/")[2]
			l := log.WithField(config.TaskIdKey, taskId)
			req, ok := requests[taskId]
			if !ok {
				l.Error("ECS returned the status of an unexpected task")
				continue
			}

			req.lastStatus.Store(aws.ToString(task.LastStatus))
			if aws.ToString(task.LastStatus) != "PROVISIONING" {
				now := time.Now()
				req.serverFoundAt.CompareAndSwap(nil, &now)
			}
			_, stoppedByEsg := mapper.ParseStopReason(aws.ToString(task.StoppedReason))
			if strings.Contains(aws.ToString(task.TaskDefinitionArn), "generic") && task.StopCode == ecsTypes.TaskStopCodeUserInitiated && !stoppedByEsg {
				l.WithFields(utils.TaskStopFields(task)).Warn("Test executor was stopped in AWS during startup")
				utils.SendToChanIfNotBlocked(req.EssentialErrCh, error(utils.DescribeTaskFailure(task)))
				w.remove(taskId)
				continue
			}
			if aws.ToString(task.LastStatus) == "STOPPED" {
				// #860: Api tests are reexecuted several times
				if strings.Contains(aws.ToString(task.TaskDefinitionArn), "generic") {
					if ok, container := utils.IsTaskFinishedSuccessfully(task); ok {
						l.Info("Test executor finished before startup completed")
						utils.SendToChanIfNotBlocked(req.ResponseCh, task)
					} else {
						l.WithFields(utils.TaskStopFields(task)).Warn("Test executor stopped during startup")

						failure := utils.DescribeTaskFailure(task)
						if pullFailure := utils.FindPullFailure(task); pullFailure != nil {
							failure.Cause = fmt.Errorf("%s", utils.GetContainerExitReason(pullFailure))
							utils.SendToChanIfNotBlocked(req.EssentialErrCh, error(failure))
						} else {
							failure.Cause = fmt.Errorf("%s", utils.GetContainerExitReason(container))
							utils.SendToChanIfNotBlocked(req.NonEssentialErrCh, error(failure))
						}
					}
				} else {
					l.WithFields(utils.TaskStopFields(task)).Warn("Task stopped during startup")
					utils.SendToChanIfNotBlocked(req.NonEssentialErrCh, error(utils.DescribeTaskFailure(task)))
				}

				w.remove(taskId)
				continue
			}

			if aws.ToString(task.LastStatus) != "RUNNING" {
				// no sense to verify HEALTHY if task is not started yet or already stopped.
				continue
			}

			switch task.HealthStatus {
			case ecsTypes.HealthStatusUnhealthy:
				l.WithFields(utils.TaskStopFields(task)).Warn("Task failed its startup health check")

				var essential error
				for _, container := range task.Containers {
					if aws.ToString(container.Name) == "mitm" && container.ExitCode != nil && *container.ExitCode != 0 {
						essential = fmt.Errorf("failed to start proxy. exit code: %v", *container.ExitCode)
						if container.Reason != nil {
							essential = fmt.Errorf("%s. Reason: %s", essential, *container.Reason)
						}
						essential = &utils.ClientError{
							Message:     "Network proxy (mitm) failed to start. Check the mitmType and mitmArgs capabilities.",
							Details:     essential.Error(),
							ClientCause: true,
						}
						break
					}
				}

				if essential != nil {
					utils.SendToChanIfNotBlocked(req.EssentialErrCh, essential)
				} else {
					utils.SendToChanIfNotBlocked(req.NonEssentialErrCh, error(utils.DescribeTaskFailure(task)))
				}

				w.remove(taskId)
			case ecsTypes.HealthStatusHealthy:
				utils.SendToChanIfNotBlocked(req.ResponseCh, task)

				w.remove(taskId)
			}
		}
	}
}

func (w *waitWorker) waitFor(ctx context.Context, taskId string) *waitRequest {
	req := waitRequest{
		ctx:               ctx,
		taskId:            taskId,
		EssentialErrCh:    make(chan error),
		NonEssentialErrCh: make(chan error),
		ResponseCh:        make(chan *ecsTypes.Task),
	}

	// https://medium.com/@luanrubensf/concurrent-map-access-in-go-a6a733c5ffd1
	mutex.Lock()
	w.requests[taskId] = &req
	mutex.Unlock()

	return &req
}
