// Package explore finds the crash points of a workflow and tries each of them.
//
// A hand-written scenario tests the crash somebody thought of. This package
// reads a clean run to learn which tasks and attempts it had and which effects
// they performed, lists the instants at which losing a worker or delivering a
// task twice could matter, and runs the workflow once per instant. What survives
// alone is then tried in pairs, up to a limit. Anything that breaks is repeated,
// reduced to the fewest faults that still break it, and written out as a
// scenario file.
//
// It explores; it does not verify. Every report says what was not tried, and a
// clean one means that nothing broke in the runs that were made.
//
// Planning, classification, minimisation and rendering are pure and are tested
// without a database. Everything that runs something is behind Runner.
package explore
