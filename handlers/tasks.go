package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"path"
	"strings"
	"time"

	"github.com/aerokube/util"
	"github.com/aws/aws-sdk-go-v2/aws"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/cachemaps/loginlimiter"
	"github.com/zebrunner/esg/cachemaps/mapper"
	"github.com/zebrunner/esg/cachemaps/utilsmap"
	"github.com/zebrunner/esg/capabilities"
	"github.com/zebrunner/esg/config"
	"github.com/zebrunner/esg/db"
	"github.com/zebrunner/esg/environment"
	"github.com/zebrunner/esg/selenium"
	"github.com/zebrunner/esg/service"
	"github.com/zebrunner/esg/starter"
	"github.com/zebrunner/esg/utils"
	"github.com/zebrunner/esg/zebrunner"
	"golang.org/x/net/websocket"
)

const (
	browserService          = "browser"
	stopReasonLockPrefix    = "stop-reason-check:"
	stopReasonLockTTL       = 10 * time.Second
	stopReasonAttempts      = 3
	stopReasonAttemptsPause = 2 * time.Second
)

func Create(c *gin.Context) {
	// start context with deadline before any other action
	// Note: We don't defer cancel() because generic tasks continue provisioning in background
	// after returning the taskId to the client. The context will timeout naturally.
	startupTime, cancel := context.WithTimeout(context.Background(), config.Conf.ServiceStartupTimeout)
	_ = cancel // Explicitly acknowledge cancel may not be called on all paths (generic tasks need context to continue)

	remote := c.ClientIP()
	l := log.WithField("remote", remote)
	user, password, ok := c.Request.BasicAuth()
	if !ok {
		cancel()
		// Hotfix: Selenium java client don't send request with credentials without this sleep.
		// Remove with full migration to Selenium 4.0
		time.Sleep(500 * time.Millisecond)
		c.Error(utils.AuthErr(fmt.Errorf("Username and password are required."))).SetType(gin.ErrorTypePublic)
		return
	}
	l = l.WithField("user", user)

	if loginlimiter.Blocked(c.Request.Context(), remote, user) {
		cancel()
		securityLog(c, EventLoginRateLimited).WithField("user", user).Warn("Too many failed login attempts on session creation")
		c.Error(utils.TooManyRequestsErr(fmt.Errorf("Too many failed login attempts. Try again later."))).SetType(gin.ErrorTypePublic)
		return
	}

	apiErr := db.CheckAuth(user, password)
	if apiErr != nil {
		cancel()
		if apiErr.Status >= http.StatusInternalServerError {
			c.Error(utils.UnknownErr(apiErr)).SetType(gin.ErrorTypePublic)
			return
		}
		securityLog(c, EventLoginFailed).WithError(apiErr).WithFields(log.Fields{
			"user":       user,
			referenceKey: utils.Reference(requestReference(c)),
		}).Warn("User authentication failed")
		loginlimiter.RecordFailure(c.Request.Context(), remote, user)
		c.Error(utils.AuthErr(fmt.Errorf("%s", loginFailureMessage(apiErr)))).SetType(gin.ErrorTypePublic)
		return
	}

	workspace, err := db.GetWorkspace(user)
	if err != nil {
		cancel()
		l.Warn("Workspace not found")
		c.Error(utils.AuthErr(err)).SetType(gin.ErrorTypePublic)
		return
	}

	// not adding workspace to logs because as for now user and workspace have the same value
	// if !config.Conf.SingleTenant {
	// l = l.WithField("workspace", workspace)
	// }

	reqCaps, configurationCaps, err := capabilities.ParseRequestCapabilities(c.Request.Body)
	if err != nil {
		cancel()
		c.Error(utils.InvalidArgErr(fmt.Errorf("Invalid capabilities"), err.Error())).SetType(gin.ErrorTypePublic)
		return
	}

	launchUUID := configurationCaps.LaunchUUID.ToPrimitive()
	c.Set(launchUUIDKey, launchUUID)
	l = utils.WithLaunchUUID(l, launchUUID)

	requestedCpu, requestedMemory := configurationCaps.Cpu.ToPrimitive(), configurationCaps.Memory.ToPrimitive()
	env, routerUUID, err := environment.BuildEnvForTaskDefinitionOverride(workspace, configurationCaps)
	if err != nil {
		cancel()
		var clientErr *utils.ClientError
		if errors.As(err, &clientErr) {
			l.WithField(referenceKey, utils.Reference(requestReference(c))).WithError(err).Error("Execution environment could not be prepared")
			c.Error(utils.CreationErr(fmt.Errorf("%s", clientErr.Message))).SetType(gin.ErrorTypePublic)
			return
		}
		c.Error(utils.CreationErr(fmt.Errorf("Failed to prepare the environment"), err.Error())).SetType(gin.ErrorTypePublic)
		return
	}
	l = l.WithField("family", env.TaskDefinitionFamily).WithField(config.RouterUUID, routerUUID)

	l.WithFields(log.Fields{
		"image":            configurationCaps.Image.ToPrimitive(),
		"cpu":              configurationCaps.Cpu.ToPrimitive(),
		"memory":           configurationCaps.Memory.ToPrimitive(),
		"maxTimeout":       configurationCaps.MaxTimeout.ToPrimitive(),
		"platform":         env.Type.String(),
		"browser":          configurationCaps.BrowserName.ToPrimitive(),
		"version":          configurationCaps.BrowserVersion.ToPrimitive(),
		"capacityProvider": env.CapacityProvider,
	}).Info("Execution requested")
	if configurationCaps.Cpu.ToPrimitive() < requestedCpu || configurationCaps.Memory.ToPrimitive() < requestedMemory {
		l.WithFields(log.Fields{
			"requestedCpu":    requestedCpu,
			"requestedMemory": requestedMemory,
			"cpu":             configurationCaps.Cpu.ToPrimitive(),
			"memory":          configurationCaps.Memory.ToPrimitive(),
		}).Warn("Requested resources were reduced to fit the server")
	}

	// IMPORTANT: Non-standard HTTP chunked response to prevent client timeout during long provisioning.
	// This approach is NOT officially supported by Selenium/WebDriver spec but works with standard clients.
	//
	// How it works:
	// 1. Send HTTP 200 + headers immediately
	// 2. Send whitespace every 30s to keep connection alive (JSON parsers ignore leading whitespace)
	// 3. Send actual JSON response when session is ready
	//
	// Trade-off: Errors return HTTP 200 with error in JSON body (instead of proper 4xx/5xx status codes).
	// This is acceptable as WebDriver clients primarily check JSON body for errors, not HTTP status.
	//
	// If this causes issues with non-standard clients, revert to synchronous response and accept
	// the 5-minute timeout limitation from NAT gateways and client HTTP timeouts.
	c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	c.Writer.Header().Set("X-Content-Type-Options", "nosniff")
	c.Writer.WriteHeader(http.StatusOK)
	c.Writer.(http.Flusher).Flush()

	// Channel to receive result from service starter
	type serviceResult struct {
		resp map[string]interface{}
		err  *utils.SeleniumError
	}
	resultCh := make(chan serviceResult, 1)

	startupCtx := c.Copy()
	// Run service startup in goroutine
	go func() {
		resp, seErr := starter.GetServiceStarter(
			env,
			workspace,
			routerUUID,
			reqCaps,
			startupCtx,
			l,
		).StartService(startupTime)
		resultCh <- serviceResult{resp: resp, err: seErr}
	}()

	// Send periodic whitespace to keep connection alive (every 30 seconds)
	// JSON parsers ignore leading whitespace, so this doesn't affect response parsing
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case res := <-resultCh:
			if res.err != nil {
				// WebDriver errors are returned in JSON body, not HTTP status code
				errorResp := gin.H{
					"value": gin.H{
						"error":   "session not created",
						"message": utils.WithReference(res.err.Message(configurationCaps.EnableDebug.ToPrimitive()), routerUUID),
					},
				}
				json.NewEncoder(c.Writer).Encode(errorResp)
			} else {
				json.NewEncoder(c.Writer).Encode(res.resp)
			}
			return
		case <-ticker.C:
			// Send whitespace to keep connection alive - JSON parsers will ignore it
			_, err := c.Writer.Write([]byte(" "))
			if err != nil {
				l.WithError(err).Warn("Client disconnected during startup, canceling the session")
				cancel() // Cancel the startup context to stop provisioning
				return
			}
			c.Writer.(http.Flusher).Flush()
			l.Trace("Sent startup keep-alive to the client")
		}
	}
}

func Proxy(c *gin.Context) {
	mapperEntity := c.MustGet(config.RouterUUID).(*mapper.Mapper)
	// c.Request.URL.Path contains router UUID which should be replaced by selenium/selenoid sess.SessionID
	c.Request.URL.Path = rerouteProxy(c.Request.URL.Path, mapperEntity.SessionID)

	url, ok := mapperEntity.Network.GetUrl("driver")
	if !ok {
		mapperEntity.LogEntry().Error("Session has no driver endpoint")
		c.Error(utils.UnknownErr(fmt.Errorf("Session has no browser."))).SetType(gin.ErrorTypePublic)
		return
	}

	(&httputil.ReverseProxy{
		Director: func(r *http.Request) {
			// fix for file upload using selenium 4
			seUploadPath, uploadPath := "/se/file", "/file"
			if strings.HasSuffix(r.URL.Path, seUploadPath) {
				r.URL.Path = strings.TrimSuffix(r.URL.Path, seUploadPath) + uploadPath
			}

			r.URL.Host, r.URL.Path = url.Host, path.Clean(url.Path+r.URL.Path)
			r.URL.Scheme = "http"
		},
		ErrorHandler: proxyErrorHandler(c, browserService, http.StatusInternalServerError, "Browser is not responding. It may have crashed or run out of memory."),
		ModifyResponse: func(response *http.Response) error {
			contentType := response.Header.Get("Content-Type")
			if contentType != "application/json; charset=utf-8" && contentType != "" {
				response.Header.Set("Content-Type", "application/json; charset=utf-8")
			}
			return nil
		},
	}).ServeHTTP(c.Writer, c.Request)
}

// replace inside c.Request.URL.Path Router UUID by actual selenium/selenoid sessionID for valid routing
func rerouteProxy(path string, sessionId string) string {
	splittedPath := strings.Split(path, "/")
	// path /.../routerUUID/..../...
	if len(splittedPath) < 3 {
		log.WithField("path", path).Debug("Request path has no session ID")
		return path
	}

	splittedPath[2] = sessionId
	return strings.Join(splittedPath, "/")
}

func ProxyMitm(c *gin.Context) {
	mapperEntity := c.MustGet(config.RouterUUID).(*mapper.Mapper)
	url, ok := mapperEntity.Network.GetUrl("proxyHandlerPort")
	if !ok {
		mapperEntity.LogEntry().Error("Session has no proxyHandlerPort endpoint")
		c.Error(utils.UnknownErr(fmt.Errorf("Network proxy is not enabled for this session. Set the mitm capability to true."))).SetType(gin.ErrorTypePublic)
		return
	}

	(&httputil.ReverseProxy{
		Director: func(r *http.Request) {
			r.URL.Scheme = "http"
			r.URL.Host = url.Host
			r.Host = url.Host
			r.URL.Path = getRemainingPath(r.URL.Path)
		},
		ErrorHandler: proxyErrorHandler(c, "proxy", http.StatusBadGateway, "Network proxy (mitm) is not responding."),
	}).ServeHTTP(c.Writer, c.Request)
}

func CloseSession(c *gin.Context) {
	mapperEntity := c.MustGet(config.RouterUUID).(*mapper.Mapper)

	l := mapperEntity.LogEntry()

	selenium.CloseSession(mapperEntity)

	err := service.StopTask(context.Background(), *mapperEntity, mapper.TaskFinished)
	if err != nil {
		l.WithError(err).Error("Failed to stop the session")
	} else {
		l = l.WithField("reason", "client_request")
		if mapperEntity.ReadyAt != nil {
			l = l.WithField("duration", time.Since(*mapperEntity.ReadyAt))
		} else if mapperEntity.HealthAt != nil {
			l = l.WithField("duration", time.Since(*mapperEntity.HealthAt))
		}
		l.Info("Session closed")
	}
	c.JSON(http.StatusOK, gin.H{"value": nil})
}

func AbortTask(c *gin.Context) {
	mapperEntity := c.MustGet(config.RouterUUID).(*mapper.Mapper)

	l := mapperEntity.LogEntry()
	if !config.Conf.SingleTenant {
		l = l.WithField("workspace", mapperEntity.Workspace)
	}

	mapperEntity.StopReason = mapper.TaskAborted
	if mapperEntity.TaskId == "" {
		err := mapper.WritedByWorker(mapperEntity, nil, nil, 0)
		if err != nil {
			l.WithError(err).Error("Failed to save the task cancellation in Redis")
		}
	} else {
		err := service.StopTask(context.Background(), *mapperEntity, mapperEntity.StopReason)
		if err != nil {
			l.WithError(err).Warn("Failed to stop the canceled task")
		}
	}

	l.Info("Task cancellation requested")
	c.JSON(http.StatusNoContent, gin.H{})
}

func executorEndMessage(m mapper.Mapper) string {
	if isStopReasonSaved(m) {
		return m.StopMessage()
	}
	if m.TaskId == "" {
		return zebrunner.ExecutorFinishedMessage
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	message := zebrunner.ExecutorFinishedMessage
	for {
		describeCtx, cancelDescribe := context.WithTimeout(ctx, 5*time.Second)
		result, err := service.DescribeTask(describeCtx, m.TaskId)
		cancelDescribe()
		if err != nil || len(result.Tasks) == 0 {
			return message
		}
		task := &result.Tasks[0]
		message = stoppingMessage(m, task)
		reason, _ := mapper.ParseStopReason(aws.ToString(task.StoppedReason))
		if utils.IsCloneResultKnown(task) && reason != mapper.TaskStartupFailure {
			return message
		}

		select {
		case <-ctx.Done():
			return message
		case <-time.After(2 * time.Second):
		}

		if saved, err := mapper.Find(m.RouterUUID); err == nil && isStopReasonSaved(*saved) {
			return saved.StopMessage()
		}
	}
}

func isStopReasonSaved(m mapper.Mapper) bool {
	return m.Status == mapper.Stopped && (m.StopReason != mapper.TaskFinished || m.StopDetails != "")
}

func stoppingMessage(m mapper.Mapper, task *ecsTypes.Task) string {
	if task.StopCode == ecsTypes.TaskStopCodeUserInitiated {
		if reason, ok := mapper.ParseStopReason(aws.ToString(task.StoppedReason)); ok {
			m.StopReason = reason
			return m.StopMessage()
		}
		if aws.ToString(task.StoppedReason) == string(mapper.TaskFinished) {
			finished := *task
			finished.StopCode = ecsTypes.TaskStopCodeEssentialContainerExited
			task = &finished
		}
	}
	if failure := utils.FindExecutionFailure(task); failure != nil {
		return failure.Message
	}
	return zebrunner.ExecutorFinishedMessage
}

func MarkAsFinished(c *gin.Context) {
	mapperEntity := c.MustGet(config.RouterUUID).(*mapper.Mapper)

	l := mapperEntity.LogEntry()
	if !config.Conf.SingleTenant {
		l = l.WithField("workspace", mapperEntity.Workspace)
	}

	current := *mapperEntity
	m, err := mapper.Find(mapperEntity.RouterUUID)
	if err == nil {
		current = *m
		if m.Status != mapper.Stopped {
			m.Status = mapper.Stopped
			m.StopReason = mapper.TaskFinished
			err = mapper.Write(m, -1)
			if err != nil {
				l.WithError(err).Error("Failed to save the finished task in Redis")
			}
		}
	}

	go func() {
		if current.TaskId == "" {
			taskId, err := mapper.FindStartingTask(current.RouterUUID)
			if err != nil {
				l.WithError(err).Warn("Failed to find the starting task in Redis")
			}
			current.TaskId = taskId
		}
		message := executorEndMessage(current)
		l.WithFields(log.Fields{config.TaskIdKey: current.TaskId, "message": message}).Debug("Test executor reported the end of its run")
		if message != zebrunner.ExecutorFinishedMessage {
			saveStopDetails(mapperEntity, message)
		}
		zebrunner.AbortLaunch(mapperEntity.RouterUUID, mapperEntity.Workspace, mapperEntity.Capabilities.LaunchUUID.ToPrimitive(), utils.WithReference(message, mapperEntity.RouterUUID))
	}()

	c.JSON(http.StatusNoContent, gin.H{})
}

func saveStopDetails(m *mapper.Mapper, details string) {
	err := mapper.UpdateSession(m.RouterUUID, func(entity *mapper.Mapper) error {
		if entity.StopDetails == "" {
			entity.StopDetails = details
		}
		return nil
	})
	if err != nil && !mapper.IsNotFound(err) {
		m.LogEntry().WithError(err).Warn("Failed to save the stop reason in Redis")
	}
}

func Vnc(c *gin.Context) {
	mapperEntity := c.MustGet(config.RouterUUID).(*mapper.Mapper)
	l := mapperEntity.LogEntry()
	l.Debug("VNC connection requested")

	vncUrl, ok := mapperEntity.Network.GetUrl("vnc")
	if !ok {
		err := fmt.Errorf("VNC is not available for this session.")
		l.Warn("Session has no VNC endpoint")

		c.JSON(http.StatusInternalServerError, gin.H{"error": utils.WithReference(err.Error(), mapperEntity.RouterUUID)})
		return
	}

	c.Request.Header.Add("Access-Control-Allow-Origin", "*")
	c.Request.Header.Add("X-Real-IP", c.Request.RemoteAddr)

	websocket.Handler(
		func(wsconn *websocket.Conn) {
			defer wsconn.Close()

			l.Debug("Opening the VNC connection")
			var d net.Dialer
			conn, err := d.DialContext(wsconn.Request().Context(), "tcp", vncUrl.Host)
			if err != nil {
				l.WithError(err).Error("Failed to connect to VNC")
				return
			}
			defer conn.Close()
			wsconn.PayloadType = websocket.BinaryFrame
			go func() {
				defer wsconn.Close()
				_, e := io.Copy(wsconn, conn)
				if e != nil {
					l.WithError(e).Debug("VNC connection interrupted")
				}
				l.Debug("VNC server disconnected")
			}()
			_, err = io.Copy(conn, wsconn)
			if err != nil {
				l.WithError(err).Debug("VNC connection interrupted")
			}
			l.Debug("VNC client disconnected")
		},
	).ServeHTTP(c.Writer, c.Request)
}

func Logs(c *gin.Context) {
	workspace, apiErr := artifactWorkspace(c)
	if apiErr != nil {
		c.Error(apiErr).SetType(gin.ErrorTypePublic)
		return
	}

	routerUUID := c.Param("session")
	if !isValidResourceID(c, routerUUID) {
		c.Error(utils.NotFoundApiErr("Session log not found or not ready yet.")).SetType(gin.ErrorTypePublic)
		return
	}

	logFile := strings.Join([]string{workspace, "artifacts", "test-sessions", routerUUID, "session.log"}, "/")
	presignedUrl, err := service.GeneratePreSignedURL(c.Request.Context(), logFile)
	if err != nil {
		if !errors.Is(err, service.ErrArtifactNotFound) {
			log.WithError(err).WithFields(log.Fields{
				"workspace":       workspace,
				"remote":          c.ClientIP(),
				config.RouterUUID: routerUUID,
			}).Error("Failed to create a download link for the session log")
		}

		c.Error(artifactURLErr(err, "Session log not found or not ready yet.")).SetType(gin.ErrorTypePublic)
		return
	}

	c.Redirect(http.StatusFound, presignedUrl)
}

func Video(c *gin.Context) {
	workspace, apiErr := artifactWorkspace(c)
	if apiErr != nil {
		c.Error(apiErr).SetType(gin.ErrorTypePublic)
		return
	}

	routerUUID := c.Param("session")
	if !isValidResourceID(c, routerUUID) {
		c.Error(utils.NotFoundApiErr("Session video not found or not ready yet.")).SetType(gin.ErrorTypePublic)
		return
	}

	videoFile := strings.Join([]string{workspace, "artifacts", "test-sessions", routerUUID, "video.mp4"}, "/")
	presignedUrl, err := service.GeneratePreSignedURL(c.Request.Context(), videoFile)
	if err != nil {
		if !errors.Is(err, service.ErrArtifactNotFound) {
			log.WithError(err).WithFields(log.Fields{
				"workspace":       workspace,
				"remote":          c.ClientIP(),
				config.RouterUUID: routerUUID,
			}).Error("Failed to create a download link for the session video")
		}

		c.Error(artifactURLErr(err, "Session video not found or not ready yet.")).SetType(gin.ErrorTypePublic)
		return
	}

	c.Redirect(http.StatusFound, presignedUrl)
}

func TaskLog(c *gin.Context) {
	workspace, apiErr := artifactWorkspace(c)
	if apiErr != nil {
		c.Error(apiErr).SetType(gin.ErrorTypePublic)
		return
	}

	routerUUID := c.Param("task")
	if !isValidResourceID(c, routerUUID) {
		c.Error(utils.NotFoundApiErr("Task log not found or not ready yet.")).SetType(gin.ErrorTypePublic)
		return
	}

	logFile := strings.Join([]string{workspace, "artifacts", "launches", routerUUID, "console.log"}, "/")
	presignedUrl, err := service.GeneratePreSignedURL(c.Request.Context(), logFile)
	if err != nil {
		if !errors.Is(err, service.ErrArtifactNotFound) {
			log.WithError(err).WithFields(log.Fields{
				"workspace":       workspace,
				"remote":          c.ClientIP(),
				config.RouterUUID: routerUUID,
			}).Error("Failed to create a download link for the task log")
		}

		c.Error(artifactURLErr(err, "Task log not found or not ready yet.")).SetType(gin.ErrorTypePublic)
		return
	}

	c.Redirect(http.StatusFound, presignedUrl)
}

func TaskDescribe(c *gin.Context) {
	isAdmin := c.GetBool(AdminAuthKey)
	workspace := c.GetString(AuthWorkspaceKey)
	if !isAdmin && workspace == "" {
		c.Error(utils.AuthApiErr("Username and password are required.")).SetType(gin.ErrorTypePublic)
		return
	}

	routerUUID := c.Param("task")
	if !isValidResourceID(c, routerUUID) {
		c.Error(utils.NotFoundApiErr("Task not found or expired.")).SetType(gin.ErrorTypePublic)
		return
	}

	// Think about better impl
	var apiErr *utils.APIError
	mapperEntity, err := mapper.Find(routerUUID)
	denied := err == nil && mapperEntity != nil && !isAdmin && mapperEntity.Workspace != workspace
	if mapperEntity != nil && !denied {
		c.Set(config.RouterUUID, mapperEntity)
	}
	if err != nil && !mapper.IsNotFound(err) {
		apiErr = utils.InternalApiErr("ESG session storage is not available.", err)
	} else if err != nil || mapperEntity == nil {
		apiErr = utils.NotFoundApiErr("Task not found or expired.")
	} else if denied {
		securityLog(c, EventWorkspaceMismatch).WithField(config.RouterUUID, routerUUID).Warn("Task status requested from another workspace")
		apiErr = utils.NotFoundApiErr("Task not found or expired.")
	} else if mapperEntity.Status == mapper.Queued {
		apiErr = utils.NotFoundApiErr("Task is still starting.")
	} else if mapperEntity.Status == mapper.Stopped {
		apiErr = utils.NotFoundApiErr(mapperEntity.StopMessage())
	}

	if apiErr != nil {
		c.Error(apiErr).SetType(gin.ErrorTypePublic)
		return
	}

	result, err := service.DescribeTask(c.Request.Context(), mapperEntity.TaskId)

	if err != nil {
		mapperEntity.LogEntry().WithField("workspace", workspace).WithError(err).Error("Failed to retrieve ECS task status")
		c.Error(utils.InternalApiErr("Failed to get the task status from AWS.", err)).
			SetType(gin.ErrorTypePublic)
		return
	}

	if len(result.Tasks) == 0 {
		c.Error(utils.NotFoundApiErr("Task no longer exists in the cluster.")).SetType(gin.ErrorTypePublic)
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": result.Tasks[0].LastStatus})
}

func artifactWorkspace(c *gin.Context) (string, *utils.APIError) {
	if c.GetBool(AdminAuthKey) {
		workspace := c.Query("workspace")
		if workspace == "" || strings.Contains(workspace, "/") {
			return "", &utils.APIError{Status: http.StatusBadRequest, Message: "Query parameter workspace is missing or invalid."}
		}
		return workspace, nil
	}

	workspace := c.GetString(AuthWorkspaceKey)
	if workspace == "" {
		return "", utils.AuthApiErr("Username and password are required.")
	}
	return workspace, nil
}

func artifactURLErr(err error, notFoundMessage string) *utils.APIError {
	if errors.Is(err, service.ErrArtifactNotFound) {
		return utils.NotFoundApiErr(notFoundMessage)
	}
	return utils.InternalApiErr("Failed to get the file from S3.", err)
}

func isValidResourceID(c *gin.Context, value string) bool {
	if isValidUUID(value) {
		return true
	}

	securityLog(c, EventInvalidID).WithField("id", value).Warn("Invalid resource ID requested")
	return false
}

func isValidUUID(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && parsed.String() == value
}

func Downloads(c *gin.Context) {
	mapperEntity := c.MustGet(config.RouterUUID).(*mapper.Mapper)
	url, ok := mapperEntity.Network.GetUrl("fileserver")
	if !ok {
		mapperEntity.LogEntry().Error("Session has no fileserver endpoint")
		c.Error(utils.UnknownErr(fmt.Errorf("File downloads are not available for this session."))).SetType(gin.ErrorTypePublic)
		return
	}

	director := func(req *http.Request) {
		req.URL.Scheme = "http"
		req.URL.Host = url.Host
		req.Host = url.Host
		req.URL.Path = getRemainingPath(req.URL.Path)
	}
	proxy := &httputil.ReverseProxy{Director: director, ErrorHandler: proxyErrorHandler(c, "file server", http.StatusBadGateway, "File download service is not responding.")}

	proxy.ServeHTTP(c.Writer, c.Request)
}

func Clipboard(c *gin.Context) {
	mapperEntity := c.MustGet(config.RouterUUID).(*mapper.Mapper)
	url, ok := mapperEntity.Network.GetUrl("clipboard")
	if !ok {
		mapperEntity.LogEntry().Error("Session has no clipboard endpoint")
		c.Error(utils.UnknownErr(fmt.Errorf("Clipboard is not available for this session."))).SetType(gin.ErrorTypePublic)
		return
	}

	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = "http"
			req.URL.Host = url.Host
			req.Host = url.Host
		},
		ErrorHandler: proxyErrorHandler(c, "clipboard", http.StatusBadGateway, "Clipboard service is not responding."),
	}
	proxy.ServeHTTP(c.Writer, c.Request)
}

func Devtools(c *gin.Context) {
	mapperEntity := c.MustGet(config.RouterUUID).(*mapper.Mapper)
	url, ok := mapperEntity.Network.GetUrl("devtools")
	if !ok {
		mapperEntity.LogEntry().Error("Session has no devtools endpoint")
		c.Error(utils.UnknownErr(fmt.Errorf("DevTools are not available for this session."))).SetType(gin.ErrorTypePublic)
		return
	}

	director := func(req *http.Request) {
		req.URL.Scheme = "http"
		req.URL.Host = url.Host
		req.Host = url.Host
		req.URL.Path = getRemainingPath(req.URL.Path)
	}
	proxy := &httputil.ReverseProxy{Director: director, ErrorHandler: proxyErrorHandler(c, "devtools", http.StatusBadGateway, "DevTools is not responding.")}
	proxy.ServeHTTP(c.Writer, c.Request)
}

func getRemainingPath(path string) string {
	pathFragments := strings.Split(path, "/")
	//Path= /devtools/:session/...
	if len(pathFragments) < 4 {
		return "/"
	}

	return "/" + strings.Join(pathFragments[3:], "/")
}

func proxyErrorHandler(c *gin.Context, service string, status int, message string) func(http.ResponseWriter, *http.Request, error) {
	return func(w http.ResponseWriter, r *http.Request, err error) {
		user, remote := util.RequestInfo(r)
		l := c.MustGet(config.RouterUUID).(*mapper.Mapper).LogEntry().WithError(err).WithFields(log.Fields{
			"user":    user,
			"remote":  remote,
			"service": service,
		})
		if r.Context().Err() != nil {
			l.Info("Client disconnected")
		} else {
			l.Error("Session service did not respond")
			if service == browserService {
				if reason := browserStopReason(r.Context(), c.MustGet(config.RouterUUID).(*mapper.Mapper)); reason != "" {
					message = reason
				}
			}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		driverError := gin.H{
			"value": gin.H{
				"error":   "unknown error",
				"message": utils.WithReference(message, requestReference(c)),
			},
		}
		_ = json.NewEncoder(w).Encode(driverError)
	}
}

func browserStopReason(ctx context.Context, m *mapper.Mapper) string {
	if m.StopDetails != "" {
		return m.StopDetails
	}
	locked, err := utilsmap.AcquireExpiringLock(ctx, stopReasonLockPrefix+m.RouterUUID, uuid.NewString(), stopReasonLockTTL)
	if err != nil || !locked {
		return ""
	}

	for i := 1; i <= stopReasonAttempts; i++ {
		describeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		result, err := service.DescribeTask(describeCtx, m.TaskId)
		cancel()
		if err != nil || len(result.Tasks) == 0 {
			return ""
		}
		if message, known := browserStopMessage(*m, &result.Tasks[0]); known {
			if message != "" {
				saveStopDetails(m, message)
			}
			return message
		}
		if i < stopReasonAttempts {
			select {
			case <-ctx.Done():
				return ""
			case <-time.After(stopReasonAttemptsPause):
			}
		}
	}
	return ""
}

func browserStopMessage(m mapper.Mapper, task *ecsTypes.Task) (message string, known bool) {
	if aws.ToString(task.StoppedReason) == string(mapper.TaskFinished) {
		return "", true
	}
	if reason, ok := mapper.ParseStopReason(aws.ToString(task.StoppedReason)); ok {
		m.StopReason = reason
		return m.StopMessage(), true
	}
	if aws.ToString(task.DesiredStatus) != "STOPPED" && aws.ToString(task.LastStatus) != "STOPPED" {
		return "", false
	}
	failure := utils.DescribeTaskFailure(task)
	return failure.Message, failure.ClientCause
}
