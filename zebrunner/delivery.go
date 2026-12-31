package zebrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/cachemaps/mapper"
	"github.com/zebrunner/esg/config"
	"github.com/zebrunner/esg/utils"
)

const (
	deliveriesKey       = "zebrunner-deliveries"
	deliveryWindow      = time.Hour
	deliveryRetryPause  = 30 * time.Second
	deliveryHandover    = 90 * time.Second
	deliveryInterval    = 5 * time.Second
	parallelDeliveries  = 10
	directSendAttempts  = 3
	directSendPause     = time.Second
	zebrunnerApiTimeout = 15 * time.Second
)

type deliveryKind string

const (
	launchClose   deliveryKind = "launch-close"
	resourceUsage deliveryKind = "resource-usage"
)

var httpClient = &http.Client{Timeout: zebrunnerApiTimeout}

type delivery struct {
	Kind       deliveryKind
	RouterUUID string
	Workspace  string
	LaunchUUID string
	Comment    string `json:",omitempty"`
	Body       json.RawMessage
	Attempts   int
	CreatedAt  time.Time
	NotBefore  time.Time
}

func (d *delivery) id() string {
	return string(d.Kind) + ":" + d.RouterUUID
}

func (d *delivery) logEntry() *log.Entry {
	l := utils.WithLaunchUUID(log.WithField(config.RouterUUID, d.RouterUUID), d.LaunchUUID)
	if !config.Conf.SingleTenant {
		l = l.WithField("workspace", d.Workspace)
	}
	if d.Comment != "" && !strings.HasPrefix(d.Comment, strings.TrimSuffix(ExecutorFinishedMessage, ".")) {
		l = l.WithField("comment", d.Comment)
	}
	return l.WithField("report", d.Kind)
}

func (d *delivery) save() error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return config.RedisCluster.HSet(context.Background(), deliveriesKey, d.id(), data).Err()
}

func (d *delivery) remove() {
	if err := config.RedisCluster.HDel(context.Background(), deliveriesKey, d.id()).Err(); err != nil {
		d.logEntry().WithError(err).Warn("Failed to remove a sent Zebrunner report from Redis, it may be sent again")
	}
}

func (d *delivery) send() bool {
	l := d.logEntry()
	if d.Kind == launchClose && d.isLaunchRestarted(l) {
		return true
	}

	address, err := requestURL(d.Kind, d.Workspace, d.LaunchUUID)
	if err != nil {
		l.WithError(err).Error("Zebrunner URL is invalid")
		return true
	}
	req, err := http.NewRequest(http.MethodPost, address, bytes.NewReader(d.Body))
	if err != nil {
		l.WithError(err).Error("Failed to create the Zebrunner request")
		return true
	}
	req.SetBasicAuth(config.Conf.ZebrunnerIntegrationUser, config.Conf.ZebrunnerIntegrationPassword)
	req.Header.Add("Content-Type", "application/json")

	d.Attempts++
	l = l.WithField("attempt", d.Attempts)
	resp, err := httpClient.Do(req)
	if err != nil {
		if d.canRepeatAfter(err) {
			d.logRetry(l.WithError(err), "Zebrunner did not answer, retrying")
			return false
		}
		l.WithError(err).Error("Failed to send resource usage to Zebrunner")
		return true
	}
	defer resp.Body.Close()

	l = l.WithField("status", resp.StatusCode)
	switch {
	case d.isAccepted(resp.StatusCode):
		if d.Kind == launchClose {
			l.Info("Launch close request sent to Zebrunner")
		} else {
			l.Info("Resource usage sent to Zebrunner")
		}
		return true
	case d.canRepeatOn(resp.StatusCode):
		d.logRetry(l.WithField("response", responseText(resp)), "Zebrunner is not available, retrying")
		return false
	}
	l.WithField("response", responseText(resp)).Error("Zebrunner rejected the request")
	return true
}

func (d *delivery) logRetry(l *log.Entry, message string) {
	if d.Attempts == 1 {
		l.Warn(message)
	} else {
		l.Debug(message)
	}
}

func (d *delivery) isLaunchRestarted(l *log.Entry) bool {
	owner, err := mapper.FindLaunchOwner(d.Workspace, d.LaunchUUID)
	if err != nil {
		l.WithError(err).Warn("Failed to find the launch owner in Redis")
		return false
	}
	if owner == "" || owner == d.RouterUUID {
		return false
	}
	l.WithField("launchOwner", owner).Info("Launch was started again, skipping the abort of its previous run")
	return true
}

func (d *delivery) isAccepted(status int) bool {
	if d.Kind == launchClose {
		return status == http.StatusNoContent || status == http.StatusAccepted || status == http.StatusOK
	}
	return status == http.StatusNoContent
}

func (d *delivery) canRepeatAfter(err error) bool {
	if d.Kind == launchClose {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

func (d *delivery) canRepeatOn(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable:
		return true
	}
	return d.Kind == launchClose && (status == http.StatusRequestTimeout || status >= http.StatusInternalServerError)
}

func (d *delivery) sendNow() {
	d.NotBefore = time.Now().Add(deliveryHandover)
	saveErr := d.save()
	if saveErr != nil {
		d.logEntry().WithError(saveErr).Error("Failed to save the Zebrunner report in Redis, sending it without a backup")
	}
	d.sendDirectly(saveErr == nil)
}

func (d *delivery) queue() {
	d.NotBefore = time.Now()
	if err := d.save(); err != nil {
		d.logEntry().WithError(err).Error("Failed to save the Zebrunner report in Redis, sending it without a backup")
		go d.sendDirectly(false)
	}
}

func (d *delivery) sendDirectly(saved bool) {
	for i := 1; i <= directSendAttempts; i++ {
		if d.send() {
			if saved {
				d.remove()
			}
			return
		}
		if i < directSendAttempts {
			time.Sleep(time.Duration(i) * directSendPause)
		}
	}
	if !saved {
		d.logEntry().Error("Zebrunner did not receive the report")
	}
}

func findDeliveries() ([]*delivery, error) {
	records, err := config.RedisCluster.HGetAll(context.Background(), deliveriesKey).Result()
	if err != nil {
		return nil, err
	}

	deliveries := make([]*delivery, 0)
	for id, data := range records {
		d := &delivery{}
		if err := json.Unmarshal([]byte(data), d); err != nil {
			log.WithError(err).WithField("report", id).Error("Zebrunner report in Redis is invalid, removing it")
			config.RedisCluster.HDel(context.Background(), deliveriesKey, id)
			continue
		}
		if time.Now().After(d.NotBefore) {
			deliveries = append(deliveries, d)
		}
	}
	sort.Slice(deliveries, func(i, j int) bool {
		if deliveries[i].Kind != deliveries[j].Kind {
			return deliveries[i].Kind == launchClose
		}
		return deliveries[i].CreatedAt.Before(deliveries[j].CreatedAt)
	})
	return deliveries, nil
}

func (d *delivery) process() {
	if d.send() {
		d.remove()
		return
	}
	if time.Since(d.CreatedAt) > deliveryWindow {
		d.logEntry().WithField("attempts", d.Attempts).Error("Zebrunner did not receive the report, giving up")
		d.remove()
		return
	}
	d.NotBefore = time.Now().Add(deliveryRetryPause)
	if err := d.save(); err != nil {
		d.logEntry().WithError(err).Warn("Failed to schedule the next attempt of the Zebrunner report")
	}
}

func SendDeliveries(ctx context.Context, wg *sync.WaitGroup) {
	defer wg.Done()

	redisFailed := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(deliveryInterval):
		}

		deliveries, err := findDeliveries()
		if err != nil {
			if !redisFailed {
				log.WithError(err).Error("Failed to read Zebrunner reports from Redis")
			}
			redisFailed = true
			continue
		}
		redisFailed = false

		var batch sync.WaitGroup
		slots := make(chan struct{}, parallelDeliveries)
		for _, d := range deliveries {
			if ctx.Err() != nil {
				break
			}
			slots <- struct{}{}
			batch.Add(1)
			go func() {
				defer batch.Done()
				defer func() { <-slots }()
				d.process()
			}()
		}
		batch.Wait()
	}
}
