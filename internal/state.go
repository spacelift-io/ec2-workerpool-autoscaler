package internal

import (
	"fmt"
	"log/slog"
	"math"
	"time"
)

const LifecycleStateInService = "InService"
const LifecycleStateTerminating = "Terminating"

// State represents the state of the world, as far as the autoscaler is
// concerned. It takes into account the current state of the worker pool, and
// the current state of the autoscaling group.
type State struct {
	WorkerPool *WorkerPool
	ASG        *AutoScalingGroup

	inServiceInstanceIDs map[InstanceID]struct{}
	workersByInstanceID  map[InstanceID]Worker
	drainingInstanceIDs  map[InstanceID]struct{} // Drained workers finishing their current run
	validWorkerCount     int                     // Number of workers with valid metadata
	cfg                  RuntimeConfig
}

// InstanceIdentifier is implemented by controllers to extract platform-specific
// identity information from worker metadata.
type InstanceIdentifier interface {
	InstanceIdentity(worker *Worker) (groupID GroupID, instanceID InstanceID, err error)
}

func NewState(workerPool *WorkerPool, asg *AutoScalingGroup, cfg RuntimeConfig, logger *slog.Logger, identifier InstanceIdentifier) (*State, error) {
	workersByInstanceID := make(map[InstanceID]Worker)
	inServiceInstanceIDs := make(map[InstanceID]struct{})
	drainingInstanceIDs := make(map[InstanceID]struct{})
	validWorkerCount := 0

	// Validate the ASG.
	if asg.Name == "" {
		return nil, fmt.Errorf("ASG name is not set")
	}

	if asg.MinSize < 0 {
		return nil, fmt.Errorf("ASG minimum size is not set")
	}

	if asg.MaxSize < 0 {
		return nil, fmt.Errorf("ASG maximum size is not set")
	}

	if asg.DesiredCapacity < 0 {
		return nil, fmt.Errorf("ASG desired capacity is not set")
	}

	for _, worker := range workerPool.Workers {
		groupID, instanceID, err := identifier.InstanceIdentity(&worker)

		// Drained workers don't take new runs, so they don't count as capacity.
		if worker.Drained {
			if err == nil {
				drainingInstanceIDs[instanceID] = struct{}{}
			}
			continue
		}

		if err != nil {
			logger.Warn("worker has invalid metadata, will treat as stray instance",
				"worker_id", worker.ID,
				"error", err)
			continue
		}

		if string(groupID) == "" {
			logger.Warn("worker has empty ASG ID in metadata, will treat as stray instance",
				"worker_id", worker.ID)
			continue
		}

		if string(groupID) != asg.Name {
			return nil, fmt.Errorf("worker %s has incorrect ASG: %s (expected: %s)", worker.ID, groupID, asg.Name)
		}

		workersByInstanceID[instanceID] = worker
		validWorkerCount++
	}

	for _, instance := range asg.Instances {
		if instance.LifecycleState != LifecycleStateInService {
			continue
		}

		inServiceInstanceIDs[InstanceID(instance.ID)] = struct{}{}
	}

	return &State{
		WorkerPool:           workerPool,
		ASG:                  asg,
		inServiceInstanceIDs: inServiceInstanceIDs,
		workersByInstanceID:  workersByInstanceID,
		drainingInstanceIDs:  drainingInstanceIDs,
		validWorkerCount:     validWorkerCount,
		cfg:                  cfg,
	}, nil
}

// ValidWorkerCount returns the number of workers with valid metadata.
func (s *State) ValidWorkerCount() int {
	return s.validWorkerCount
}

// BusyWorkerCount returns the number of valid workers that are currently busy.
// Only workers with valid metadata (in workersByInstanceID) are counted.
func (s *State) BusyWorkerCount() int {
	busy := 0
	for _, w := range s.workersByInstanceID {
		if w.Busy {
			busy++
		}
	}
	return busy
}

// DrainingInstanceCount returns the number of in-service instances whose worker
// is drained. They still count towards the desired capacity.
func (s *State) DrainingInstanceCount() int {
	draining := 0
	for instanceID := range s.drainingInstanceIDs {
		if _, ok := s.inServiceInstanceIDs[instanceID]; ok {
			draining++
		}
	}
	return draining
}

// ScalableWorkers returns a list of workers that are not currently busy.
func (s *State) ScalableWorkers() []Worker {
	var out []Worker
	for _, worker := range s.WorkerPool.Workers {
		if worker.Busy {
			continue
		}

		// Even though the worker might be idle, we will give it some time to pick up more work
		// if the customer wants
		if s.cfg.AutoscalingScaleDownDelay != 0 {
			// Use availableAt (when worker became idle) if set, otherwise fall back
			// to createdAt for backward compatibility with workers created before
			// the backend started tracking availableAt.
			var idleSince time.Time
			if worker.AvailableAt != nil {
				idleSince = time.Unix(int64(*worker.AvailableAt), 0)
			} else {
				idleSince = time.Unix(int64(worker.CreatedAt), 0)
			}

			minimumIdleTime := idleSince.Add(time.Duration(s.cfg.AutoscalingScaleDownDelay) * time.Minute)
			if !time.Now().After(minimumIdleTime) {
				continue
			}
		}

		out = append(out, worker)
	}

	return out
}

// StrayInstances returns a list of instance IDs that don't have a corresponding
// worker in the worker pool. Instances of drained workers that still finish
// their current run are not stray.
func (s *State) StrayInstances() []string {
	var res []string
	for instanceID := range s.inServiceInstanceIDs {
		if _, ok := s.drainingInstanceIDs[instanceID]; ok {
			continue
		}
		if _, ok := s.workersByInstanceID[instanceID]; !ok {
			res = append(res, string(instanceID))
		}
	}

	return res
}

func (s *State) Decide(maxCreate, maxKill int) Decision {
	// Wait for booting instances and crashed workers to settle, otherwise the same
	// demand would order new instances again and again. Draining instances are
	// accounted for, so there is no need to wait until their run ends.
	if s.validWorkerCount+s.DrainingInstanceCount() != s.ASG.DesiredCapacity {
		return Decision{
			ScalingDirection: ScalingDirectionNone,
			Comments:         []string{"number of valid workers does not match the desired capacity of the ASG"},
		}
	}

	// Calculate demand: busy workers + pending runs
	demand := s.BusyWorkerCount() + int(s.WorkerPool.PendingRuns)

	// Apply target utilization to create headroom. At 90% target, 10 demand
	// requires ceil(10/0.9) = 12 workers to maintain 10% spare capacity.
	targetUtilization := s.cfg.AutoscalingTargetUtilizationPercent
	if targetUtilization <= 0 || targetUtilization > 100 {
		targetUtilization = 100
	}
	desiredTotal := int(math.Ceil(float64(demand) * 100.0 / float64(targetUtilization)))

	difference := desiredTotal - s.validWorkerCount

	// Enforce minimum size: if we're below the floor, ensure we scale up
	// to at least MinSize. AWS ASGs enforce this natively; GCP and Azure
	// rely on the autoscaler.
	if belowMin := s.ASG.MinSize - s.ASG.DesiredCapacity; belowMin > difference {
		difference = belowMin
	}

	if difference > 0 {
		return s.determineScaleUp(difference, maxCreate)
	}

	if difference < 0 {
		// Can only scale down workers that are scalable (idle + past scale-down delay)
		scalable := s.ScalableWorkers()
		if len(scalable) == 0 {
			return Decision{
				ScalingDirection: ScalingDirectionNone,
				Comments:         []string{"autoscaling group exactly at the right size"},
			}
		}
		// Cap scale-down to the number of actually scalable workers
		toScaleDown := -difference
		if toScaleDown > len(scalable) {
			toScaleDown = len(scalable)
		}
		return s.determineScaleDown(toScaleDown, maxKill)
	}

	return Decision{
		ScalingDirection: ScalingDirectionNone,
		Comments:         []string{"autoscaling group exactly at the right size"},
	}
}

func (s *State) determineScaleUp(missingWorkers, maxCreate int) Decision {
	if s.ASG.DesiredCapacity >= s.ASG.MaxSize {
		return Decision{
			ScalingDirection: ScalingDirectionNone,
			Comments:         []string{"autoscaling group is already at maximum size"},
		}
	}

	var comments []string

	if missingWorkers > maxCreate {
		comments = append(comments, fmt.Sprintf("need %d workers, but can only create %d", missingWorkers, maxCreate))
		missingWorkers = maxCreate
	}

	newASGCapacity := s.ASG.DesiredCapacity + missingWorkers

	if newASGCapacity <= s.ASG.MaxSize {
		return Decision{
			ScalingDirection: ScalingDirectionUp,
			ScalingSize:      missingWorkers,
			Comments:         append(comments, fmt.Sprintf("adding %d workers to match pending runs", missingWorkers)),
		}
	}

	scalingSize := s.ASG.MaxSize - s.ASG.DesiredCapacity

	return Decision{
		ScalingDirection: ScalingDirectionUp,
		ScalingSize:      scalingSize,
		Comments:         append(comments, fmt.Sprintf("adding %d workers to match pending runs, up to the ASG max size", scalingSize)),
	}
}

func (s *State) determineScaleDown(extraWorkers, maxKill int) Decision {
	if s.validWorkerCount <= s.ASG.MinSize {
		return Decision{
			ScalingDirection: ScalingDirectionNone,
			Comments:         []string{"autoscaling group is already at minimum size"},
		}
	}

	var comments []string

	if extraWorkers > maxKill {
		comments = append(comments, fmt.Sprintf("need to kill %d workers, but can only kill %d", extraWorkers, maxKill))
		extraWorkers = maxKill
	}

	if overMinimum := s.ASG.DesiredCapacity - s.ASG.MinSize; extraWorkers > overMinimum {
		comments = append(comments, fmt.Sprintf("need to kill %d workers, but can't get below minimum size of %d", extraWorkers, s.ASG.MinSize))
		extraWorkers = overMinimum
	}

	return Decision{
		ScalingDirection: ScalingDirectionDown,
		ScalingSize:      extraWorkers,
		Comments:         append(comments, fmt.Sprintf("removing %d idle workers", extraWorkers)),
	}
}
