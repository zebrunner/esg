package resourcesToAllocate

import (
	"fmt"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/cachemaps"
	"github.com/zebrunner/esg/config"
)

const expiredRecordDelay = time.Minute

var (
	missingMutex sync.Mutex
	missingSince = make(map[string]time.Time)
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
	keys, err := cachemaps.GetKeys(cachemaps.UNALLOCATED_RESOURCES)
	if err != nil {
		return nil, err
	}

	resources, err := cachemaps.FindAll[*ResourcesToAllocate](config.RedisCluster.Pipeline(), keys)
	if err != nil {
		return nil, err
	}

	removeExpired(keys, resources)

	resourcesOfCapacityProvider := make([]*ResourcesToAllocate, 0)
	for _, resource := range resources {
		if resource != nil && resource.CapacityProvider == capacityProvider {
			resourcesOfCapacityProvider = append(resourcesOfCapacityProvider, resource)
		}
	}

	return resourcesOfCapacityProvider, nil
}

func removeExpired(keys []string, resources []*ResourcesToAllocate) {
	found := make(map[string]bool, len(resources))
	for _, resource := range resources {
		if resource != nil {
			found[resource.generateRedisId()] = true
		}
	}

	missingMutex.Lock()
	defer missingMutex.Unlock()

	missing := make(map[string]time.Time)
	for _, key := range keys {
		if found[key] {
			continue
		}
		since, ok := missingSince[key]
		if !ok {
			since = time.Now()
		}
		if time.Since(since) < expiredRecordDelay {
			missing[key] = since
			continue
		}
		if err := cachemaps.RemoveFromSet(cachemaps.UNALLOCATED_RESOURCES, key); err != nil {
			log.WithError(err).Warn("Failed to remove an expired capacity request from Redis")
			missing[key] = since
			continue
		}
		log.WithField("request", key).Info("Removed an expired capacity request")
	}
	missingSince = missing
}
