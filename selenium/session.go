package selenium

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"strings"

	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/cachemaps/mapper"
	"github.com/zebrunner/esg/capabilities"
	"github.com/zebrunner/esg/config"
	"github.com/zebrunner/esg/environment/network"
	"github.com/zebrunner/esg/utils"
)

var (
	httpClient = &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
)

type startSessRequest struct {
	EssentialErrCh    chan error
	NonEssentialErrCh chan error
	ResponseCh        chan map[string]interface{}
}

func startSession(ctx context.Context, net *network.NetworkConfiguration, driverCaps *capabilities.RequestCaps, sessReq startSessRequest, l *log.Entry) {
	reqUrl, ok := net.GetUrl("driver")
	if !ok {
		utils.SendToChanIfNotBlocked(sessReq.NonEssentialErrCh, fmt.Errorf("failed to get driver network"))
		return
	}

	reqUrl.Path = path.Join(reqUrl.Path, "/session")

	body, err := driverCaps.ToRequestBody()
	if err != nil {
		utils.SendToChanIfNotBlocked(sessReq.EssentialErrCh, err)
		return
	}

	req, err := http.NewRequest(http.MethodPost, reqUrl.String(), body)
	if err != nil {
		utils.SendToChanIfNotBlocked(sessReq.EssentialErrCh, err)
		return
	}

	req.Method = http.MethodPost
	req.Host = driverHost(net)
	req = req.WithContext(ctx)

	resp, err := httpClient.Do(req)
	if err != nil {
		utils.SendToChanIfNotBlocked(sessReq.EssentialErrCh, err)
		return
	}
	defer resp.Body.Close()

	var reply map[string]interface{}
	err = json.NewDecoder(resp.Body).Decode(&reply)
	if err != nil {
		utils.SendToChanIfNotBlocked(sessReq.EssentialErrCh, error(&utils.ClientError{
			Message: "The browser returned an invalid answer to the session request.",
			Cause:   fmt.Errorf("invalid WebDriver response (HTTP %d): %w", resp.StatusCode, err),
		}))
		return
	}

	if resp.StatusCode != http.StatusOK {
		l.WithField("response", reply).Debug("WebDriver rejected the session request")
		err := sessionRejectedErr(resp.StatusCode, reply)
		if resp.StatusCode == http.StatusBadRequest {
			utils.SendToChanIfNotBlocked(sessReq.EssentialErrCh, err)
		} else {
			utils.SendToChanIfNotBlocked(sessReq.NonEssentialErrCh, err)
		}
		return
	}

	go func() {
		err := StartRecording(net)
		if err != nil {
			l.WithError(err).Error("Failed to start recording")
		}
	}()

	utils.SendToChanIfNotBlocked(sessReq.ResponseCh, reply)
}

func sessionRejectedErr(statusCode int, reply map[string]interface{}) error {
	value, _ := reply["value"].(map[string]interface{})
	code, _ := value["error"].(string)
	message, _ := value["message"].(string)

	lines := make([]string, 0)
	for _, line := range strings.Split(message, "\n") {
		line = strings.TrimSpace(line)
		if isDriverMetadata(line) {
			break
		}
		if line != "" {
			lines = append(lines, strings.TrimSuffix(line, "."))
		}
	}
	answer := strings.Join(lines, ". ")
	if !strings.Contains(answer, code) {
		answer = code + ": " + answer
	}
	answer = strings.TrimSuffix(utils.CleanDetails(answer), ":")

	if answer == "" {
		return &utils.ClientError{
			Message:     "The browser rejected the session request without a reason.",
			Details:     fmt.Sprintf("The browser rejected the session request without a reason (HTTP %d).", statusCode),
			ClientCause: true,
		}
	}
	return &utils.ClientError{
		Message:     fmt.Sprintf("The browser rejected the session request: %s.", answer),
		Details:     fmt.Sprintf("The browser rejected the session request (HTTP %d): %s.", statusCode, answer),
		ClientCause: true,
	}
}

func isDriverMetadata(line string) bool {
	for _, prefix := range []string{"Stacktrace", "#", "Build info", "System info", "Driver info", "Host info", "Capabilities", "Command:"} {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func WaitForSessionStart(ctx context.Context, net *network.NetworkConfiguration, driverCaps *capabilities.RequestCaps, l *log.Entry) *startSessRequest {
	sessReq := startSessRequest{
		EssentialErrCh:    make(chan error),
		NonEssentialErrCh: make(chan error),
		ResponseCh:        make(chan map[string]interface{}),
	}

	go startSession(ctx, net, driverCaps, sessReq, l)

	return &sessReq
}

func CloseSession(mapperEntity *mapper.Mapper) {
	l := mapperEntity.LogEntry()
	if !config.Conf.SingleTenant {
		l = l.WithField("workspace", mapperEntity.Workspace)
	}

	conf := &config.Conf

	go func() {
		err := finishRecording(&mapperEntity.Network)
		if err != nil {
			l.WithError(err).Error("Failed to finish recording")
			// Try to stop recording as fallback if the error is "failed to get url of recorder finish"
			if err.Error() == "failed to get url of recorder finish" {
				stopErr := stopRecording(&mapperEntity.Network)
				if stopErr != nil {
					l.WithError(stopErr).Error("Failed to stop recording as fallback")
				}
			}
		}
	}()

	sessionUrl, ok := mapperEntity.Network.GetUrl("driver")
	if ok {
		sessionUrl.Path = sessionUrl.Path + fmt.Sprintf("session/%s", mapperEntity.SessionID)
		timeoutCtx, cancel := context.WithTimeout(context.Background(), conf.SessionDeleteTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(timeoutCtx, http.MethodDelete, sessionUrl.String(), nil)
		if err != nil {
			l.WithError(err).Error("Failed to create the browser close request")
			return
		}
		req.Host = driverHost(&mapperEntity.Network)

		l.Debug("Closing the browser session")
		resp, err := httpClient.Do(req)
		if err != nil {
			l.WithError(err).Error("Failed to close the browser session")
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			l.WithField("status", resp.StatusCode).Error("Browser rejected the close request")
			return
		}
	} else {
		l.Error("Session has no browser endpoint")
	}

	l.Debug("Browser session closed")
}

// driverHost returns the Host header value for driver requests.
// Geckodriver requires host:port format; presence of "gecko_driver" endpoint signals this.
func driverHost(net *network.NetworkConfiguration) string {
	if ep, ok := net.Endpoints["gecko_driver"]; ok {
		return fmt.Sprintf("localhost:%d", ep.ContainerPort)
	}
	return "localhost"
}
