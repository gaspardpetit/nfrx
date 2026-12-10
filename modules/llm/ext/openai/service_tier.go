package openai

import (
	"encoding/json"
	"errors"

	"github.com/gaspardpetit/nfrx/sdk/api/spi"
)

type serviceTier uint8

const (
	tierPriority serviceTier = iota
	tierDefault
	tierFlex
)

func (t serviceTier) String() string {
	switch t {
	case tierPriority:
		return "priority"
	case tierFlex:
		return "flex"
	default:
		return "default"
	}
}

func parseServiceTier(raw json.RawMessage) (serviceTier, error) {
	if len(raw) == 0 {
		return tierDefault, nil
	}
	var tier *string
	if err := json.Unmarshal(raw, &tier); err == nil {
		if tier == nil {
			return tierDefault, nil
		}
		switch *tier {
		case "priority", "fast":
			return tierPriority, nil
		case "default", "auto":
			return tierDefault, nil
		case "flex":
			return tierFlex, nil
		}
	}
	return tierDefault, errors.New("service_tier must be priority, default, or flex")
}

type reserveScheduler interface {
	PickWorkerWithReserve(model, preferred, excluded string, reservePercent int) (spi.WorkerRef, error)
}

func pickGenerationWorker(sched spi.Scheduler, model, preferred, excluded string, tier serviceTier, reserve int) (spi.WorkerRef, error) {
	if tier == tierFlex {
		if scheduler, ok := sched.(reserveScheduler); ok {
			return scheduler.PickWorkerWithReserve(model, preferred, excluded, reserve)
		}
		return nil, errors.New("no worker with flex capacity")
	}
	if scheduler, ok := sched.(affinityScheduler); ok && (preferred != "" || excluded != "") {
		return scheduler.PickWorkerWithPreference(model, preferred, excluded)
	}
	return sched.PickWorker(model)
}
