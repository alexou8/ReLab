// Package proc is the small set of process operations that differ between
// operating systems: killing this process outright, and starting, asking to
// leave, and killing a worker.
//
// ReLab's crash faults have to be real, so "kill" here always means a
// termination the target cannot observe, delay or clean up after. On Unix that
// is SIGKILL. Windows has no signals, and TerminateProcess is its equivalent:
// no handler runs, no deferred function runs, and the process's leases are left
// exactly as they were.
package proc
