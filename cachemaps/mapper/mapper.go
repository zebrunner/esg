package mapper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/redis/go-redis/v9"
	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/cachemaps"
	"github.com/zebrunner/esg/capabilities"
	"github.com/zebrunner/esg/config"
	envtype "github.com/zebrunner/esg/environment/envType"
	"github.com/zebrunner/esg/environment/network"
	"github.com/zebrunner/esg/utils"
)

type Status int

const (
	Queued Status = iota
	// Delete after https://github.com/zebrunner/entrypoint/issues/85 is resolved
	Cypress
	Active
	Stopped
)

const (
	startingTaskPrefix = "starting-task:"
	startingTaskTTL    = time.Hour
	launchOwnerPrefix  = "launch-owner:"
)

type StoppedReason string

const (
	TaskStartupFailure StoppedReason = "task startup failure"
	TaskUnhealthy      StoppedReason = "task aborted due to unhealthy status"
	TaskMaxTimeout     StoppedReason = "task aborted due to the max timeout"
	TaskLost           StoppedReason = "task aborted as it wasn't found in cache"
	TaskAborted        StoppedReason = "task aborted"
	TaskFinished       StoppedReason = "task finished"
	TaskCrashed        StoppedReason = "task stopped unexpectedly"
	SessionIdleTimeout StoppedReason = "session stopped due IDLE timeout"
)

type Mapper struct {
	RouterUUID   string
	Capabilities *capabilities.Capabilities
	Network      network.NetworkConfiguration
	IdleTimeout  float64
	Status       Status
	UsageTracked bool
	HealthAt     *time.Time
	AccessedAt   *time.Time
	TaskId       string        `json:",omitempty"`
	SessionID    string        `json:",omitempty"`
	StopReason   StoppedReason `json:",omitempty"`
	StopDetails  string        `json:",omitempty"`
	Workspace    string        `json:",omitempty"`

	ReadyAt              *time.Time    `json:",omitempty"`
	StartupDuration      time.Duration `json:",omitempty"`
	StartupAttempts      int           `json:",omitempty"`
	RegistrationAttempts int           `json:",omitempty"`

	// Children lists the session ids issued by browser refreshes, in the order they were handed out.
	Children []string `json:",omitempty"`
	// RootUUID marks this record as a pointer to the session that owns the task, and is set on it alone.
	RootUUID string `json:",omitempty"`
	// RequestedUUID is the id the caller looked up and is never persisted, so it cannot shadow RouterUUID.
	RequestedUUID string `json:"-"`
}

// CurrentUUID reports the id the caller addressed, which is a child session id after a browser refresh.
func (m Mapper) CurrentUUID() string {
	if m.RequestedUUID != "" {
		return m.RequestedUUID
	}

	return m.RouterUUID
}

func (m *Mapper) LogEntry() *log.Entry {
	fields := log.Fields{config.RouterUUID: m.RouterUUID}
	if current := m.CurrentUUID(); current != m.RouterUUID {
		fields[config.ChildUUIDKey] = current
	}
	if m.TaskId != "" {
		fields[config.TaskIdKey] = m.TaskId
	}
	if m.SessionID != "" {
		fields[config.SessionIdKey] = m.SessionID
	}
	l := log.WithFields(fields)
	if m.Capabilities != nil {
		l = utils.WithLaunchUUID(l, m.Capabilities.LaunchUUID.ToPrimitive())
	}
	return l
}

func (m *Mapper) LogExecutionSummary(task *ecsTypes.Task) {
	fields := log.Fields{
		"stopReason":           m.StopReason,
		"startupDuration":      m.StartupDuration,
		"startupAttempts":      m.StartupAttempts,
		"registrationAttempts": m.RegistrationAttempts,
	}
	if m.Capabilities != nil {
		if platform := m.Capabilities.PlatformName.ToPrimitive(); platform != "" {
			fields["platform"] = platform
		}
		if browser := m.Capabilities.BrowserName.ToPrimitive(); browser != "" {
			fields["browser"] = browser
		}
		if version := m.Capabilities.BrowserVersion.ToPrimitive(); version != "" {
			fields["version"] = version
		}
		if version := m.Capabilities.PlaywrightVersion.ToPrimitive(); version != "" {
			fields["playwrightVersion"] = version
		}
	}
	if m.StopDetails != "" {
		fields["stopDetails"] = m.StopDetails
	}
	l := m.LogEntry().WithFields(fields)
	if task != nil {
		l = l.WithFields(utils.TaskStopFields(task))
		if m.ReadyAt != nil && task.StoppingAt != nil && !task.StoppingAt.Before(*m.ReadyAt) {
			l = l.WithField("executionDuration", task.StoppingAt.Sub(*m.ReadyAt))
		}
	}
	l.Info("Execution summary")
}

func ParseStopReason(reason string) (StoppedReason, bool) {
	switch stopReason := StoppedReason(reason); stopReason {
	case TaskStartupFailure, TaskUnhealthy, TaskMaxTimeout, TaskLost, TaskAborted, SessionIdleTimeout:
		return stopReason, true
	}
	return "", false
}

func (m Mapper) StopMessage() string {
	if m.StopDetails != "" {
		return m.StopDetails
	}
	switch m.StopReason {
	case SessionIdleTimeout:
		return fmt.Sprintf("The session was closed because it received no commands for %s (idleTimeout). Increase idleTimeout if the test needs longer pauses.", utils.FormatDuration(time.Duration(m.IdleTimeout)*time.Second))
	case TaskMaxTimeout:
		if m.Capabilities != nil {
			return fmt.Sprintf("ESG stopped the run because it reached the time limit of %s (maxTimeout). Increase maxTimeout if the run needs more time.", utils.FormatDuration(time.Duration(m.Capabilities.MaxTimeout)*time.Second))
		}
		return "ESG stopped the run because it reached the time limit (maxTimeout)."
	case TaskUnhealthy:
		if m.Capabilities == nil || !strings.EqualFold(m.Capabilities.PlatformName.ToPrimitive(), envtype.GENERIC.String()) {
			return "ESG stopped the session because the browser stopped responding. It may have frozen or run out of memory."
		}
		return "ESG stopped the run because the test executor stopped responding."
	case TaskStartupFailure:
		return "The session or test executor could not start."
	case TaskLost:
		return "The run stopped because ESG lost its session data. The test did not cause this."
	case TaskCrashed:
		return "The run stopped unexpectedly."
	case TaskAborted:
		return "The run was canceled."
	case TaskFinished:
		return "The session has already finished."
	default:
		return "The session has already stopped."
	}
}

func (m Mapper) IsIdle() bool {
	if m.Status != Active {
		return false
	}

	idleTime := time.Since(*m.AccessedAt).Seconds()
	return idleTime > m.IdleTimeout
}

func CreateEntity(workspace string, routerUUID string, caps *capabilities.Capabilities, netConf *network.NetworkConfiguration, expiration time.Duration) (*Mapper, error) {
	creationTime := time.Now()
	m := &Mapper{
		RouterUUID:   routerUUID,
		Capabilities: caps,
		Network:      *netConf,
		IdleTimeout:  float64(caps.IdleTimeout),
		Status:       Queued,
		UsageTracked: false,
		HealthAt:     &creationTime,
		AccessedAt:   &creationTime,
		Workspace:    workspace,
	}

	err := WritedByWorker(m, nil, nil, expiration)

	return m, err
}

func Write(mapper *Mapper, expiration time.Duration) error {
	if mapper.RouterUUID == "" {
		return fmt.Errorf("uuid can't be empty")
	}

	data, err := json.Marshal(mapper)
	if err != nil {
		return err
	}

	err = config.RedisCluster.Set(context.Background(), mapper.RouterUUID, data, expiration).Err()
	if err != nil {
		return err
	}

	return nil
}

// UpdateSession applies a change to the newest session record and retries concurrent changes.
// The update function can run more than once, so it must be idempotent.
func UpdateSession(routerUUID string, update func(*Mapper) error) error {
	const maxAttempts = 5

	ctx := context.Background()
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err := config.RedisCluster.Watch(ctx, func(tx *redis.Tx) error {
			data, err := tx.Get(ctx, routerUUID).Bytes()
			if err != nil {
				return err
			}

			var entity Mapper
			if err := json.Unmarshal(data, &entity); err != nil {
				return err
			}
			if err := update(&entity); err != nil {
				return err
			}

			data, err = json.Marshal(&entity)
			if err != nil {
				return err
			}

			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.Set(ctx, routerUUID, data, redis.KeepTTL)
				return nil
			})
			return err
		}, routerUUID)
		if errors.Is(err, redis.TxFailedErr) {
			continue
		}

		return err
	}

	return fmt.Errorf("failed to update session after %d concurrent changes", maxAttempts)
}

// UpdateAccessedAt updates only a current session record and preserves concurrent state changes.
// The returned value is false when the session is already stopped.
func UpdateAccessedAt(routerUUID string, accessedAt time.Time) (bool, error) {
	errSessionStopped := errors.New("session is stopped")
	err := UpdateSession(routerUUID, func(entity *Mapper) error {
		if entity.Status == Stopped {
			return errSessionStopped
		}
		entity.AccessedAt = &accessedAt
		return nil
	})
	if errors.Is(err, errSessionStopped) {
		return false, nil
	}

	return err == nil, err
}

func WriteStartingTask(routerUUID, taskId string) error {
	return config.RedisCluster.Set(context.Background(), startingTaskPrefix+routerUUID, taskId, startingTaskTTL).Err()
}

func FindStartingTask(routerUUID string) (string, error) {
	taskId, err := config.RedisCluster.Get(context.Background(), startingTaskPrefix+routerUUID).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return taskId, err
}

func WriteLaunchOwner(workspace, launchUUID, routerUUID string) error {
	return config.RedisCluster.Set(context.Background(), launchOwnerPrefix+workspace+":"+launchUUID, routerUUID, config.Conf.MaxTimeout+time.Hour).Err()
}

func FindLaunchOwner(workspace, launchUUID string) (string, error) {
	routerUUID, err := config.RedisCluster.Get(context.Background(), launchOwnerPrefix+workspace+":"+launchUUID).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return routerUUID, err
}

// Find returns the session that owns uuid, following a child session id to the record holding the task.
func Find(uuid string) (*Mapper, error) {
	entity, err := findExact(uuid)
	if err != nil {
		return nil, err
	}

	if entity.RootUUID != "" {
		entity, err = findExact(entity.RootUUID)
		if err != nil {
			return nil, err
		}
	}

	entity.RequestedUUID = uuid

	return entity, nil
}

// WriteChild records a new session id that resolves to the session owning the task.
func WriteChild(childUUID string, rootUUID string, expiration time.Duration) error {
	if childUUID == "" || rootUUID == "" {
		return fmt.Errorf("uuid can't be empty")
	}

	// Stored as a bare pointer so the record cannot be mistaken for a half-populated session.
	data, err := json.Marshal(struct {
		RouterUUID string
		RootUUID   string
	}{RouterUUID: childUUID, RootUUID: rootUUID})
	if err != nil {
		return err
	}

	return config.RedisCluster.Set(context.Background(), childUUID, data, expiration).Err()
}

// ExpireChildren puts child session ids on the same countdown as the session they resolve to.
func ExpireChildren(children []string, expiration time.Duration) error {
	if len(children) == 0 {
		return nil
	}

	pipe := config.RedisCluster.Pipeline()
	for _, child := range children {
		pipe.Expire(context.Background(), child, expiration)
	}

	_, err := pipe.Exec(context.Background())

	return err
}

func findExact(uuid string) (*Mapper, error) {
	data, err := config.RedisCluster.Get(context.Background(), uuid).Result()
	if err != nil {
		if !IsNotFound(err) {
			log.WithField(config.RouterUUID, uuid).WithError(err).Error("Failed to read the session from Redis")
		}
		return nil, err
	}

	var entity Mapper
	err = json.Unmarshal([]byte(data), &entity)
	if err != nil {
		log.WithField(config.RouterUUID, uuid).WithError(err).Error("Session record in Redis is invalid")
		return nil, err
	}

	return &entity, nil
}

func IsNotFound(err error) bool {
	return errors.Is(err, redis.Nil)
}

func WriteShapedEntities(mappers map[string]Mapper, expiration time.Duration) error {
	return cachemaps.WriteWithExpire(config.RedisCluster.Pipeline(), cachemaps.TASK, mappers, expiration)
}

func FindAll(uuids []string) ([]Mapper, error) {
	return cachemaps.FindAll[Mapper](config.RedisCluster.Pipeline(), uuids)
}
