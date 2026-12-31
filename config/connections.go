package config

import (
	"context"
	"crypto/tls"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	redis "github.com/redis/go-redis/v9"
	log "github.com/sirupsen/logrus"
)

var (
	RedisCluster *redis.ClusterClient
	DbConnection *sqlx.DB
)

func InitRedisClusterConnection() error {
	options := &redis.ClusterOptions{
		Addrs:       strings.Split(Conf.RedisConnectionString, ";"),
		PoolTimeout: 10 * time.Second,
	}

	if Conf.RedisRemote {
		options.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}

	RedisCluster = redis.NewClusterClient(options)

	clusterInitDuration := time.Minute
	clusterInitStartTime := time.Now()
	waitReported := false
	for {
		_, err := RedisCluster.Ping(context.Background()).Result()
		if err == nil {
			break
		}

		if time.Since(clusterInitStartTime) > clusterInitDuration {
			log.WithError(err).Error("Redis is not reachable, check ELASTIC_CACHE and network access")
			return err
		}

		if !waitReported {
			log.WithError(err).Warn("Redis is not reachable, retrying for 1 minute")
			waitReported = true
		} else {
			log.WithError(err).Debug("Redis is not reachable, retrying")
		}
		RedisCluster.ReloadState(context.Background())
		time.Sleep(time.Second)
	}

	waitReported = false
	for {
		res, err := RedisCluster.ClusterInfo(context.Background()).Result()
		if err == nil && strings.Contains(res, "cluster_state:ok") {
			err = pingRedisMasters()
		} else if err == nil {
			err = fmt.Errorf("cluster state is not ok")
		}
		if err == nil {
			time.Sleep(5 * time.Second)
			log.Info("Connected to Redis")
			break
		}

		if time.Since(clusterInitStartTime) > clusterInitDuration {
			log.WithError(err).Error("Redis cluster is not ready")
			return err
		}

		if !waitReported {
			log.WithError(err).Warn("Redis cluster is not ready, retrying")
			waitReported = true
		} else {
			log.WithError(err).Debug("Redis cluster is not ready, retrying")
		}
		RedisCluster.ReloadState(context.Background())
		time.Sleep(time.Second)
	}

	return nil
}

func pingRedisMasters() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	return RedisCluster.ForEachMaster(ctx, func(ctx context.Context, master *redis.Client) error {
		return master.Ping(ctx).Err()
	})
}

func InitDBConnection(connectionString string) error {
	var err error
	DbConnection, err = sqlx.Open("pgx", connectionString)
	if err != nil {
		return err
	}

	err = DbConnection.Ping()
	if err != nil {
		DbConnection.Close()
		return err
	}
	return nil
}

/*
* Close all Redis and Database connections.
 */
func CloseConnections() {
	if RedisCluster != nil {
		RedisCluster.Close()
	}
	if DbConnection != nil {
		log.Info("Closing database connection.")
		DbConnection.Close()
	}
}
