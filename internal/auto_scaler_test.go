package internal_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/spacelift-io/awsautoscalr/internal"
)

// setupInstanceIdentityMock configures the mock to extract AWS-style identity from worker metadata.
// This simulates AWS controller behavior using asg_id and instance_id metadata keys.
func setupInstanceIdentityMock(ctrl *MockController) {
	ctrl.On("InstanceIdentity", mock.AnythingOfType("*internal.Worker")).Maybe().Return(
		func(w *internal.Worker) internal.GroupID {
			groupID, _ := w.MetadataValue("asg_id")
			return internal.GroupID(groupID)
		},
		func(w *internal.Worker) internal.InstanceID {
			instanceID, _ := w.MetadataValue("instance_id")
			return internal.InstanceID(instanceID)
		},
		func(w *internal.Worker) error {
			_, groupErr := w.MetadataValue("asg_id")
			_, instanceErr := w.MetadataValue("instance_id")
			return errors.Join(groupErr, instanceErr)
		},
	)
}

func TestAutoScalerScalingNone(t *testing.T) {
	var buf bytes.Buffer
	h := slog.NewTextHandler(&buf, nil)

	cfg := internal.RuntimeConfig{}

	ctrl := new(MockController)
	defer ctrl.AssertExpectations(t)

	scaler := internal.NewAutoScaler(ctrl, slog.New(h))

	setupInstanceIdentityMock(ctrl)

	ctrl.On("GetWorkerPool", mock.Anything).Return(&internal.WorkerPool{
		Workers: []internal.Worker{
			{
				ID:       "1",
				Metadata: `{"asg_id": "group", "instance_id": "instance"}`,
			},
		},
	}, nil)
	ctrl.On("GetAutoscalingGroup", mock.Anything).Return(&internal.AutoScalingGroup{
		Name:            "group",
		MinSize:         1,
		MaxSize:         3,
		DesiredCapacity: 2,
	}, nil)
	err := scaler.Scale(t.Context(), cfg)
	require.NoError(t, err)
}

func TestAutoScalerScalingUp(t *testing.T) {
	var buf bytes.Buffer
	h := slog.NewTextHandler(&buf, nil)

	cfg := internal.RuntimeConfig{
		AutoscalingMaxCreate: 2,
	}

	ctrl := new(MockController)
	defer ctrl.AssertExpectations(t)

	scaler := internal.NewAutoScaler(ctrl, slog.New(h))

	setupInstanceIdentityMock(ctrl)

	ctrl.On("GetWorkerPool", mock.Anything).Return(&internal.WorkerPool{
		Workers: []internal.Worker{
			{
				ID:       "1",
				Metadata: `{"asg_id": "group", "instance_id": "instance"}`,
			},
		},
		PendingRuns: 2,
	}, nil)
	ctrl.On("GetAutoscalingGroup", mock.Anything).Return(&internal.AutoScalingGroup{
		Name:            "group",
		MinSize:         1,
		MaxSize:         3,
		DesiredCapacity: 1,
		Instances: []internal.Instance{
			{ID: "instance"},
		},
	}, nil)
	ctrl.On("ScaleUpASG", mock.Anything, 2).Return(nil)
	err := scaler.Scale(t.Context(), cfg)
	require.NoError(t, err)
}

func TestAutoScalerScalingDown(t *testing.T) {
	var buf bytes.Buffer
	h := slog.NewTextHandler(&buf, nil)

	cfg := internal.RuntimeConfig{
		AutoscalingMaxKill: 1,
	}

	ctrl := new(MockController)
	defer ctrl.AssertExpectations(t)

	scaler := internal.NewAutoScaler(ctrl, slog.New(h))

	setupInstanceIdentityMock(ctrl)

	ctrl.On("GetWorkerPool", mock.Anything).Return(&internal.WorkerPool{
		Workers: []internal.Worker{
			{
				ID:       "1",
				Metadata: `{"asg_id": "group", "instance_id": "instance"}`,
			},
			{
				ID:       "2",
				Metadata: `{"asg_id": "group", "instance_id": "instance2"}`,
			},
		},
	}, nil)
	ctrl.On("GetAutoscalingGroup", mock.Anything).Return(&internal.AutoScalingGroup{
		Name:            "group",
		MinSize:         1,
		MaxSize:         3,
		DesiredCapacity: 2,
		Instances: []internal.Instance{
			{ID: "instance"},
			{ID: "instance2"},
		},
	}, nil)
	ctrl.On("DrainWorker", mock.Anything, "1").Return(true, nil)
	ctrl.On("KillInstance", mock.Anything, "instance", true).Return(nil)
	err := scaler.Scale(t.Context(), cfg)
	require.NoError(t, err)
}

func TestAutoScalerDesiredCapacitySanityCheck(t *testing.T) {
	var buf bytes.Buffer
	h := slog.NewTextHandler(&buf, nil)

	cfg := internal.RuntimeConfig{
		AutoscalingMaxCreate: 20,
	}

	ctrl := new(MockController)
	defer ctrl.AssertExpectations(t)

	scaler := internal.NewAutoScaler(ctrl, slog.New(h))

	setupInstanceIdentityMock(ctrl)

	// Simulate AWS outage scenario: ASG desired capacity is 79,
	// but we only have 3 workers and 5 pending runs
	ctrl.On("GetWorkerPool", mock.Anything).Return(&internal.WorkerPool{
		Workers: []internal.Worker{
			{
				ID:       "1",
				Metadata: `{"asg_id": "group", "instance_id": "i-1"}`,
			},
			{
				ID:       "2",
				Metadata: `{"asg_id": "group", "instance_id": "i-2"}`,
			},
			{
				ID:       "3",
				Metadata: `{"asg_id": "group", "instance_id": "i-3"}`,
			},
		},
		PendingRuns: 5,
	}, nil)

	ctrl.On("GetAutoscalingGroup", mock.Anything).Return(&internal.AutoScalingGroup{
		Name:            "group",
		MinSize:         3,
		MaxSize:         100,
		DesiredCapacity: 79, // Suspiciously high!
		Instances: []internal.Instance{
			{ID: "i-1"},
			{ID: "i-2"},
			{ID: "i-3"},
		},
	}, nil)

	// Expected behavior:
	// 1. Sanity check resets capacity to 8 (3 workers + 5 pending runs)
	// 2. The scaling guard sees desired capacity (8) != valid workers (3) and
	//    correctly blocks further scaling this tick. This also prevents
	//    double-counting pending runs that were already accounted for in the reset.
	ctrl.On("ScaleUpASG", mock.Anything, 8).Return(nil).Once()

	err := scaler.Scale(t.Context(), cfg)
	require.NoError(t, err)

	// Verify that error logs contain the sanity check message
	logOutput := buf.String()
	require.Contains(t, logOutput, "desired capacity is suspiciously high")
	require.Contains(t, logOutput, "attempting to reset desired capacity to sane value")
	require.Contains(t, logOutput, "not scaling the ASG")
}

func TestAutoScalerDesiredCapacitySanityCheckRespectsMinSize(t *testing.T) {
	var buf bytes.Buffer
	h := slog.NewTextHandler(&buf, nil)

	cfg := internal.RuntimeConfig{
		AutoscalingMaxCreate: 20,
	}

	ctrl := new(MockController)
	defer ctrl.AssertExpectations(t)

	scaler := internal.NewAutoScaler(ctrl, slog.New(h))

	setupInstanceIdentityMock(ctrl)

	// ASG desired capacity is 50, but we have 0 workers and 0 pending runs
	// Reset should respect min size of 3
	ctrl.On("GetWorkerPool", mock.Anything).Return(&internal.WorkerPool{
		Workers:     []internal.Worker{},
		PendingRuns: 0,
	}, nil)

	ctrl.On("GetAutoscalingGroup", mock.Anything).Return(&internal.AutoScalingGroup{
		Name:            "group",
		MinSize:         3,
		MaxSize:         100,
		DesiredCapacity: 50, // Suspiciously high!
		Instances:       []internal.Instance{},
	}, nil)

	// Expected behavior: autoscaler should reset capacity to 3 (min size)
	ctrl.On("ScaleUpASG", mock.Anything, 3).Return(nil)

	err := scaler.Scale(t.Context(), cfg)
	require.NoError(t, err)
}

func TestAutoScalerDesiredCapacitySanityCheckNoResetWhenReasonable(t *testing.T) {
	var buf bytes.Buffer
	h := slog.NewTextHandler(&buf, nil)

	cfg := internal.RuntimeConfig{
		AutoscalingMaxCreate: 20,
	}

	ctrl := new(MockController)
	defer ctrl.AssertExpectations(t)

	scaler := internal.NewAutoScaler(ctrl, slog.New(h))

	setupInstanceIdentityMock(ctrl)

	// ASG desired capacity is 10, we have 8 workers and 2 pending runs
	// This is reasonable (8 + 2 = 10), so no reset should occur
	ctrl.On("GetWorkerPool", mock.Anything).Return(&internal.WorkerPool{
		Workers: []internal.Worker{
			{ID: "1", Metadata: `{"asg_id": "group", "instance_id": "i-1"}`},
			{ID: "2", Metadata: `{"asg_id": "group", "instance_id": "i-2"}`},
			{ID: "3", Metadata: `{"asg_id": "group", "instance_id": "i-3"}`},
			{ID: "4", Metadata: `{"asg_id": "group", "instance_id": "i-4"}`},
			{ID: "5", Metadata: `{"asg_id": "group", "instance_id": "i-5"}`},
			{ID: "6", Metadata: `{"asg_id": "group", "instance_id": "i-6"}`},
			{ID: "7", Metadata: `{"asg_id": "group", "instance_id": "i-7"}`},
			{ID: "8", Metadata: `{"asg_id": "group", "instance_id": "i-8"}`},
		},
		PendingRuns: 2,
	}, nil)

	ctrl.On("GetAutoscalingGroup", mock.Anything).Return(&internal.AutoScalingGroup{
		Name:            "group",
		MinSize:         3,
		MaxSize:         100,
		DesiredCapacity: 10,
		Instances: []internal.Instance{
			{ID: "i-1"}, {ID: "i-2"}, {ID: "i-3"}, {ID: "i-4"},
			{ID: "i-5"}, {ID: "i-6"}, {ID: "i-7"}, {ID: "i-8"},
		},
	}, nil)

	// No ScaleUpASG call expected for sanity check - capacity is reasonable

	err := scaler.Scale(t.Context(), cfg)
	require.NoError(t, err)

	// Verify that error logs do NOT contain the sanity check message
	logOutput := buf.String()
	require.NotContains(t, logOutput, "ASG desired capacity is suspiciously high")
}

func TestAutoScalerDesiredCapacitySanityCheckCountsDrainingInstances(t *testing.T) {
	const asgName = "group"
	tests := []struct {
		name            string
		desiredCapacity int
		resetTo         int
	}{
		{"half of the pool drained is not suspicious", 30, 0},
		{"reset keeps room for draining instances", 60, 30},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := new(MockController)
			defer ctrl.AssertExpectations(t)
			setupInstanceIdentityMock(ctrl)

			var instanceIDs []string
			pool := &internal.WorkerPool{}
			for i := range 30 {
				id := fmt.Sprintf("i-%d", i)
				instanceIDs = append(instanceIDs, id)
				if i < 15 {
					pool.Workers = append(pool.Workers, testWorker(asgName, id, busy))
				} else {
					pool.Workers = append(pool.Workers, testWorker(asgName, id, busy, drained))
				}
			}

			ctrl.On("GetWorkerPool", mock.Anything).Return(pool, nil)
			ctrl.On("GetAutoscalingGroup", mock.Anything).Return(&internal.AutoScalingGroup{
				Name:            asgName,
				MaxSize:         100,
				DesiredCapacity: tt.desiredCapacity,
				Instances:       inService(instanceIDs...),
			}, nil)
			// Whether these instances are stray is not the point here.
			ctrl.On("DescribeInstances", mock.Anything, mock.Anything).Return([]internal.Instance{}, nil).Maybe()
			if tt.resetTo != 0 {
				ctrl.On("ScaleUpASG", mock.Anything, tt.resetTo).Return(nil).Once()
			}

			err := internal.NewAutoScaler(ctrl, testLogger()).Scale(t.Context(), internal.RuntimeConfig{AutoscalingMaxCreate: 1})
			require.NoError(t, err)
		})
	}
}
