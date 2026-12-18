package commp_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/fil-forge/piri/pkg/pdp/aggregation/commp"
)

func TestMaxTasks(t *testing.T) {
	cases := []struct {
		configured uint
		procs      int
		want       int
	}{
		{configured: 0, procs: 1, want: 1},
		{configured: 0, procs: 2, want: 1},
		{configured: 0, procs: 6, want: 1},
		{configured: 0, procs: 7, want: 1},
		{configured: 0, procs: 8, want: 2},
		{configured: 0, procs: 12, want: 3},
		{configured: 0, procs: 16, want: 4},
		{configured: 0, procs: 32, want: 8},
		{configured: 0, procs: 128, want: 32},
		{configured: 4, procs: 16, want: 4},
		{configured: 64, procs: 16, want: 64},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("configured %d with %d procs", c.configured, c.procs), func(t *testing.T) {
			assert.Equal(t, c.want, commp.MaxTasks(c.configured, c.procs))
		})
	}
}
