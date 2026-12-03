package libxraygo

import (
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// memoryStat gives the number of one key of GoMemoryStats.
func memoryStat(t *testing.T, key string) int64 {
	t.Helper()
	for _, field := range strings.Split(GoMemoryStats(), ",") {
		name, value, found := strings.Cut(field, "=")
		if found && name == key {
			number, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				t.Fatalf("%s is not a number: %q", key, value)
			}
			return number
		}
	}
	t.Fatalf("GoMemoryStats has no %s: %s", key, GoMemoryStats())
	return 0
}

// The memory statistics count the garbage collections and their CPU time
func TestMemoryStatsCountTheCollections(t *testing.T) {
	collections := memoryStat(t, "numgc")
	cpu := memoryStat(t, "gccpuns")
	garbage := make([][]byte, 0, 1000)
	for round := 0; round < 3; round++ {
		for index := 0; index < 1000; index++ {
			garbage = append(garbage, make([]byte, 64*1024))
		}
		garbage = garbage[:0]
		runtime.GC()
	}
	if after := memoryStat(t, "numgc"); after < collections+3 {
		t.Errorf("numgc is %d after 3 collections, and was %d before", after, collections)
	}
	if after := memoryStat(t, "gccpuns"); after <= cpu {
		t.Errorf("gccpuns is %d after 3 collections, and was %d before", after, cpu)
	}
	for _, key := range []string{"heapinuse", "heapreleased", "sys", "goroutines"} {
		if memoryStat(t, key) <= 0 && key != "heapreleased" {
			t.Errorf("%s is not positive", key)
		}
	}
}
