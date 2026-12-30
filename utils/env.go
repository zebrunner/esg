package utils

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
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

func describeCapabilitiesError(capsJSON string, parseErr error) error {
	var values map[string]interface{}
	if err := json.Unmarshal([]byte(capsJSON), &values); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return fmt.Errorf("ZEBRUNNER_CAPABILITIES must be a JSON object, but it is a JSON %s", typeErr.Value)
		}
		return fmt.Errorf("ZEBRUNNER_CAPABILITIES is not valid JSON: %w", err)
	}

	names := make([]string, 0)
	for name, value := range values {
		if _, ok := value.(string); !ok && value != nil {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("ZEBRUNNER_CAPABILITIES cannot be read: %w", parseErr)
	}
	sort.Strings(names)
	return fmt.Errorf("ZEBRUNNER_CAPABILITIES has values that are not text: %s. Put them in quotes", strings.Join(names, ", "))
}

func ExtractCapabilityAsString(envVars map[string]string, capability string) (string, error) {
	zebrunnerCapsJSON, ok := envVars["ZEBRUNNER_CAPABILITIES"]
	if !ok {
		return "", nil
	}

	if strings.TrimSpace(zebrunnerCapsJSON) == "" {
		return "", fmt.Errorf("ZEBRUNNER_CAPABILITIES is empty")
	}

	var capsMap map[string]string
	if err := json.Unmarshal([]byte(zebrunnerCapsJSON), &capsMap); err != nil {
		return "", describeCapabilitiesError(zebrunnerCapsJSON, err)
	}

	value := capsMap[capability]
	if value == "" {
		return "", nil
	}

	return value, nil
}
