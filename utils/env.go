package utils

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

func ResolvePlaywrightWSEndpoint(hubURL string, e3sURL string) string {
	if parsed, err := url.Parse(hubURL); err == nil && parsed.Host != "" {
		if strings.EqualFold(parsed.Scheme, "https") {
			parsed.Scheme = "wss"
		} else {
			parsed.Scheme = "ws"
		}
		parsed.Path = "/ws/playwright"
		parsed.RawPath = ""
		parsed.RawQuery = ""
		parsed.ForceQuery = false
		parsed.Fragment = ""
		parsed.RawFragment = ""
		return parsed.String()
	}

	e3sURL = strings.ToLower(e3sURL)
	wsScheme := "ws"
	if strings.HasPrefix(e3sURL, "https") {
		wsScheme = "wss"
	}
	wsHost := strings.TrimPrefix(strings.TrimPrefix(e3sURL, "https://"), "http://")
	return fmt.Sprintf("%s://%s/ws/playwright", wsScheme, wsHost)
}

func ExtractCapabilityAsString(envVars map[string]string, capability string) (string, error) {
	capabilitiesJSON := envVars["ZEBRUNNER_CAPABILITIES"]
	if strings.TrimSpace(capabilitiesJSON) == "" {
		return "", nil
	}

	var capabilities map[string]json.RawMessage
	if err := json.Unmarshal([]byte(capabilitiesJSON), &capabilities); err != nil {
		return "", fmt.Errorf("ZEBRUNNER_CAPABILITIES is not a valid JSON object: %w", err)
	}

	value := capabilities[capability]
	if string(value) == "null" {
		return "", nil
	}

	var text string
	if err := json.Unmarshal(value, &text); err == nil {
		return text, nil
	}
	return string(value), nil
}
