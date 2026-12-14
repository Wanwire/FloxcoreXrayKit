package libxraygo

import (
	"runtime"
	"testing"
)

// xray-core starts the goroutine of its API server during the start, and a close clears the
// server that this goroutine serves. With one P the goroutine runs only after the stop: it
// must not panic then, because a panic there ends the process.
func TestStopRightAfterStartWithAPIDoesNotPanic(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	handler := &fakeCallbackHandler{}
	controller := NewXrayCoreController(handler)
	controller.Start(`{
		"log": {"loglevel": "none"},
		"api": {"tag": "api", "services": ["StatsService"]},
		"outbounds": [{"tag": "direct", "protocol": "freedom"}]
	}`)
	if !controller.IsRunning {
		t.Fatalf("xray-core did not start: %s", handler.startFailure)
	}
	controller.Stop()

	// Let the goroutine of the API server run
	runtime.Gosched()
}
