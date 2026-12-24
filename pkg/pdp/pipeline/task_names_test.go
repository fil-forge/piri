package pipeline

import (
	"testing"

	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/config/app"
)

// harmonytask.New refuses to start an engine with a task name longer than 16
// characters, which takes the whole node down at boot.
func TestTaskNamesFitTheEngine(t *testing.T) {
	for _, task := range []harmonytask.TaskInterface{
		&SettleTask{},
		&CommPTask{},
		&AggregateTask{},
		&AddRootsTask{},
		&RemoveSweepTask{},
		&ExpireAllocationsTask{},
	} {
		name := task.TypeDetails().Name
		require.LessOrEqual(t, len(name), 16, "task name %q", name)
	}
}

// The engine stops claiming PDPSettle tasks at the configured count.
func TestSettleTask_MaxFollowsTheConfig(t *testing.T) {
	task := NewSettleTask(nil, nil, nil, app.SettleConfig{MaxTasks: 2})

	require.Equal(t, 2, task.TypeDetails().Max.Headroom())
}

// The engine stops claiming PDPAddRoots tasks at the configured count.
func TestAddRootsTask_MaxFollowsTheConfig(t *testing.T) {
	task := NewAddRootsTask(nil, nil, nil, nil, nil, app.AggregateManagerConfig{MaxTasks: 2})

	require.Equal(t, 2, task.TypeDetails().Max.Headroom())
}
