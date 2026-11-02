package service

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/cachemaps/mapper"
	"github.com/zebrunner/esg/cachemaps/resourcesToAllocate"
	"github.com/zebrunner/esg/config"
)

const (
	placementInterval       = time.Second
	trackingInterval        = 5 * time.Second
	instanceSnapshotTTL     = 3 * time.Second
	maxConcurrentStartTasks = 10
	subnetFailureThreshold  = 3
	subnetUnhealthyCooldown = 5 * time.Minute
	trackedTaskTimeout      = 10 * time.Minute
	waitingForCapacity      = "waiting for capacity"
)

var networkErrorPattern = regexp.MustCompile(`(?i)\beni\b|network interface|subnet|insufficientfreeaddresses|ip address`)

type placementInstance struct {
	arn              string
	ec2InstanceId    string
	subnetId         string
	availabilityZone string
	cpu              int64
	memory           int64
	taskCount        int32
}

type subnetHealth struct {
	availabilityZone string
	failures         int
	lastError        string
	unhealthyUntil   time.Time
}

type trackedTask struct {
	subnetId         string
	availabilityZone string
	startedAt        time.Time
}

type placer struct {
	svc *ecs.Client

	instances  map[string][]*placementInstance
	snapshotAt time.Time

	mutex      sync.Mutex
	eniFull    map[string]int32
	subnets    map[string]*subnetHealth
	tracked    map[string]trackedTask
	lastErrors map[string]string

	throttled atomic.Bool
}

func StartPlacement(ctx context.Context) {
	p := &placer{
		svc:        ecs.NewFromConfig(AwsCfg),
		eniFull:    make(map[string]int32),
		subnets:    make(map[string]*subnetHealth),
		tracked:    make(map[string]trackedTask),
		lastErrors: make(map[string]string),
	}

	go func() {
		placementTicker := time.NewTicker(placementInterval)
		trackingTicker := time.NewTicker(trackingInterval)
		defer placementTicker.Stop()
		defer trackingTicker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-trackingTicker.C:
				p.checkTrackedTasks(ctx)
			case <-placementTicker.C:
				p.place(ctx)
			}
		}
	}()

	log.Info("Started task placement")
}

func (p *placer) place(ctx context.Context) {
	requests, err := resourcesToAllocate.GetPlacementRequests()
	if err != nil {
		log.WithError(err).Error("Placement: failed to get placement requests")
		return
	}

	now := time.Now()
	pending := make([]*resourcesToAllocate.ResourcesToAllocate, 0, len(requests))
	pendingIds := make(map[string]struct{}, len(requests))
	for _, request := range requests {
		if now.After(request.Deadline) {
			log.WithField(config.RouterUUID, request.RouterUUID).Debug("Placement: dropping expired request")
			if err := resourcesToAllocate.DeletePlacementRequest(request); err != nil {
				log.WithError(err).WithField(config.RouterUUID, request.RouterUUID).Error("Placement: failed to delete expired request")
			}
			continue
		}
		pending = append(pending, request)
		pendingIds[requestId(request)] = struct{}{}
	}

	p.mutex.Lock()
	for id := range p.lastErrors {
		if _, ok := pendingIds[id]; !ok {
			delete(p.lastErrors, id)
		}
	}
	p.mutex.Unlock()

	if len(pending) == 0 {
		return
	}

	sort.Slice(pending, func(i, j int) bool {
		return pending[i].CreatedAt.Before(pending[j].CreatedAt)
	})

	if err := p.refreshInstances(ctx); err != nil {
		log.WithError(err).Error("Placement: failed to refresh container instances")
		return
	}

	p.throttled.Store(false)
	sem := make(chan struct{}, maxConcurrentStartTasks)
	var wg sync.WaitGroup
	for _, request := range pending {
		if p.throttled.Load() {
			break
		}

		instance, lastError := p.pickInstance(request)
		if instance == nil {
			p.setLastError(request, lastError)
			continue
		}

		instance.cpu -= request.Cpu
		instance.memory -= request.Memory
		instance.taskCount++

		sem <- struct{}{}
		wg.Add(1)
		go func(request *resourcesToAllocate.ResourcesToAllocate, instance placementInstance) {
			defer wg.Done()
			defer func() { <-sem }()
			p.startTask(ctx, request, instance)
		}(request, *instance)
	}
	wg.Wait()
}

func (p *placer) refreshInstances(ctx context.Context) error {
	p.mutex.Lock()
	fresh := time.Since(p.snapshotAt) < instanceSnapshotTTL
	p.mutex.Unlock()
	if fresh {
		return nil
	}

	ciArns, err := ListContainerInstances(ctx, p.svc)
	if err != nil {
		return err
	}

	containerInstances, err := DescribeContainerInstances(ctx, ciArns, p.svc)
	if err != nil {
		return err
	}

	instances := make(map[string][]*placementInstance)
	taskCounts := make(map[string]int32, len(containerInstances))
	for _, ci := range containerInstances {
		if aws.ToString(ci.Status) != "ACTIVE" || !ci.AgentConnected {
			continue
		}

		instance := &placementInstance{
			arn:           aws.ToString(ci.ContainerInstanceArn),
			ec2InstanceId: aws.ToString(ci.Ec2InstanceId),
			taskCount:     ci.RunningTasksCount + ci.PendingTasksCount,
		}

		for _, resource := range ci.RemainingResources {
			switch aws.ToString(resource.Name) {
			case "CPU":
				instance.cpu = int64(resource.IntegerValue)
			case "MEMORY":
				instance.memory = int64(resource.IntegerValue)
			}
		}

		for _, attribute := range ci.Attributes {
			switch aws.ToString(attribute.Name) {
			case "ecs.subnet-id":
				instance.subnetId = aws.ToString(attribute.Value)
			case "ecs.availability-zone":
				instance.availabilityZone = aws.ToString(attribute.Value)
			}
		}

		if instance.subnetId == "" {
			log.WithField("containerInstance", instance.arn).Warn("Placement: container instance has no ecs.subnet-id attribute, skipping it")
			continue
		}

		capacityProvider := aws.ToString(ci.CapacityProviderName)
		instances[capacityProvider] = append(instances[capacityProvider], instance)
		taskCounts[instance.arn] = instance.taskCount
	}

	p.mutex.Lock()
	for arn, count := range p.eniFull {
		if current, ok := taskCounts[arn]; !ok || current < count {
			delete(p.eniFull, arn)
		}
	}
	p.instances = instances
	p.snapshotAt = time.Now()
	p.mutex.Unlock()

	return nil
}

func (p *placer) invalidateInstances() {
	p.mutex.Lock()
	p.snapshotAt = time.Time{}
	p.mutex.Unlock()
}

func (p *placer) pickInstance(request *resourcesToAllocate.ResourcesToAllocate) (*placementInstance, string) {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	var best, bestUnhealthy *placementInstance
	for _, instance := range p.instances[request.CapacityProvider] {
		if instance.cpu < request.Cpu || instance.memory < request.Memory {
			continue
		}

		if count, ok := p.eniFull[instance.arn]; ok && instance.taskCount >= count {
			continue
		}

		if p.isSubnetUnhealthy(instance.subnetId) {
			if betterFit(instance, bestUnhealthy) {
				bestUnhealthy = instance
			}
			continue
		}

		if betterFit(instance, best) {
			best = instance
		}
	}

	if best != nil {
		return best, ""
	}

	if bestUnhealthy != nil {
		log.WithFields(log.Fields{
			config.RouterUUID:  request.RouterUUID,
			"subnetId":         bestUnhealthy.subnetId,
			"availabilityZone": bestUnhealthy.availabilityZone,
		}).Errorf("Placement: all candidate subnets are unhealthy (%s); placing anyway, check AWS Health and free IPs of the subnets", p.unhealthySubnetsSummary())
		return bestUnhealthy, ""
	}

	lastError := waitingForCapacity
	if unhealthy := p.unhealthySubnetsSummary(); unhealthy != "" {
		lastError = fmt.Sprintf("%s; unhealthy subnets: %s", lastError, unhealthy)
	}

	return nil, lastError
}

func betterFit(candidate, current *placementInstance) bool {
	if current == nil {
		return true
	}

	if candidate.memory != current.memory {
		return candidate.memory < current.memory
	}

	return candidate.cpu < current.cpu
}

func (p *placer) startTask(ctx context.Context, request *resourcesToAllocate.ResourcesToAllocate, instance placementInstance) {
	l := log.WithFields(log.Fields{
		config.RouterUUID:   request.RouterUUID,
		"family":            request.Family,
		"containerInstance": instance.arn,
		"ec2InstanceId":     instance.ec2InstanceId,
		"subnetId":          instance.subnetId,
		"availabilityZone":  instance.availabilityZone,
	})

	output, err := p.svc.StartTask(ctx, &ecs.StartTaskInput{
		Cluster:            aws.String(config.Conf.AwsCluster),
		ContainerInstances: []string{instance.arn},
		TaskDefinition:     aws.String(request.Family),
		Overrides:          &ecsTypes.TaskOverride{ContainerOverrides: request.Overrides},
		Tags:               request.Tags,
		NetworkConfiguration: &ecsTypes.NetworkConfiguration{
			AwsvpcConfiguration: &ecsTypes.AwsVpcConfiguration{
				SecurityGroups: request.SecurityGroups,
				Subnets:        []string{instance.subnetId},
			},
		},
	})
	if err != nil {
		errStr := err.Error()
		switch {
		case strings.Contains(errStr, "ThrottlingException"):
			l.WithError(err).Warn("Placement: StartTask throttled, request stays queued")
			p.throttled.Store(true)
		case strings.Contains(errStr, "TaskDefinition not found"):
			l.WithError(err).Error("Placement: task definition not found")
			p.fail(request, fmt.Sprintf("image not found: '%s'", request.Family))
		case strings.Contains(errStr, "AccessDeniedException"), strings.Contains(errStr, "InvalidParameterException"):
			l.WithError(err).Error("Placement: StartTask rejected")
			p.fail(request, fmt.Sprintf("failed to start task: %s", errStr))
		default:
			l.WithError(err).Error("Placement: StartTask failed, request stays queued")
			p.reportSubnetFailure(instance, errStr)
			p.setLastError(request, errStr)
			p.invalidateInstances()
		}
		return
	}

	if len(output.Failures) != 0 {
		reason := aws.ToString(output.Failures[0].Reason)
		detail := aws.ToString(output.Failures[0].Detail)
		l.WithFields(log.Fields{"reason": reason, "detail": detail}).Warn("Placement: StartTask returned failure, request stays queued")

		switch {
		case reason == "RESOURCE:ENI":
			p.mutex.Lock()
			p.eniFull[instance.arn] = instance.taskCount - 1
			p.mutex.Unlock()
		case strings.HasPrefix(reason, "RESOURCE:"), reason == "AGENT":
		default:
			p.reportSubnetFailure(instance, fmt.Sprintf("%s %s", reason, detail))
		}

		p.setLastError(request, strings.TrimSpace(fmt.Sprintf("%s %s", reason, detail)))
		p.invalidateInstances()
		return
	}

	if len(output.Tasks) == 0 {
		l.Warn("Placement: StartTask response contains no tasks, request stays queued")
		p.invalidateInstances()
		return
	}

	taskArn := aws.ToString(output.Tasks[0].TaskArn)
	l = l.WithField("taskArn", taskArn)

	err = resourcesToAllocate.WritePlacementStatus(&resourcesToAllocate.PlacementStatus{
		RouterUUID:       request.RouterUUID,
		State:            resourcesToAllocate.PlacementPlaced,
		TaskArn:          taskArn,
		SubnetId:         instance.subnetId,
		AvailabilityZone: instance.availabilityZone,
	})
	if err != nil {
		l.WithError(err).Error("Placement: failed to write placement status, stopping task")
		taskId := strings.Split(taskArn, "/")[2]
		go StopTaskForcibly(context.Background(), taskId, mapper.TaskStartupFailure)
		return
	}

	if err := resourcesToAllocate.DeletePlacementRequest(request); err != nil {
		l.WithError(err).Error("Placement: failed to delete placement request")
	}

	p.mutex.Lock()
	p.tracked[taskArn] = trackedTask{subnetId: instance.subnetId, availabilityZone: instance.availabilityZone, startedAt: time.Now()}
	p.mutex.Unlock()

	l.Info("Placement: task started")
}

func (p *placer) fail(request *resourcesToAllocate.ResourcesToAllocate, reason string) {
	l := log.WithField(config.RouterUUID, request.RouterUUID)

	err := resourcesToAllocate.WritePlacementStatus(&resourcesToAllocate.PlacementStatus{
		RouterUUID: request.RouterUUID,
		State:      resourcesToAllocate.PlacementFailed,
		Error:      reason,
	})
	if err != nil {
		l.WithError(err).Error("Placement: failed to write placement status")
	}

	if err := resourcesToAllocate.DeletePlacementRequest(request); err != nil {
		l.WithError(err).Error("Placement: failed to delete placement request")
	}
}

func (p *placer) setLastError(request *resourcesToAllocate.ResourcesToAllocate, lastError string) {
	id := requestId(request)

	p.mutex.Lock()
	if p.lastErrors[id] == lastError {
		p.mutex.Unlock()
		return
	}
	p.lastErrors[id] = lastError
	p.mutex.Unlock()

	err := resourcesToAllocate.WritePlacementStatus(&resourcesToAllocate.PlacementStatus{
		RouterUUID: request.RouterUUID,
		State:      resourcesToAllocate.PlacementQueued,
		LastError:  lastError,
	})
	if err != nil {
		log.WithError(err).WithField(config.RouterUUID, request.RouterUUID).Error("Placement: failed to write placement status")
	}
}

func requestId(request *resourcesToAllocate.ResourcesToAllocate) string {
	return fmt.Sprintf("%s_%d", request.RouterUUID, request.CreatedAt.UnixNano())
}

func (p *placer) checkTrackedTasks(ctx context.Context) {
	p.mutex.Lock()
	taskArns := make([]string, 0, len(p.tracked))
	for taskArn, task := range p.tracked {
		if time.Since(task.startedAt) > trackedTaskTimeout {
			delete(p.tracked, taskArn)
			continue
		}
		taskArns = append(taskArns, taskArn)
	}
	p.mutex.Unlock()

	if len(taskArns) == 0 {
		return
	}

	for _, task := range GetTasksByTaskIds(ctx, taskArns, p.svc) {
		taskArn := aws.ToString(task.TaskArn)

		p.mutex.Lock()
		tracked, ok := p.tracked[taskArn]
		p.mutex.Unlock()
		if !ok {
			continue
		}

		instance := placementInstance{subnetId: tracked.subnetId, availabilityZone: tracked.availabilityZone}
		switch aws.ToString(task.LastStatus) {
		case "RUNNING":
			p.reportSubnetSuccess(instance)
		case "STOPPED":
			p.reportSubnetFailure(instance, aws.ToString(task.StoppedReason))
		default:
			continue
		}

		p.mutex.Lock()
		delete(p.tracked, taskArn)
		p.mutex.Unlock()
	}
}

func (p *placer) reportSubnetFailure(instance placementInstance, message string) {
	if !networkErrorPattern.MatchString(message) {
		return
	}

	p.mutex.Lock()
	defer p.mutex.Unlock()

	health, ok := p.subnets[instance.subnetId]
	if !ok {
		health = &subnetHealth{}
		p.subnets[instance.subnetId] = health
	}
	health.availabilityZone = instance.availabilityZone
	health.failures++
	health.lastError = message

	l := log.WithFields(log.Fields{"subnetId": instance.subnetId, "availabilityZone": instance.availabilityZone})
	if health.failures < subnetFailureThreshold {
		l.Warnf("Placement: subnet %s (%s) network failure %d/%d: %s", instance.subnetId, instance.availabilityZone, health.failures, subnetFailureThreshold, message)
		return
	}

	health.unhealthyUntil = time.Now().Add(subnetUnhealthyCooldown)
	l.Errorf("Placement: subnet %s (%s) marked unhealthy for %s after %d consecutive network failures; last error: %s; placing on instances in: %v",
		instance.subnetId, instance.availabilityZone, subnetUnhealthyCooldown, health.failures, message, p.healthySubnets())
}

func (p *placer) reportSubnetSuccess(instance placementInstance) {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	health, ok := p.subnets[instance.subnetId]
	if !ok {
		return
	}

	if health.failures >= subnetFailureThreshold {
		log.WithFields(log.Fields{"subnetId": instance.subnetId, "availabilityZone": instance.availabilityZone}).
			Infof("Placement: subnet %s (%s) recovered", instance.subnetId, instance.availabilityZone)
	}
	delete(p.subnets, instance.subnetId)
}

func (p *placer) isSubnetUnhealthy(subnetId string) bool {
	health, ok := p.subnets[subnetId]
	return ok && time.Now().Before(health.unhealthyUntil)
}

func (p *placer) unhealthySubnetsSummary() string {
	summary := make([]string, 0)
	for subnetId, health := range p.subnets {
		if time.Now().Before(health.unhealthyUntil) {
			summary = append(summary, fmt.Sprintf("%s (%s): %s", subnetId, health.availabilityZone, health.lastError))
		}
	}
	sort.Strings(summary)

	return strings.Join(summary, "; ")
}

func (p *placer) healthySubnets() []string {
	subnetSet := make(map[string]struct{})
	for _, instances := range p.instances {
		for _, instance := range instances {
			if !p.isSubnetUnhealthy(instance.subnetId) {
				subnetSet[instance.subnetId] = struct{}{}
			}
		}
	}

	subnets := make([]string, 0, len(subnetSet))
	for subnetId := range subnetSet {
		subnets = append(subnets, subnetId)
	}
	sort.Strings(subnets)

	return subnets
}
