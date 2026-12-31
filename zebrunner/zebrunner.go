package zebrunner

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"

	log "github.com/sirupsen/logrus"

	"github.com/zebrunner/esg/cachemaps/mapper"
	"github.com/zebrunner/esg/config"
	"github.com/zebrunner/esg/utils"
)

const (
	USAGE_API_PATH = "/api/credits/v1/engine-usages"
	ABORT_API_PATH = "/api/reporting/v1/launches/uuid"
	// TODO: delete as only all on-prem tenants will be upgraded
	OLD_ABORT_API_PATH = "/api/reporting/api/project-test-runs/abort"

	ExecutorFinishedMessage = "Test executor finished, but the launch was still in progress. Check the executor log."
)

func responseText(resp *http.Response) string {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2000))
	if err != nil {
		return ""
	}
	return utils.Truncate(strings.TrimSpace(string(body)), 500)
}

func TrackResourcesUsage(cachedTask *mapper.Mapper, task *ecsTypes.Task) {
	//log.Info("Task:", task)
	conf := &config.Conf
	if conf.ZebrunnerHost == "" {
		// #527: don't write error message if zebrunner url is empty in the configuration
		return
	}

	l := cachedTask.LogEntry()

	if task.StartedAt == nil || task.StoppingAt == nil || cachedTask.HealthAt == nil {
		// don't calculate timing for terminated tasks by AWS due to the missted StartedAt!
		//      StopCode: \"TerminationNotice\"
		//      StoppedReason: \"Host EC2 (instance i-03dba81187d65ce7e) terminated.\"
		if task.StartedAt == nil {
			l = l.WithField("StartedAt", task.StartedAt) // nil
		} else {
			l = l.WithField("StartedAt", *task.StartedAt) //time
		}

		if task.StoppingAt == nil {
			l = l.WithField("StoppingAt", task.StoppingAt) // nil
		} else {
			l = l.WithField("StoppingAt", *task.StoppingAt) //time
		}

		if cachedTask.HealthAt == nil {
			l = l.WithField("HealthAt", cachedTask.HealthAt) // nil
		} else {
			l = l.WithField("HealthAt", *cachedTask.HealthAt) //time
		}

		l.Warn("Cannot report resource usage without session timing data")
		return
	}

	startedAt := *task.StartedAt //local var needed to calculate difference via Sub(..)
	stoppingAt := *task.StoppingAt

	duration := stoppingAt.Sub(startedAt)
	healthAt := *cachedTask.HealthAt

	provisioningTime := healthAt.Sub(startedAt) //diff between healthAt and startedAt provide task preparation time
	if provisioningTime < 0 {
		provisioningTime = 0 // case when generic task executed faster, than task's healthcheck and entity cache rewrite
	}

	l = l.WithField("provisioningSeconds", provisioningTime.Seconds())
	netTime := int64(math.Ceil(duration.Seconds() - provisioningTime.Seconds()))
	// if task completed before it was marked as healthy (case for generic tasks)
	if netTime <= 0 {
		// generic healthcheck Timeout: 10 second
		// means that task could be executed in (0,10] interval (seconds)
		netTime = 10
	}
	l.WithFields(log.Fields{
		"startedAt":  startedAt,
		"stoppingAt": stoppingAt,
		"healthAt":   healthAt,
		"netSeconds": netTime,
	}).Debug("Calculated resource usage")
	platformName := strings.ToLower(cachedTask.Capabilities.PlatformName.ToPrimitive())
	if platformName == "" || platformName == "generic" || platformName == "any" {
		platformName = "linux"
	}

	cpuUsage := cachedTask.Capabilities.Cpu.ToPrimitive()
	memUsage := cachedTask.Capabilities.Memory.ToPrimitive()
	if cachedTask.Capabilities.Mitm {
		// #579: track mitm container cpu and memory usage
		cpuUsage += cachedTask.Capabilities.MitmCpu.ToPrimitive()
		memUsage += cachedTask.Capabilities.MitmMemory.ToPrimitive()
	}

	if !conf.SingleTenant {
		l = l.WithField("workspace", cachedTask.Workspace)
	}
	requestBody := map[string]interface{}{
		"cpu":       strconv.FormatInt(cpuUsage, 10) + " millicores",
		"memory":    strconv.FormatInt(memUsage, 10) + " MiB",
		"instant":   time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		"seconds":   netTime, // register only net time without provisioning time
		"platform":  platformName,
		"taskId":    cachedTask.RouterUUID,
		"sessionId": cachedTask.SessionID,
	}

	body, err := json.Marshal(requestBody)
	if err != nil {
		l.WithError(err).Error("Failed to marshal request data")
		return
	}
	(&delivery{
		Kind:       resourceUsage,
		RouterUUID: cachedTask.RouterUUID,
		Workspace:  cachedTask.Workspace,
		LaunchUUID: cachedTask.Capabilities.LaunchUUID.ToPrimitive(),
		Body:       body,
		CreatedAt:  time.Now(),
	}).queue()
}

func AbortLaunch(routerUUID, workspace, launchUUID, reason string) {
	if d := newLaunchClose(routerUUID, workspace, launchUUID, reason); d != nil {
		d.sendNow()
	}
}

func QueueAbortLaunch(routerUUID, workspace, launchUUID, reason string) {
	if d := newLaunchClose(routerUUID, workspace, launchUUID, reason); d != nil {
		d.queue()
	}
}

func requestURL(kind deliveryKind, workspace, launchUUID string) (string, error) {
	address := config.Conf.ZebrunnerHost
	if kind == launchClose {
		if config.Conf.OldAbortApi {
			address += OLD_ABORT_API_PATH + "?ciRunId=" + url.QueryEscape(launchUUID)
		} else {
			address += fmt.Sprintf("%s:%s:abort", ABORT_API_PATH, url.PathEscape(launchUUID))
		}
	}

	requestUrl, err := url.ParseRequestURI(address)
	if err != nil {
		return "", err
	}
	if kind == resourceUsage {
		requestUrl.Path = USAGE_API_PATH
	}
	if !config.Conf.SingleTenant {
		requestUrl.Host = workspace + "." + requestUrl.Host
	}
	return requestUrl.String(), nil
}

func newLaunchClose(routerUUID, workspace, launchUUID, reason string) *delivery {
	conf := &config.Conf

	if conf.ZebrunnerHost == "" || launchUUID == "" {
		// #527: don't write error message if zebrunner url is empty in the configuration
		return nil
	}

	requestBody := map[string]interface{}{
		"comment": reason,
	}

	body, err := json.Marshal(requestBody)
	if err != nil {
		log.WithField(config.RouterUUID, routerUUID).WithError(err).Error("Failed to marshal abort data")
		return nil
	}

	return &delivery{
		Kind:       launchClose,
		RouterUUID: routerUUID,
		Workspace:  workspace,
		LaunchUUID: launchUUID,
		Comment:    reason,
		Body:       body,
		CreatedAt:  time.Now(),
	}
}
