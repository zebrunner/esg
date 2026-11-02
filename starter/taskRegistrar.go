package starter

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/cachemaps/mapper"
	"github.com/zebrunner/esg/cachemaps/resourcesToAllocate"
	"github.com/zebrunner/esg/config"
	"github.com/zebrunner/esg/environment"
	"github.com/zebrunner/esg/service"
	"github.com/zebrunner/esg/utils"
)

var placementWaiter *placementWaitWorker

func InitPlacementWaiter() {
	placementWaiter = &placementWaitWorker{
		requests: make(map[string]*placementWaitRequest),
	}
	go placementWaiter.start()
}

type placementResult struct {
	TaskArn          string
	SubnetId         string
	AvailabilityZone string
}

type registerWaitRequest struct {
	NonEssentialErrCh chan error
	EssentialErrCh    chan error
	ResponseCh        chan placementResult
	lastError         atomic.Value
}

func (r *registerWaitRequest) LastError() string {
	lastError, _ := r.lastError.Load().(string)
	return lastError
}

type placementWaitRequest struct {
	ctx         context.Context
	request     *resourcesToAllocate.ResourcesToAllocate
	waitRequest *registerWaitRequest
}

type placementWaitWorker struct {
	mutex    sync.Mutex
	requests map[string]*placementWaitRequest
}

func (w *placementWaitWorker) start() {
	for {
		time.Sleep(time.Second)

		w.mutex.Lock()
		requests := make(map[string]*placementWaitRequest, len(w.requests))
		for routerUUID, req := range w.requests {
			requests[routerUUID] = req
		}
		w.mutex.Unlock()

		if len(requests) == 0 {
			continue
		}

		routerUUIDs := make([]string, 0, len(requests))
		for routerUUID, req := range requests {
			select {
			case <-req.ctx.Done():
				w.cancel(routerUUID, req)
				delete(requests, routerUUID)
			default:
				routerUUIDs = append(routerUUIDs, routerUUID)
			}
		}

		statuses, err := resourcesToAllocate.FindPlacementStatuses(routerUUIDs)
		if err != nil {
			log.WithError(err).Error("placementWaitWorker: failed to get placement statuses")
			continue
		}

		for _, status := range statuses {
			req, ok := requests[status.RouterUUID]
			if !ok {
				continue
			}
			req.waitRequest.lastError.Store(status.LastError)

			switch status.State {
			case resourcesToAllocate.PlacementPlaced:
				w.remove(status.RouterUUID)
				result := placementResult{TaskArn: status.TaskArn, SubnetId: status.SubnetId, AvailabilityZone: status.AvailabilityZone}
				if !utils.SendToChanIfNotBlocked(req.waitRequest.ResponseCh, result) {
					log.WithField(config.RouterUUID, status.RouterUUID).Warn("placementWaitWorker: task placed after register stopped waiting")
					stopPlacedTask(status.TaskArn)
				}
			case resourcesToAllocate.PlacementFailed:
				w.remove(status.RouterUUID)
				utils.SendToChanIfNotBlocked(req.waitRequest.EssentialErrCh, fmt.Errorf("%s", status.Error))
			}
		}
	}
}

func (w *placementWaitWorker) add(routerUUID string, req *placementWaitRequest) {
	w.mutex.Lock()
	w.requests[routerUUID] = req
	w.mutex.Unlock()
}

func (w *placementWaitWorker) remove(routerUUID string) {
	w.mutex.Lock()
	delete(w.requests, routerUUID)
	w.mutex.Unlock()
}

func (w *placementWaitWorker) cancel(routerUUID string, req *placementWaitRequest) {
	w.remove(routerUUID)
	l := log.WithField(config.RouterUUID, routerUUID)

	if err := resourcesToAllocate.DeletePlacementRequest(req.request); err != nil {
		l.WithError(err).Error("placementWaitWorker: failed to delete placement request")
	}

	statuses, err := resourcesToAllocate.FindPlacementStatuses([]string{routerUUID})
	if err != nil {
		l.WithError(err).Error("placementWaitWorker: failed to get placement status of canceled request")
		return
	}

	for _, status := range statuses {
		if status.State == resourcesToAllocate.PlacementPlaced {
			l.Warn("placementWaitWorker: task placed after register context is done")
			stopPlacedTask(status.TaskArn)
		}
	}
}

func stopPlacedTask(taskArn string) {
	taskId := strings.Split(taskArn, "/")[2]
	go service.StopTaskForcibly(context.Background(), taskId, mapper.TaskStartupFailure)
}

func registerTask(ctx context.Context, env *environment.ExecutionEnvironment, routerUUID string, waitRequest *registerWaitRequest) {
	family, err := env.GetFamilyRevision()
	if err != nil {
		utils.SendToChanIfNotBlocked(waitRequest.EssentialErrCh, fmt.Errorf("image not found: '%s'", env.TaskDefinitionFamily))
		log.WithError(err).Error("image not found")

		return
	}

	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(config.Conf.ServiceStartupTimeout)
	}

	request := env.GetAllocationResources(routerUUID)
	request.Family = family
	request.Overrides = env.ContainerOverrides()
	request.Tags = service.BuildRunTaskTags()
	request.SecurityGroups = []string(config.Conf.SecurityGroups)
	request.CreatedAt = time.Now()
	request.Deadline = deadline

	if err := resourcesToAllocate.AddPlacementRequest(request); err != nil {
		log.WithError(err).WithField("family", family).Error("Failed to add placement request to cache")
		utils.SendToChanIfNotBlocked(waitRequest.EssentialErrCh, fmt.Errorf("failed to queue task placement: %v", err))

		return
	}

	placementWaiter.add(routerUUID, &placementWaitRequest{
		ctx:         ctx,
		request:     request,
		waitRequest: waitRequest,
	})
}

func WaitForTaskRegister(ctx context.Context, env *environment.ExecutionEnvironment, routerUUID string) *registerWaitRequest {
	waitReq := &registerWaitRequest{
		NonEssentialErrCh: make(chan error),
		EssentialErrCh:    make(chan error),
		ResponseCh:        make(chan placementResult),
	}

	go registerTask(ctx, env, routerUUID, waitReq)

	return waitReq
}
