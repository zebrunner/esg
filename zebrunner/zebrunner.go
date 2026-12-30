package zebrunner

import (
	"bytes"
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
	RETRY_COUNT        = 3

	ExecutorFinishedMessage = "The test executor finished, but the launch was still open in Zebrunner, so ESG closed it. Check the executor log for details."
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

	requestUrl, err := url.ParseRequestURI(conf.ZebrunnerHost)
	if err != nil {
		l.WithError(err).Error("Zebrunner URL is invalid")
		return
	}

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
		// add workspace/tenant to the url
		requestUrl.Host = cachedTask.Workspace + "." + requestUrl.Host
		l = l.WithField("workspace", cachedTask.Workspace)
	}
	requestUrl.Path = USAGE_API_PATH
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
	req, err := http.NewRequest(http.MethodPost, requestUrl.String(), bytes.NewBuffer(body))
	if err != nil {
		l.WithError(err).Error("Failed to create the resource usage request")
		return
	}
	req.SetBasicAuth(conf.ZebrunnerIntegrationUser, conf.ZebrunnerIntegrationPassword)
	req.Header.Add("Content-Type", "application/json")

	resp, err := utils.RetryOnSendFailure(http.DefaultClient, RETRY_COUNT, time.Millisecond*250)(req)
	if err != nil {
		l.WithError(err).Error("Failed to send resource usage to Zebrunner")
		return
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		l.WithFields(log.Fields{"status": resp.StatusCode, "response": responseText(resp)}).Error("Zebrunner rejected the resource usage report")
		return
	} else {
		l.WithField("durationSeconds", netTime).Info("Zebrunner recorded resource usage")
	}
}

func AbortLaunch(routerUUID, workspace, launchUUID, reason string) {
	conf := &config.Conf

	if conf.ZebrunnerHost == "" {
		// #527: don't write error message if zebrunner url is empty in the configuration
		return
	}

	l := utils.WithLaunchUUID(log.WithFields(log.Fields{config.RouterUUID: routerUUID, "comment": reason}), launchUUID)

	owner, err := mapper.FindLaunchOwner(workspace, launchUUID)
	if err != nil {
		l.WithError(err).Warn("Failed to find the launch owner in Redis")
	} else if owner != "" && owner != routerUUID {
		l.WithField("launchOwner", owner).Info("Launch was started again, skipping the abort of its previous run")
		return
	}

	abortPath := ""
	if config.Conf.OldAbortApi {
		abortPath = fmt.Sprintf("%s%s?ciRunId=%s", conf.ZebrunnerHost, OLD_ABORT_API_PATH, launchUUID)
	} else {
		abortPath = fmt.Sprintf("%s%s:%s:abort", conf.ZebrunnerHost, ABORT_API_PATH, launchUUID)
	}

	requestUrl, err := url.ParseRequestURI(abortPath)
	if err != nil {
		l.WithError(err).Error("Zebrunner URL is invalid")
		return
	}

	if !conf.SingleTenant {
		l = l.WithField("workspace", workspace)
		requestUrl.Host = workspace + "." + requestUrl.Host
	}

	requestBody := map[string]interface{}{
		"comment": reason,
	}

	body, err := json.Marshal(requestBody)
	if err != nil {
		l.WithError(err).Error("Failed to marshal abort data")
		return
	}
	req, err := http.NewRequest(http.MethodPost, requestUrl.String(), bytes.NewBuffer(body))
	if err != nil {
		l.WithError(err).Error("Failed to create the launch abort request")
		return
	}
	req.SetBasicAuth(conf.ZebrunnerIntegrationUser, conf.ZebrunnerIntegrationPassword)
	req.Header.Add("Content-Type", "application/json")

	resp, err := utils.RetryOnSendFailure(http.DefaultClient, RETRY_COUNT, time.Millisecond*250)(req)
	if err != nil {
		l.WithError(err).Error("Failed to send the launch abort to Zebrunner")
		return
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		l.WithFields(log.Fields{"status": resp.StatusCode, "response": responseText(resp)}).Error("Zebrunner rejected the launch abort")
	} else {
		l.Info("Zebrunner accepted the launch abort")
	}
}
