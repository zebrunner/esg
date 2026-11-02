package resourcesToAllocate

import (
	"context"
	"encoding/json"
	"time"

	"github.com/zebrunner/esg/cachemaps"
	"github.com/zebrunner/esg/config"
)

const (
	PlacementQueued = "queued"
	PlacementPlaced = "placed"
	PlacementFailed = "failed"

	placementStatusTTL = 15 * time.Minute
)

type PlacementStatus struct {
	RouterUUID       string
	State            string
	TaskArn          string
	SubnetId         string
	AvailabilityZone string
	Error            string
	LastError        string
}

func placementStatusKey(routerUUID string) string {
	return "placement-status_" + routerUUID
}

func WritePlacementStatus(status *PlacementStatus) error {
	data, err := json.Marshal(status)
	if err != nil {
		return err
	}

	return config.RedisCluster.Set(context.Background(), placementStatusKey(status.RouterUUID), data, placementStatusTTL).Err()
}

func FindPlacementStatuses(routerUUIDs []string) ([]*PlacementStatus, error) {
	if len(routerUUIDs) == 0 {
		return nil, nil
	}

	keys := make([]string, 0, len(routerUUIDs))
	for _, routerUUID := range routerUUIDs {
		keys = append(keys, placementStatusKey(routerUUID))
	}

	return cachemaps.FindAll[*PlacementStatus](config.RedisCluster.Pipeline(), keys)
}
