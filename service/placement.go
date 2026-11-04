package service

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/smithy-go"
	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/cachemaps/mapper"
	"github.com/zebrunner/esg/cachemaps/resourcesToAllocate"
	"github.com/zebrunner/esg/config"
	"github.com/zebrunner/esg/utils"
)

const (
	placementInterval       = time.Second
	trackingInterval        = 5 * time.Second
	instanceSnapshotTTL     = 3 * time.Second
	maxConcurrentStartTasks = 10
	placementCandidates     = 3
	subnetFailureThreshold  = 3
	subnetUnhealthyCooldown = 5 * time.Minute
	trackedTaskTimeout      = 10 * time.Minute
	eniFullTimeout          = 60 * time.Second
	retryDelay              = 2 * time.Second
	retryJitter             = 3 * time.Second
	throttleDelay           = 5 * time.Second
	throttleJitter          = 5 * time.Second
	clientErrorThreshold    = 3
	entityExpirationMargin  = time.Minute
	waitingForCapacity      = "waiting for capacity"
)

var networkErrorPattern = regexp.MustCompile(`(?i)\beni\b|network interface|subnet|insufficientfreeaddresses|ip address`)

var taskPlacer *placer

type PlacementResult struct {
	TaskArn          string
	SubnetId         string
	AvailabilityZone string
}

type PlacementRequest struct {
	Ctx            context.Context
	Resources      *resourcesToAllocate.ResourcesToAllocate
	Family         string
	Overrides      []ecsTypes.ContainerOverride
	Tags           []ecsTypes.Tag
	SecurityGroups []string
	ResultCh       chan PlacementResult
	ErrCh          chan error
	CreatedAt      time.Time

	nextAttempt      time.Time
	lastError        atomic.Value
	clientErrorCode  string
	clientErrorCount int
	unhealthyLogged  bool
}

func (r *PlacementRequest) LastError() string {
	lastError, _ := r.lastError.Load().(string)
	return lastError
}

func (r *PlacementRequest) setLastError(lastError string) bool {
	previous, _ := r.lastError.Swap(lastError).(string)
	return previous != lastError
}

func (r *PlacementRequest) retryAfter(delay, jitter time.Duration) {
	r.nextAttempt = time.Now().Add(delay + time.Duration(rand.Int63n(int64(jitter))))
}

type placementInstance struct {
	arn              string
	ec2InstanceId    string
	subnetId         string
	availabilityZone string
	cpu              int64
	memory           int64
	taskCount        int32
}

type eniMarker struct {
	taskCount int32
	at        time.Time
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

	mutex   sync.Mutex
	queue   map[string]*PlacementRequest
	eniFull map[string]eniMarker
	subnets map[string]*subnetHealth
	tracked map[string]trackedTask

	throttled atomic.Bool
}

func StartPlacement(ctx context.Context) {
	taskPlacer = &placer{
		svc:     ecs.NewFromConfig(AwsCfg),
		queue:   make(map[string]*PlacementRequest),
		eniFull: make(map[string]eniMarker),
		subnets: make(map[string]*subnetHealth),
		tracked: make(map[string]trackedTask),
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
				taskPlacer.checkTrackedTasks(ctx)
			case <-placementTicker.C:
				taskPlacer.place(ctx)
			}
		}
	}()

	log.Info("Started task placement")
}

func Enqueue(request *PlacementRequest) {
	if request.CreatedAt.IsZero() {
		request.CreatedAt = time.Now()
	}

	expiration := config.Conf.ServiceStartupTimeout
	if deadline, ok := request.Ctx.Deadline(); ok {
		expiration = time.Until(deadline)
	}

	if err := resourcesToAllocate.AddEntity(request.Resources, expiration+entityExpirationMargin); err != nil {
		log.WithError(err).WithField(config.RouterUUID, request.Resources.RouterUUID).Error("Placement: failed to add allocation resources to cache")
	}

	taskPlacer.mutex.Lock()
	taskPlacer.queue[request.Resources.RouterUUID] = request
	taskPlacer.mutex.Unlock()
}

func (p *placer) dequeue(request *PlacementRequest) {
	p.mutex.Lock()
	if p.queue[request.Resources.RouterUUID] == request {
		delete(p.queue, request.Resources.RouterUUID)
	}
	p.mutex.Unlock()

	if err := resourcesToAllocate.RemoveEntity(request.Resources); err != nil {
		log.WithError(err).WithField(config.RouterUUID, request.Resources.RouterUUID).Error("Placement: failed to remove allocation resources from cache")
	}
}

func (p *placer) place(ctx context.Context) {
	now := time.Now()
	pending := make([]*PlacementRequest, 0)
	dropped := make([]*PlacementRequest, 0)

	p.mutex.Lock()
	for _, request := range p.queue {
		switch {
		case request.Ctx.Err() != nil:
			dropped = append(dropped, request)
		case now.Before(request.nextAttempt):
		default:
			pending = append(pending, request)
		}
	}
	p.mutex.Unlock()

	for _, request := range dropped {
		log.WithFields(log.Fields{config.RouterUUID: request.Resources.RouterUUID, "lastError": request.LastError()}).
			Info("Placement: request dropped, register stopped waiting")
		p.dequeue(request)
	}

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

		instance, unhealthy, detail := p.pickInstance(request)
		if instance == nil {
			request.setLastError(detail)
			continue
		}

		if unhealthy && !request.unhealthyLogged {
			request.unhealthyLogged = true
			log.WithFields(log.Fields{
				config.RouterUUID:  request.Resources.RouterUUID,
				"subnetId":         instance.subnetId,
				"availabilityZone": instance.availabilityZone,
			}).Errorf("Placement: all candidate subnets are unhealthy (%s); placing anyway, check AWS Health and free IPs of the subnets", detail)
		}

		instance.cpu -= request.Resources.Cpu
		instance.memory -= request.Resources.Memory
		instance.taskCount++

		sem <- struct{}{}
		wg.Add(1)
		go func(request *PlacementRequest, instance placementInstance) {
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
	for arn, marker := range p.eniFull {
		if current, ok := taskCounts[arn]; !ok || current < marker.taskCount || time.Since(marker.at) > eniFullTimeout {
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

func (p *placer) pickInstance(request *PlacementRequest) (*placementInstance, bool, string) {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	resources := request.Resources
	var candidates []*placementInstance
	var bestUnhealthy *placementInstance
	for _, instance := range p.instances[resources.CapacityProvider] {
		if instance.cpu < resources.Cpu || instance.memory < resources.Memory {
			continue
		}

		if marker, ok := p.eniFull[instance.arn]; ok && instance.taskCount >= marker.taskCount {
			continue
		}


		if p.isSubnetUnhealthy(instance.subnetId) {
			if betterFit(instance, bestUnhealthy) {
				bestUnhealthy = instance
			}
			continue
		}

		candidates = append(candidates, instance)
	}

	if len(candidates) != 0 {
		sort.Slice(candidates, func(i, j int) bool {
			return betterFit(candidates[i], candidates[j])
		})
		return candidates[rand.Intn(min(placementCandidates, len(candidates)))], false, ""
	}

	if bestUnhealthy != nil {
		return bestUnhealthy, true, p.unhealthySubnetsSummary()
	}

	lastError := waitingForCapacity
	if unhealthy := p.unhealthySubnetsSummary(); unhealthy != "" {
		lastError = fmt.Sprintf("%s; unhealthy subnets: %s", lastError, unhealthy)
	}

	return nil, false, lastError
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

func logOnChange(l *log.Entry, request *PlacementRequest, reason string, level log.Level, message string) {
	if !request.setLastError(reason) {
		level = log.DebugLevel
	}
	l.Log(level, message)
}

func (p *placer) startTask(ctx context.Context, request *PlacementRequest, instance placementInstance) {
	l := log.WithFields(log.Fields{
		config.RouterUUID:   request.Resources.RouterUUID,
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
		p.handleStartTaskError(l, request, instance, err)
		return
	}

	request.clientErrorCode, request.clientErrorCount = "", 0

	if len(output.Failures) != 0 {
		reason := aws.ToString(output.Failures[0].Reason)
		detail := aws.ToString(output.Failures[0].Detail)

		switch {
		case reason == "RESOURCE:ENI":
			p.mutex.Lock()
			p.eniFull[instance.arn] = eniMarker{taskCount: instance.taskCount - 1, at: time.Now()}
			p.mutex.Unlock()
		case strings.HasPrefix(reason, "RESOURCE:"), reason == "AGENT":
		default:
			p.reportSubnetFailure(instance, fmt.Sprintf("%s %s", reason, detail))
		}

		logOnChange(l.WithFields(log.Fields{"reason": reason, "detail": detail}), request, strings.TrimSpace(fmt.Sprintf("%s %s", reason, detail)),
			log.WarnLevel, "Placement: StartTask returned failure, request stays queued")
		request.retryAfter(retryDelay, retryJitter)
		p.invalidateInstances()
		return
	}

	if len(output.Tasks) == 0 {
		logOnChange(l, request, "StartTask response contains no tasks", log.WarnLevel, "Placement: StartTask response contains no tasks, request stays queued")
		request.retryAfter(retryDelay, retryJitter)
		p.invalidateInstances()
		return
	}

	taskArn := aws.ToString(output.Tasks[0].TaskArn)
	taskId := strings.Split(taskArn, "/")[2]
	l = l.WithField(config.TaskIdKey, taskId)

	p.dequeue(request)

	result := PlacementResult{TaskArn: taskArn, SubnetId: instance.subnetId, AvailabilityZone: instance.availabilityZone}
	if !utils.SendToChanIfNotBlocked(request.ResultCh, result) {
		l.Warn("Placement: task started after register stopped waiting, stopping it")
		go StopTaskForcibly(context.Background(), taskId, mapper.TaskStartupFailure)
		return
	}

	p.mutex.Lock()
	p.tracked[taskArn] = trackedTask{subnetId: instance.subnetId, availabilityZone: instance.availabilityZone, startedAt: time.Now()}
	p.mutex.Unlock()

	l.Info("Placement: task started")
}

func (p *placer) handleStartTaskError(l *log.Entry, request *PlacementRequest, instance placementInstance, err error) {
	l = l.WithError(err)

	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		request.clientErrorCode, request.clientErrorCount = "", 0
		logOnChange(l, request, err.Error(), log.ErrorLevel, "Placement: StartTask failed, request stays queued")
		p.reportSubnetFailure(instance, err.Error())
		request.retryAfter(retryDelay, retryJitter)
		p.invalidateInstances()
		return
	}

	code, message := apiErr.ErrorCode(), apiErr.ErrorMessage()
	switch {
	case code == "ThrottlingException":
		logOnChange(l, request, code, log.WarnLevel, "Placement: StartTask throttled, request stays queued")
		p.throttled.Store(true)
		request.retryAfter(throttleDelay, throttleJitter)
		return
	case code == "ClientException" && strings.Contains(message, "TaskDefinition not found"):
		l.Error("Placement: task definition not found")
		p.fail(request, fmt.Sprintf("image not found: '%s'", request.Family))
		return
	case code == "AccessDeniedException", code == "InvalidParameterException", code == "ClusterNotFoundException":
		l.Error("Placement: StartTask rejected")
		p.fail(request, fmt.Sprintf("failed to start task: %s", code))
		return
	case code == "ClientException" && strings.Contains(message, "capacity limit exceeded"):
		request.clientErrorCode, request.clientErrorCount = "", 0
	case apiErr.ErrorFault() == smithy.FaultClient:
		if request.clientErrorCode == code {
			request.clientErrorCount++
		} else {
			request.clientErrorCode, request.clientErrorCount = code, 1
		}

		if request.clientErrorCount >= clientErrorThreshold {
			l.Errorf("Placement: StartTask rejected %d times in a row", request.clientErrorCount)
			p.fail(request, fmt.Sprintf("failed to start task: %s", code))
			return
		}
	default:
		request.clientErrorCode, request.clientErrorCount = "", 0
	}

	logOnChange(l, request, fmt.Sprintf("%s: %s", code, message), log.ErrorLevel, "Placement: StartTask failed, request stays queued")
	p.reportSubnetFailure(instance, message)
	request.retryAfter(retryDelay, retryJitter)
	p.invalidateInstances()
}

func (p *placer) fail(request *PlacementRequest, reason string) {
	p.dequeue(request)
	utils.SendToChanIfNotBlocked(request.ErrCh, errors.New(reason))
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
