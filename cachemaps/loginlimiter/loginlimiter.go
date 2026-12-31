package loginlimiter

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/config"
)

const (
	keyPrefix    = "auth-fail:"
	window       = time.Minute
	failureLimit = 500
)

var incrementScript = redis.NewScript(`
local count = redis.call("incr", KEYS[1])
if count == 1 then
  redis.call("pexpire", KEYS[1], ARGV[1])
end
return count
`)

func Blocked(ctx context.Context, ip, user string) bool {
	count, err := config.RedisCluster.Get(ctx, failureKey(ip, user)).Int64()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			log.WithError(err).Warn("Failed to read failed login counter")
		}
		return false
	}
	return count >= failureLimit
}

func RecordFailure(ctx context.Context, ip, user string) {
	err := incrementScript.Run(ctx, config.RedisCluster, []string{failureKey(ip, user)}, window.Milliseconds()).Err()
	if err != nil {
		log.WithError(err).Warn("Failed to increment failed login counter")
	}
}

func failureKey(ip, user string) string {
	if ip != "" && strings.TrimSpace(config.Conf.TrustedProxies) != "" {
		return keyPrefix + "ip:" + ip
	}
	return keyPrefix + "user:" + user
}
