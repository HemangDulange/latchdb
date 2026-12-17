//go:build !race

package testseed

// Race is true in builds with the race detector, which run about ten times
// slower.
const Race = false
