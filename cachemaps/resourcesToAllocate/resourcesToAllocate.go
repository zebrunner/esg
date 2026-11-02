package resourcesToAllocate

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/zebrunner/esg/cachemaps"
	"github.com/zebrunner/esg/config"
)

type ResourcesToAllocate struct {
	RouterUUID       string
	Cpu              int64
	Memory           int64
	CapacityProvider string

	Family         string
	Overrides      []ecsTypes.ContainerOverride
	Tags           []ecsTypes.Tag
	SecurityGroups []string
	CreatedAt      time.Time
	Deadline       time.Time
}

func (rsa *ResourcesToAllocate) generateRedisId() string {
	return fmt.Sprintf("%s_%s", rsa.CapacityProvider, rsa.RouterUUID)
}

func GetEntitiesOfCapacityProvider(capacityProvider string) ([]*ResourcesToAllocate, error) {
	resources, err := getAllEntities()
	if err != nil {
		return nil, err
	}

	resourcesOfCapacityProvider := make([]*ResourcesToAllocate, 0)
	for _, resource := range resources {
		if resource != nil && resource.CapacityProvider == capacityProvider {
			resourcesOfCapacityProvider = append(resourcesOfCapacityProvider, resource)
		}
	}

	return resourcesOfCapacityProvider, nil
}

func GetPlacementRequests() ([]*ResourcesToAllocate, error) {
	resources, err := getAllEntities()
	if err != nil {
		return nil, err
	}

	requests := make([]*ResourcesToAllocate, 0)
	for _, resource := range resources {
		if resource != nil && resource.Family != "" {
			requests = append(requests, resource)
		}
	}

	return requests, nil
}

func getAllEntities() ([]*ResourcesToAllocate, error) {
	keys, err := cachemaps.GetKeys(cachemaps.UNALLOCATED_RESOURCES)
	if err != nil {
		return nil, err
	}

	if len(keys) == 0 {
		return nil, nil
	}

	return cachemaps.FindAll[*ResourcesToAllocate](config.RedisCluster.Pipeline(), keys)
}

func AddPlacementRequest(request *ResourcesToAllocate) error {
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}

	key := request.generateRedisId()
	rdbPipe := config.RedisCluster.Pipeline()
	rdbPipe.Del(context.Background(), placementStatusKey(request.RouterUUID))
	rdbPipe.Set(context.Background(), key, data, 0)
	rdbPipe.SAdd(context.Background(), cachemaps.UNALLOCATED_RESOURCES.String(), key)
	_, err = rdbPipe.Exec(context.Background())
	return err
}

func DeletePlacementRequest(request *ResourcesToAllocate) error {
	key := request.generateRedisId()
	rdbPipe := config.RedisCluster.Pipeline()
	rdbPipe.Del(context.Background(), key)
	rdbPipe.SRem(context.Background(), cachemaps.UNALLOCATED_RESOURCES.String(), key)
	_, err := rdbPipe.Exec(context.Background())
	return err
}
