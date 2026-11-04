package utils

import (
	"errors"
	"net"
	"net/http"
	"time"

	log "github.com/sirupsen/logrus"
)

type RetryingTransport struct {
	Base    http.RoundTripper
	Retries int
	Delay   time.Duration
}

func (t *RetryingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var resp *http.Response
	var err error
	for i := 0; i <= t.Retries; i++ {
		resp, err = t.Base.RoundTrip(req)
		if err == nil {
			return resp, nil
		}
		var opErr *net.OpError
		if errors.As(err, &opErr) && opErr.Op == "dial" {
			log.WithError(err).Warnf("Retrying proxy request (attempt %d/%d)", i+1, t.Retries)
			time.Sleep(t.Delay)
			continue
		}
		break
	}
	return resp, err
}
