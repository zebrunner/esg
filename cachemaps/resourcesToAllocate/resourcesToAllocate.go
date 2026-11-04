package resourcesToAllocate

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/zebrunner/esg/cachemaps"
	"github.com/zebrunner/esg/config"
)

type ResourcesToAllocate struct {
	RouterUUID       string
	Cpu              int64
	Memory           int64
	CapacityProvider string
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

func AddEntity(resources *ResourcesToAllocate, expiration time.Duration) error {
	data, err := json.Marshal(resources)
	if err != nil {
		return err
	}

	key := resources.generateRedisId()
	rdbPipe := config.RedisCluster.Pipeline()
	rdbPipe.Set(context.Background(), key, data, expiration)
	rdbPipe.SAdd(context.Background(), cachemaps.UNALLOCATED_RESOURCES.String(), key)
	_, err = rdbPipe.Exec(context.Background())
	return err
}

func RemoveEntity(resources *ResourcesToAllocate) error {
	key := resources.generateRedisId()
	rdbPipe := config.RedisCluster.Pipeline()
	rdbPipe.Del(context.Background(), key)
	rdbPipe.SRem(context.Background(), cachemaps.UNALLOCATED_RESOURCES.String(), key)
	_, err := rdbPipe.Exec(context.Background())
	return err
}
