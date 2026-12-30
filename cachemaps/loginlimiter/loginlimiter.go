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
	keyPrefix = "auth-fail:"
	window    = time.Minute
	ipLimit   = 500
	userLimit = 500
)

var incrementScript = redis.NewScript(`
local count = redis.call("incr", KEYS[1])
if count == 1 then
  redis.call("pexpire", KEYS[1], ARGV[1])
end
return count
`)

type counter struct {
	key   string
	limit int64
}

func Blocked(ctx context.Context, ip, user string) bool {
	for _, c := range counters(ip, user) {
		count, err := config.RedisCluster.Get(ctx, c.key).Int64()
		if err != nil {
			if !errors.Is(err, redis.Nil) {
				log.WithError(err).Warn("Failed to read failed login counter")
			}
			continue
		}
		if count >= c.limit {
			return true
		}
	}
	return false
}

func RecordFailure(ctx context.Context, ip, user string) {
	for _, c := range counters(ip, user) {
		err := incrementScript.Run(ctx, config.RedisCluster, []string{c.key}, window.Milliseconds()).Err()
		if err != nil {
			log.WithError(err).Warn("Failed to increment failed login counter")
		}
	}
}

func counters(ip, user string) []counter {
	result := make([]counter, 0, 2)
	if user != "" {
		result = append(result, counter{keyPrefix + "user:" + user, userLimit})
	}
	if ip != "" && strings.TrimSpace(config.Conf.TrustedProxies) != "" {
		result = append(result, counter{keyPrefix + "ip:" + ip, ipLimit})
	}
	return result
}
