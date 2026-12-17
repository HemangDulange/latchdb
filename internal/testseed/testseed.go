// Package testseed gives every randomized test a seed that is printed and can
// be replayed.
package testseed

import (
	crand "crypto/rand"
	"encoding/binary"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
)

// EnvVar names the environment variable that replays a seed.
const EnvVar = "LATCHDB_SEED"

// Get returns the seed for a test and logs it. The seed is fresh on every run
// unless LATCHDB_SEED is set.
func Get(t testing.TB) uint64 {
	t.Helper()
	var seed uint64
	if s := os.Getenv(EnvVar); s != "" {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			t.Fatalf("%s=%q is not an unsigned integer", EnvVar, s)
		}
		seed = v
	} else {
		var b [8]byte
		if _, err := crand.Read(b[:]); err != nil {
			t.Fatal(err)
		}
		seed = binary.LittleEndian.Uint64(b[:])
	}
	Announce(t, seed)
	return seed
}

// Announce logs a seed together with the command that replays it. It writes to
// standard output as well as the test log, so the seed is kept when the process
// dies before the test log is flushed.
func Announce(t testing.TB, seed uint64) {
	t.Helper()
	t.Logf("seed %d (replay: %s=%d go test -run '^%s$')", seed, EnvVar, seed, t.Name())
	if testing.Verbose() {
		os.Stdout.WriteString("seed " + strconv.FormatUint(seed, 10) + " " + t.Name() + "\n")
	}
}

// Rand returns the generator for a seed. PCG's output is fixed by the Go
// compatibility promise, so a seed means the same thing on every machine.
func Rand(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, 0x9e3779b97f4a7c15))
}
