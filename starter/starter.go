package starter

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/cachemaps"
	"github.com/zebrunner/esg/cachemaps/mapper"
	"github.com/zebrunner/esg/cachemaps/utilsmap"
	"github.com/zebrunner/esg/capabilities"
	"github.com/zebrunner/esg/config"
	"github.com/zebrunner/esg/environment"
	envtype "github.com/zebrunner/esg/environment/envType"
	"github.com/zebrunner/esg/playwright"
	"github.com/zebrunner/esg/selenium"
	"github.com/zebrunner/esg/service"
	"github.com/zebrunner/esg/utils"
	"github.com/zebrunner/esg/zebrunner"
)

var (
	GenericCtxWorker CtxWorker
)

func init() {
	GenericCtxWorker = CtxWorker{
		ctxMutex: sync.Mutex{},
		CtxMap:   make(map[string]context.Context, 0),
	}
}

type CtxWorker struct {
	ctxMutex sync.Mutex
	CtxMap   map[string]context.Context
}

func (ctxWorker *CtxWorker) Active() map[string]context.Context {
	ctxWorker.ctxMutex.Lock()
	defer ctxWorker.ctxMutex.Unlock()
	return maps.Clone(ctxWorker.CtxMap)
}

func (ctxWorker *CtxWorker) append(routerUUID string, ctx context.Context) {
	ctxWorker.ctxMutex.Lock()
	ctxWorker.CtxMap[routerUUID] = ctx
	ctxWorker.ctxMutex.Unlock()
	go func(genericUUID string, ctx context.Context) {
		<-ctx.Done()
		ctxWorker.ctxMutex.Lock()
		delete(ctxWorker.CtxMap, genericUUID)
		ctxWorker.ctxMutex.Unlock()
	}(routerUUID, ctx)
}

type ServiceStarter interface {
	StartService(context.Context) (map[string]interface{}, *utils.SeleniumError)
}

type startBasis struct {
	ServiceStart  time.Time
	lastFailure   *utils.ClientError
	phaseTimes    []string
	phaseName     string
	phaseStarted  time.Time
	serverWait    time.Duration
	stepTimes     stepTimes
	Log           *log.Entry
	GinCtx        *gin.Context
	Request       *http.Request
	DriverReqCaps *capabilities.RequestCaps
	Env           *environment.ExecutionEnvironment
	Phases        []phase
	Task          *ecsTypes.Task
	TaskId        *string
	MapperEntity  *mapper.Mapper
	Reply         map[string]interface{}
}

type stepTimes struct {
	preparation, server, containers, browser time.Duration
}

// essential error -> stop service, non essential error -> retry service start
type phase struct {
	name string
	run  func(context.Context) (*utils.SeleniumError, error)
}

func (p phase) failure(err error) *utils.ClientError {
	message := "Startup failed: unknown error."
	switch p.name {
	case "network_setup":
		message = "Startup failed: ESG could not get the server address."
	case "webdriver_startup":
		message = "Browser did not respond to the session request."
	}
	return utils.AsClientError(err, message)
}

func missingImageMessage(caps *capabilities.Capabilities) string {
	parts := make([]string, 0)
	for _, part := range []string{caps.BrowserName.ToPrimitive(), caps.BrowserVersion.ToPrimitive(), caps.PlaywrightVersion.ToPrimitive()} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	name := strings.Join(parts, " ")
	if name == "" {
		name = "the requested browser"
	}
	if platform := caps.PlatformName.ToPrimitive(); platform != "" {
		name += " on platform " + platform
	}
	return fmt.Sprintf("No image found for %s. Check the browser name and version.", name)
}

func (s *startBasis) appendPhase(name string, run func(context.Context) (*utils.SeleniumError, error)) {
	s.Phases = append(s.Phases, phase{name, run})
}

func (s *startBasis) addPhaseTime(name string, started time.Time) {
	s.phaseTimes = append(s.phaseTimes, fmt.Sprintf("%s=%s", name, time.Since(started).Round(100*time.Millisecond)))
}

func (s *startBasis) containersStatus(status string) string {
	switch status {
	case "PROVISIONING":
		return "waiting for a free server."
	case "PENDING", "ACTIVATING":
		return "server found, containers not started."
	case "RUNNING":
		if s.Env.Type == envtype.GENERIC {
			return "containers started, test executor not ready."
		}
		return "containers started, browser not ready."
	}
	return "no container status from AWS."
}

func (s *startBasis) readServerWait(request *waitRequest) {
	if foundAt := request.serverFoundAt.Load(); foundAt != nil {
		s.serverWait = foundAt.Sub(s.phaseStarted)
	} else {
		s.serverWait = time.Since(s.phaseStarted)
	}
}

func (s *startBasis) addStepTime(phaseName string, duration time.Duration) {
	switch phaseName {
	case "task_registration":
		s.stepTimes.server += duration
	case "task_startup":
		serverWait := min(max(s.serverWait, 0), duration)
		s.stepTimes.server += serverWait
		s.stepTimes.containers += duration - serverWait
	case "network_setup":
		s.stepTimes.containers += duration
	case "webdriver_startup", "playwright_startup":
		s.stepTimes.browser += duration
	default:
		s.stepTimes.preparation += duration
	}
}

func (t stepTimes) String() string {
	parts := make([]string, 0)
	for _, step := range []struct {
		name     string
		duration time.Duration
	}{{"preparing the run", t.preparation}, {"waiting for a server", t.server}, {"starting containers", t.containers}, {"starting the browser", t.browser}} {
		if duration := step.duration.Round(time.Second); duration > 0 {
			parts = append(parts, step.name+" "+utils.FormatDuration(duration))
		}
	}
	return strings.Join(parts, ", ")
}

func (s *startBasis) startupInterrupted(ctx context.Context, status string) *utils.SeleniumError {
	if ctx.Err() == context.Canceled {
		return utils.CreationErr(fmt.Errorf("Startup canceled: client disconnected."))
	}
	subject := "Browser session"
	if s.Env.Type == envtype.GENERIC {
		subject = "Test executor"
	}
	attempts := ""
	if count := s.MapperEntity.RegistrationAttempts; count > 1 {
		attempts = fmt.Sprintf(" (%d attempts)", count)
	}
	s.addStepTime(s.phaseName, time.Since(s.phaseStarted))

	message := fmt.Sprintf("%s did not start within %s.", subject, utils.FormatDuration(config.Conf.ServiceStartupTimeout))
	details := fmt.Sprintf("Last state%s: %s", attempts, status)
	if times := s.stepTimes.String(); times != "" {
		details += fmt.Sprintf(" Time used: %s.", times)
	}
	if s.lastFailure != nil {
		if s.lastFailure.ClientCause {
			message += " Last error: " + s.lastFailure.Message
		}
		details += " Details: " + s.lastFailure.Error()
	}
	return utils.CreationErr(fmt.Errorf("%s", message), details)
}

func (s *startBasis) registerTaskPhase(ctx context.Context) (*utils.SeleniumError, error) {
	waitRequest := WaitForTaskRegister(ctx, s.Env, s.MapperEntity.RouterUUID)
	var taskArn string
	var essentialReason, nonEssential error
	select {
	case <-ctx.Done():
	case essentialReason = <-waitRequest.EssentialErrCh:
	case nonEssential = <-waitRequest.NonEssentialErrCh:
	case taskArn = <-waitRequest.ResponseCh:
	}

	waitRequest.mu.Lock()
	s.MapperEntity.RegistrationAttempts += waitRequest.attempts
	if waitRequest.lastFailure != nil {
		s.lastFailure = waitRequest.lastFailure
	}
	waitRequest.mu.Unlock()

	if taskArn != "" {
		taskId := strings.Split(taskArn, "/")[2]
		s.Log = s.Log.WithField(config.TaskIdKey, taskId)
		s.MapperEntity.TaskId = taskId
		if s.Env.Type == envtype.GENERIC {
			if err := mapper.WriteStartingTask(s.MapperEntity.RouterUUID, taskId); err != nil {
				s.Log.WithError(err).Warn("Failed to save the starting task in Redis")
			}
		}
		s.Reply = map[string]interface{}{"taskId": s.MapperEntity.RouterUUID}
		return nil, nil
	}
	if ctx.Err() != nil {
		return s.startupInterrupted(ctx, "waiting for a free server."), nil
	}
	var setupFailure *utils.ClientError
	if errors.As(essentialReason, &setupFailure) {
		return utils.CreationErr(fmt.Errorf("%s", setupFailure.Message), setupFailure.Error()), nil
	}
	if essentialReason != nil {
		return utils.CreationErr(fmt.Errorf("%s", missingImageMessage(s.Env.Capabilities)), essentialReason.Error()), nil
	}
	if nonEssential != nil {
		return nil, nonEssential
	}
	return utils.CreationErr(fmt.Errorf("Startup failed: AWS did not return the task ID."), "RunTask response has no task ID."), nil
}

func (s *startBasis) startTaskPhase(ctx context.Context) (essential *utils.SeleniumError, nonEssential error) {
	waitRequest := taskWaiter.waitFor(ctx, s.MapperEntity.TaskId)
	defer s.readServerWait(waitRequest)
	select {
	case <-ctx.Done():
		status, _ := waitRequest.lastStatus.Load().(string)
		s.readServerWait(waitRequest)
		essential = s.startupInterrupted(ctx, s.containersStatus(status))
		return
	case essentialReason := <-waitRequest.EssentialErrCh:
		failure := phase{name: "task_startup"}.failure(essentialReason)
		essential = utils.CreationErr(fmt.Errorf("%s", failure.Message), failure.Error())
		return
	case nonEssential = <-waitRequest.NonEssentialErrCh:
		return
	case s.Task = <-waitRequest.ResponseCh:
		healthyTime := time.Now()
		s.MapperEntity.HealthAt = &healthyTime
		s.MapperEntity.AccessedAt = &healthyTime
		s.Reply = map[string]interface{}{"taskId": s.MapperEntity.RouterUUID}
		return nil, nil
	}
}

func (s *startBasis) setNetworkPhase(ctx context.Context) (essential *utils.SeleniumError, nonEssential error) {
	waitRequest := instanceWorker.waitForInstance(ctx, s.Task)
	select {
	case <-ctx.Done():
		essential = s.startupInterrupted(ctx, "containers started, server address not received.")
		return
	case essentialReason := <-waitRequest.EssentialErrCh:
		essential = utils.CreationErr(fmt.Errorf("%s", phase{name: "network_setup"}.failure(essentialReason).Message), essentialReason.Error())
		return
	case nonEssential = <-waitRequest.NonEssentialErrCh:
		return
	case instance := <-waitRequest.ResponseCh:
		s.Log = s.Log.WithField("_ec2Id", aws.ToString(instance.InstanceId))
		if config.Conf.UsePublicIp {
			s.Env.Network.IP = aws.ToString(instance.PublicIpAddress)
		} else {
			s.Env.Network.IP = aws.ToString(instance.PrivateIpAddress)
		}

		nonEssential = s.setHostPort()
		if nonEssential != nil {
			return
		}

		s.MapperEntity.Network = *s.Env.Network
		s.Reply = map[string]interface{}{"taskId": s.MapperEntity.RouterUUID}
		return nil, nil
	}
}

func (s *startBasis) startDriverPhase(ctx context.Context) (essential *utils.SeleniumError, nonEssential error) {
	waitRequest := selenium.WaitForSessionStart(ctx, s.Env.Network, s.DriverReqCaps, s.Log)
	select {
	case <-ctx.Done():
		essential = s.startupInterrupted(ctx, "browser started, session not created.")
		return
	case essentialReason := <-waitRequest.EssentialErrCh:
		if ctx.Err() != nil {
			return s.startupInterrupted(ctx, "browser started, session not created."), nil
		}
		essential = utils.CreationErr(fmt.Errorf("%s", phase{name: "webdriver_startup"}.failure(essentialReason).Message), essentialReason.Error())
		return
	case nonEssential = <-waitRequest.NonEssentialErrCh:
		return
	case s.Reply = <-waitRequest.ResponseCh:
		var sessionId string
		// replace sessionId from driver response with router uuid
		sessionId, nonEssential = replaceSessionId(s.Reply, s.MapperEntity.RouterUUID)
		if sessionId == "" {
			if nonEssential == nil {
				nonEssential = fmt.Errorf("session id in driver response is empty")
			}
			return
		}

		s.Log = s.Log.WithField(config.SessionIdKey, sessionId)

		nonEssential = modifyDriverReply(s.Reply, s.Env)
		if nonEssential != nil {
			return
		}
		s.MapperEntity.SessionID = sessionId
		return nil, nil
	}
}

func (s *startBasis) waitPlaywrightReadyPhase(ctx context.Context) (essential *utils.SeleniumError, nonEssential error) {
	_, err := playwright.WaitReady(ctx, s.Env.Network)
	if err != nil {
		failure := s.startupInterrupted(ctx, utils.AsClientError(err, "Playwright browser is not responding.").Error())
		failure.DebugInfo = append(failure.DebugInfo, err.Error())
		return failure, nil
	}
	return nil, nil
}

func (s *startBasis) setHostPort() error {
	if s.Task == nil {
		return fmt.Errorf("task is nil")
	}

	for _, endpoint := range s.Env.Network.Endpoints {
		hostPort, ok := searchHostPort(s.Task, endpoint.ContainerPort)
		if !ok {
			return fmt.Errorf("host port not found. containerPort=%d", endpoint.ContainerPort)
		}
		endpoint.HostPort = hostPort
	}

	return nil
}

const cancelCheckInterval = 5 * time.Second

func cancelStartupOnAbort(ctx context.Context, routerUUID string, cancelStartup context.CancelFunc) {
	ticker := time.NewTicker(cancelCheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		if m, err := mapper.Find(routerUUID); err == nil && m.StopReason == mapper.TaskAborted {
			cancelStartup()
			return
		}
	}
}

type genericStarter struct {
	basis        *startBasis
	finalizeFunc func(basis *startBasis)
}

func (starter genericStarter) StartService(startupTime context.Context) (map[string]interface{}, *utils.SeleniumError) {
	genericCtx, genericCtxCancel := context.WithCancel(context.Background())
	// add to genericCtxMap
	GenericCtxWorker.append(starter.basis.MapperEntity.RouterUUID, genericCtx)
	// override request context, as after response is sent, request context is canceled
	starter.basis.Request = starter.basis.Request.WithContext(genericCtx)
	if launchUUID := starter.basis.Env.Capabilities.LaunchUUID.ToPrimitive(); launchUUID != "" {
		if err := mapper.WriteLaunchOwner(starter.basis.MapperEntity.Workspace, launchUUID, starter.basis.MapperEntity.RouterUUID); err != nil {
			starter.basis.Log.WithError(err).Warn("Failed to save the launch owner in Redis")
		}
	}
	startupTime, cancelStartup := context.WithCancel(startupTime)
	go cancelStartupOnAbort(genericCtx, starter.basis.MapperEntity.RouterUUID, cancelStartup)
	go func() {
		defer genericCtxCancel()
		defer cancelStartup()

		// create new task definition for generic task
		started := time.Now()
		taskDefinition, err := service.CreateTaskDefinition(genericCtx, starter.basis.Env.ContainerDefinitions(), starter.basis.Env.Volume(), starter.basis.Env.TaskDefinitionFamily, starter.basis.Env.TaskRoleArn)
		l := starter.basis.Log.WithFields(log.Fields{"phase": "task_definition", "duration": time.Since(started)})
		// abort launch if failed to create new task definition
		if err != nil {
			l.WithError(err).Error("Failed to create the executor task definition")
			starter.basis.MapperEntity.StopReason = mapper.TaskStartupFailure
			message := "Failed to create the test executor task. Contact your ESG administrator."
			if reason, rejected := strings.CutPrefix(utils.AwsErrorMessage(err), "AWS rejected the request: "); rejected {
				message = fmt.Sprintf("Invalid test executor settings: %s. Check the image, CPU, memory, and environment variables.", reason)
			}
			starter.basis.MapperEntity.StopDetails = message
			starter.basis.MapperEntity.StartupDuration = time.Since(starter.basis.ServiceStart)
			starter.basis.MapperEntity.LogExecutionSummary(nil)
			basicStarter(starter).finalizeOnFailure()
			zebrunner.AbortLaunch(starter.basis.MapperEntity.RouterUUID, starter.basis.MapperEntity.Workspace,
				starter.basis.Env.Capabilities.LaunchUUID.ToPrimitive(), utils.WithReference(starter.basis.MapperEntity.StopDetails, starter.basis.MapperEntity.RouterUUID))
			return
		}
		starter.basis.addPhaseTime("task_definition", started)
		starter.basis.addStepTime("task_definition", time.Since(started))
		l.Debug("Startup phase completed")
		// set revision of newly created task definition
		starter.basis.Env.TaskDefinitionFamily = fmt.Sprintf("%s:%v", starter.basis.Env.TaskDefinitionFamily, taskDefinition.Revision)

		_, startErr := basicStarter(starter).StartService(startupTime)

		// abort launch if service startup returned error
		executorFinished := starter.basis.MapperEntity.StopReason == mapper.TaskFinished && starter.basis.MapperEntity.StopDetails == ""
		if startErr != nil && !executorFinished {
			zebrunner.AbortLaunch(starter.basis.MapperEntity.RouterUUID, starter.basis.MapperEntity.Workspace,
				starter.basis.Env.Capabilities.LaunchUUID.ToPrimitive(), utils.WithReference(startErr.MainErr.Error(), starter.basis.MapperEntity.RouterUUID))
		}
	}()

	return gin.H{"taskId": starter.basis.MapperEntity.RouterUUID}, nil
}

type basicStarter struct {
	basis        *startBasis
	finalizeFunc func(basis *startBasis)
}

func (starter basicStarter) finalize() {
	if starter.finalizeFunc != nil {
		starter.finalizeFunc(starter.basis)
	}
}

func (starter basicStarter) StartService(startupTime context.Context) (map[string]interface{}, *utils.SeleniumError) {
	starter.basis.Log.Debug("Starting execution environment")

	for i := 0; true; i++ {
		logCopy := starter.basis.Log
		mapperEntityCopy := *starter.basis.MapperEntity
		starter.basis.Log = starter.basis.Log.WithField("attempt", i+1)
		starter.basis.MapperEntity.StartupAttempts = i + 1
		success := true

		for _, phase := range starter.basis.Phases {
			starter.basis.Log.WithField("phase", phase.name).Debug("Starting execution phase")
			started := time.Now()
			starter.basis.phaseName, starter.basis.phaseStarted = phase.name, started
			essential, nonEssential := phase.run(startupTime)
			if essential == nil {
				starter.basis.addStepTime(phase.name, time.Since(started))
			}
			l := starter.basis.Log.WithFields(log.Fields{
				"registrationAttempts": starter.basis.MapperEntity.RegistrationAttempts,
				"phase":                phase.name,
				"duration":             time.Since(started),
				"elapsed":              time.Since(starter.basis.ServiceStart),
			})

			me, _ := mapper.Find(starter.basis.MapperEntity.RouterUUID)
			var exitError *utils.SeleniumError
			executorFinished := me != nil && me.StopReason == mapper.TaskFinished
			aborted := me != nil && me.StopReason == mapper.TaskAborted
			if essential != nil && !executorFinished && !aborted {
				starter.basis.MapperEntity.StopReason = mapper.TaskStartupFailure
				exitError = essential
			} else if aborted || executorFinished {
				starter.basis.MapperEntity.StopReason = me.StopReason
				var cloneFailure *utils.ClientError
				if executorFinished && errors.As(nonEssential, &cloneFailure) && cloneFailure.CloneFailed {
					starter.basis.MapperEntity.StopDetails = cloneFailure.Message
				}
				exitError = utils.CreationErr(fmt.Errorf("%s", starter.basis.MapperEntity.StopMessage()))
			} else if starter.basis.Request.Context().Err() != nil {
				starter.basis.MapperEntity.StopReason = mapper.TaskStartupFailure
				exitError = utils.CreationErr(fmt.Errorf("Startup canceled: client disconnected."))
			}

			if exitError != nil {
				if starter.basis.MapperEntity.StopReason == mapper.TaskStartupFailure {
					starter.basis.MapperEntity.StopDetails = exitError.MainErr.Error()
				}
				starter.basis.MapperEntity.StartupDuration = time.Since(starter.basis.ServiceStart)
				starter.basis.MapperEntity.LogExecutionSummary(nil)
				if essential == nil || executorFinished || startupTime.Err() == context.Canceled {
					l.WithError(exitError).Info("Startup interrupted")
				} else {
					l.WithError(exitError).Error("Startup failed")
				}
				starter.basis.GinCtx.Set(config.RouterUUID, starter.basis.MapperEntity)
				starter.finalizeOnFailure()
				return nil, exitError
			}

			if nonEssential != nil {
				starter.basis.lastFailure = phase.failure(nonEssential)
				l.WithError(nonEssential).Warn("Startup phase failed, retrying execution")
				// flush data, next retry
				if err := service.StopTaskForcibly(context.Background(), starter.basis.MapperEntity.TaskId, mapper.TaskStartupFailure); err != nil {
					l.WithError(err).Error("Failed to stop the task before the retry, it may still be running")
				}
				starter.basis.Log = logCopy
				mapperEntityCopy.RegistrationAttempts = starter.basis.MapperEntity.RegistrationAttempts
				starter.basis.MapperEntity = &mapperEntityCopy
				starter.basis.Task = nil
				// flag for retries execution
				success = false
				break
			}
			starter.basis.addPhaseTime(phase.name, started)
			l.Debug("Startup phase completed")
		}

		if success {
			// all phases executed, no errors, finalize service start and return reply
			starter.basis.GinCtx.Set(config.RouterUUID, starter.basis.MapperEntity)
			readyAt := time.Now()
			starter.basis.MapperEntity.ReadyAt = &readyAt
			starter.basis.MapperEntity.StartupDuration = readyAt.Sub(starter.basis.ServiceStart)
			starter.finalize()
			l := starter.basis.Log.WithFields(log.Fields{
				"totalDuration":        starter.basis.MapperEntity.StartupDuration,
				"registrationAttempts": starter.basis.MapperEntity.RegistrationAttempts,
				"phases":               strings.Join(starter.basis.phaseTimes, ", "),
			})
			if id := starter.basis.MapperEntity.SessionID; id != "" {
				l = l.WithField(config.SessionIdKey, id)
			}
			l.Info("Execution startup completed")
			return starter.basis.Reply, nil
		}
	}

	return nil, utils.UnknownErr(fmt.Errorf("Startup failed: unknown error."))
}

func (starter basicStarter) finalizeOnFailure() {
	// stop service starter, return error
	starter.basis.MapperEntity.Status = mapper.Stopped
	if starter.basis.MapperEntity.TaskId == "" {
		err := mapper.WritedByWorker(starter.basis.MapperEntity, nil, nil, 5*time.Minute)
		if err != nil {
			starter.basis.Log.WithError(err).Error("Failed to save the stopped session in Redis")
		}

	} else {
		err := service.StopTaskForcibly(context.Background(), starter.basis.MapperEntity.TaskId, starter.basis.MapperEntity.StopReason)
		if err != nil {
			starter.basis.Log.WithError(err).Error("Failed to stop the task after a startup failure")
		}

		err = mapper.WritedByWorker(starter.basis.MapperEntity, []cachemaps.SetType{cachemaps.TASK}, nil, 0)
		if err != nil {
			starter.basis.Log.WithError(err).Error("Failed to save the stopped session in Redis")
		}
	}
}

func GetServiceStarter(env *environment.ExecutionEnvironment, workspace string, routerUUID string, reqCaps *capabilities.RequestCaps, c *gin.Context, l *log.Entry) ServiceStarter {
	basis := &startBasis{
		ServiceStart:  time.Now(),
		Log:           l,
		GinCtx:        c,
		Request:       c.Request,
		Env:           env,
		Phases:        make([]phase, 0),
		Reply:         make(map[string]interface{}, 0),
		DriverReqCaps: reqCaps,
	}

	var err error
	basis.MapperEntity, err = mapper.CreateEntity(workspace, routerUUID, env.Capabilities, env.Network, 15*time.Minute)
	if err != nil {
		basis.Log.WithError(err).Error("Failed to save the new session in Redis")
	}
	basis.GinCtx.Set(config.RouterUUID, basis.MapperEntity)

	basis.appendPhase("task_registration", basis.registerTaskPhase)
	basis.appendPhase("task_startup", basis.startTaskPhase)
	if env.Type != envtype.GENERIC {
		basis.appendPhase("network_setup", basis.setNetworkPhase)
	}

	var starter ServiceStarter
	if env.Type == envtype.GENERIC {
		starter = genericStarter{
			basis: basis,
			finalizeFunc: func(s *startBasis) {
				// #1056: Small chance of double shaping on generic task abort
				for {
					if ok := utilsmap.AcquireLock(s.MapperEntity.RouterUUID); ok {
						break
					}
					time.Sleep(10 * time.Second)
				}

				actuallMapperEntity, _ := mapper.Find(s.MapperEntity.RouterUUID)
				if actuallMapperEntity == nil || actuallMapperEntity.StopReason == "" {
					s.MapperEntity.Status = mapper.Active
				} else if actuallMapperEntity.Status == mapper.Stopped {
					s.MapperEntity.Status = actuallMapperEntity.Status
					s.MapperEntity.StopReason = actuallMapperEntity.StopReason
					s.MapperEntity.StopDetails = actuallMapperEntity.StopDetails
				} else {
					s.MapperEntity.StopReason = actuallMapperEntity.StopReason
					s.MapperEntity.Status = mapper.Stopped

					err := service.StopTaskForcibly(context.Background(), s.MapperEntity.TaskId, actuallMapperEntity.StopReason)
					if err != nil {
						s.Log.WithError(err).Error("Failed to stop the test executor that was canceled during startup")
					}
				}

				err := mapper.WritedByWorker(s.MapperEntity, []cachemaps.SetType{cachemaps.TASK}, nil, 0)
				if err != nil {
					basis.Log.WithError(err).Error("Failed to save the started session in Redis")
				}

				err = utilsmap.ReleaseLock(s.MapperEntity.RouterUUID)
				if err != nil {
					s.Log.WithError(err).Error("Failed to release the session lock")
				}
			},
		}
	} else if env.Type == envtype.CYPRESS {
		starter = basicStarter{
			basis: basis,
			finalizeFunc: func(s *startBasis) {
				accessedAt := time.Now()
				s.MapperEntity.AccessedAt = &accessedAt
				s.MapperEntity.Status = mapper.Cypress

				err := mapper.WritedByWorker(s.MapperEntity, []cachemaps.SetType{cachemaps.TASK}, nil, 0)
				if err != nil {
					basis.Log.WithError(err).Error("Failed to save the started session in Redis")
				}
			},
		}
	} else if env.Type == envtype.PLAYWRIGHT {
		basis.appendPhase("playwright_startup", basis.waitPlaywrightReadyPhase)

		starter = basicStarter{
			basis: basis,
			finalizeFunc: func(s *startBasis) {
				accessedAt := time.Now()
				s.MapperEntity.AccessedAt = &accessedAt
				s.MapperEntity.Status = mapper.Active
				// Playwright has no webdriver session, so mirror the uuid to keep the session routes usable.
				s.MapperEntity.SessionID = s.MapperEntity.RouterUUID
				s.Reply = map[string]interface{}{"sessionId": s.MapperEntity.SessionID}

				go func() {
					err := selenium.StartRecording(&s.MapperEntity.Network)
					if err != nil {
						basis.Log.WithError(err).Error("Failed to start recording")
					}
				}()

				err := mapper.WritedByWorker(s.MapperEntity, []cachemaps.SetType{cachemaps.SESSION, cachemaps.TASK}, nil, 0)
				if err != nil {
					basis.Log.WithError(err).Error("Failed to save the started session in Redis")
				}
			},
		}
	} else {
		basis.appendPhase("webdriver_startup", basis.startDriverPhase)
		starter = basicStarter{
			basis: basis,
			finalizeFunc: func(s *startBasis) {
				accessedAt := time.Now()
				s.MapperEntity.AccessedAt = &accessedAt
				s.MapperEntity.Status = mapper.Active

				err := mapper.WritedByWorker(s.MapperEntity, []cachemaps.SetType{cachemaps.SESSION, cachemaps.TASK}, nil, 0)
				if err != nil {
					basis.Log.WithError(err).Error("Failed to save the started session in Redis")
				}
			},
		}
	}

	return starter
}

func searchHostPort(task *ecsTypes.Task, containerPort int64) (port int64, ok bool) {
	for _, container := range task.Containers {
		for _, networkBinding := range container.NetworkBindings {
			if int64(aws.ToInt32(networkBinding.ContainerPort)) == containerPort {
				return int64(aws.ToInt32(networkBinding.HostPort)), true
			}
		}
	}

	return 0, false
}

// replaceSessionId returns actual driver's session id and changes it value in driverResponse map with router uuid.
func replaceSessionId(driverResponse map[string]interface{}, routerUUID string) (string, error) {
	// Get driverSessionId from root. For unknown reason opera returns driverSessionId in root of object
	driverSessionId, ok := driverResponse["sessionId"].(string)
	if ok {
		// if driverSessionId found, change it in response map with router UUID
		driverResponse["sessionId"] = routerUUID
		// return actual driverSessionId
		return driverSessionId, nil
	}

	// Get session from value
	value, ok := driverResponse["value"].(map[string]interface{})
	if !ok {
		return "", fmt.Errorf("`value` must be an object")
	}

	driverSessionId, ok = value["sessionId"].(string)
	if ok {
		// if driverSessionId found, change it in response map with router UUID
		value["sessionId"] = routerUUID
		// return actual driverSessionId
		return driverSessionId, nil
	}

	return "", fmt.Errorf("failed to find sessionId field in response")
}

func modifyDriverReply(driverReply map[string]interface{}, env *environment.ExecutionEnvironment) error {
	capsToAdd := map[string]interface{}{
		"enableVideo": env.Capabilities.EnableVideo,
		"enableVNC":   env.Capabilities.EnableVNC,
	}

	value, ok := driverReply["value"].(map[string]interface{})
	if !ok {
		return fmt.Errorf("`value` must be an object")
	}

	capabilities, ok := value["capabilities"].(map[string]interface{})
	if !ok {
		return fmt.Errorf("`capabilities` must be an object")
	}

	for k, v := range capsToAdd {
		capabilities[k] = v
	}

	return nil
}
