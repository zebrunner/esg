package loginlimiter

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/config"
)

const (
	keyPrefix    = "auth-fail:user:"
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

func Blocked(ctx context.Context, user string) bool {
	count, err := config.RedisCluster.Get(ctx, keyPrefix+user).Int64()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			log.WithError(err).Warn("Failed to read failed login counter")
		}
		return false
	}
	return count >= failureLimit
}

func RecordFailure(ctx context.Context, user string) {
	err := incrementScript.Run(ctx, config.RedisCluster, []string{keyPrefix + user}, window.Milliseconds()).Err()
	if err != nil {
		log.WithError(err).Warn("Failed to increment failed login counter")
	}
}
