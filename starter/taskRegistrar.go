package starter

import (
	"context"
	"fmt"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/config"
	"github.com/zebrunner/esg/environment"
	"github.com/zebrunner/esg/service"
)

type registerWaitRequest struct {
	NonEssentialErrCh chan error
	EssentialErrCh    chan error
	ResponseCh        chan service.PlacementResult
	placement         *service.PlacementRequest
}

func (r *registerWaitRequest) LastError() string {
	if r.placement == nil {
		return ""
	}
	return r.placement.LastError()
}

func WaitForTaskRegister(ctx context.Context, env *environment.ExecutionEnvironment, routerUUID string, createdAt time.Time) *registerWaitRequest {
	waitReq := &registerWaitRequest{
		NonEssentialErrCh: make(chan error),
		EssentialErrCh:    make(chan error, 1),
		ResponseCh:        make(chan service.PlacementResult),
	}

	family, err := env.GetFamilyRevision()
	if err != nil {
		log.WithError(err).Error("image not found")
		waitReq.EssentialErrCh <- fmt.Errorf("image not found: '%s'", env.TaskDefinitionFamily)

		return waitReq
	}

	waitReq.placement = &service.PlacementRequest{
		Ctx:            ctx,
		Resources:      env.GetAllocationResources(routerUUID),
		Family:         family,
		Overrides:      env.ContainerOverrides(),
		Tags:           service.BuildRunTaskTags(),
		SecurityGroups: []string(config.Conf.SecurityGroups),
		ResultCh:       waitReq.ResponseCh,
		ErrCh:          waitReq.EssentialErrCh,
		CreatedAt:      createdAt,
	}
	service.Enqueue(waitReq.placement)

	return waitReq
}
