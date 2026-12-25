// Package lab runs one workflow under one fault scenario, in isolation, and
// reports what happened.
//
// It is the piece `relab test`, `relab demo`, `relab explore` and package
// relabtest have in common. Each experiment gets a run no other worker can
// claim, workers that can claim nothing else, and a recovery sweep that touches
// nothing outside it, so experiments can share a database with each other and
// with ordinary work.
//
// How a worker process is started is supplied by the caller. The relab binary
// starts itself with `relab worker`; a Go test starts its own test binary.
package lab
