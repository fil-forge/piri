package commp

// CoresPerTask is how many cores one commP calculation keeps busy. The hasher
// runs each tree layer in its own goroutine, so a single calculation is a
// pipeline across cores rather than one: measured at 2.8 to 3.0 cores for
// blobs of 4 MiB to 256 MiB, hashed from memory on an idle arm64 machine. A
// task fed by a slower blob store keeps fewer cores busy, so this is an upper
// bound.
const CoresPerTask = 3

// MaxTasks is how many commP tasks a node runs at once. A configured value
// above zero wins. Otherwise commP gets half of the CPUs the process may use,
// so request handling keeps the other half, with at least one task so commP
// always makes progress.
//
// procs is the CPU quota of the process, as runtime.GOMAXPROCS(0) reports it:
// since Go 1.25 it follows a container's CFS quota, where runtime.NumCPU()
// reports every core of the host.
func MaxTasks(configured uint, procs int) int {
	if configured > 0 {
		return int(configured)
	}
	return max(1, procs/2/CoresPerTask)
}
