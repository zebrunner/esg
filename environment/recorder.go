package environment

import (
	"net/url"
	"strings"

	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/config"
)

const reportingHostVariable = "REPORTING_SERVER_HOSTNAME"

var recorderVariables = []string{
	reportingHostVariable,
	"ZEBRUNNER_LAUNCH_UUID",
	"ZEBRUNNER_ATTEMPT_UUID",
	"LOG_LEVEL",
	"ENABLE_REALTIME_LOGS",
	"ENABLE_VIDEO",
	"VIDEO_SIZE",
	"FRAME_RATE",
	"CODEC",
	"PRESET",
	"HIDE_CURSOR",
}

func addRecorderVariables(recorder *Container, variables map[string]string, workspace, routerUUID string) {
	for _, name := range recorderVariables {
		if value, ok := variables[name]; ok {
			recorder.Env[name] = value
		}
	}

	address := variables[reportingHostVariable]
	if address != "" && !isZebrunnerAddress(address, workspace) {
		log.WithField(config.RouterUUID, routerUUID).WithField("workspace", workspace).
			Warn("Reporting server hostname differs from the configured Zebrunner host")
	}
}

func isZebrunnerAddress(address, workspace string) bool {
	actual, err := url.Parse(address)
	if err != nil {
		return false
	}

	expected, err := url.Parse(config.Conf.ZebrunnerHost)
	if err != nil || expected.Host == "" {
		return false
	}

	expectedHost := expected.Host
	if !config.Conf.SingleTenant {
		expectedHost = workspace + "." + expectedHost
	}

	return actual.Scheme == expected.Scheme && strings.EqualFold(actual.Host, expectedHost)
}
