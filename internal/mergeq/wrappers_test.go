package mergeq

import (
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
)

// A type that wraps forge.Forge by embedding the interface silently hides
// every optional interface of the forge inside it: each one has to be
// forwarded by hand, and nothing fails when one is missed, the feature behind
// it just stops working. The recorder hid the rate and retry readings (#214)
// and the file listing (#395); the lane wrapper hid the branch listing, the
// retry counters and the rate budget. This test is the gate agreed in #418:
// every wrapper a queue can sit on must implement every optional interface
// the forge package defines, so a dropped forwarder fails here instead of
// silently disabling cleanOrphans, the lane snapshots' forge_rate_* and retry
// series, or path routing.
//
// forge.Notifier is deliberately absent from the table: nothing implements or
// reads Wake yet, so forwarding it would be dead code. Add it to the table
// together with the first forge that implements it.
func TestForgeWrappersImplementEveryOptionalInterface(t *testing.T) {
	optional := []struct {
		name  string
		iface reflect.Type
	}{
		{name: "forge.RefLister", iface: reflect.TypeOf((*forge.RefLister)(nil)).Elem()},
		{name: "forge.RetryReporter", iface: reflect.TypeOf((*forge.RetryReporter)(nil)).Elem()},
		{name: "forge.RateReporter", iface: reflect.TypeOf((*forge.RateReporter)(nil)).Elem()},
		{name: "forge.FileLister", iface: reflect.TypeOf((*forge.FileLister)(nil)).Elem()},
		{name: "forge.EventErrorReporter", iface: reflect.TypeOf((*forge.EventErrorReporter)(nil)).Elem()},
		{name: "forge.EventStatsReporter", iface: reflect.TypeOf((*forge.EventStatsReporter)(nil)).Elem()},
		{name: "forge.BuildDispatchReporter", iface: reflect.TypeOf((*forge.BuildDispatchReporter)(nil)).Elem()},
		{name: "forge.CauseDeleter", iface: reflect.TypeOf((*forge.CauseDeleter)(nil)).Elem()},
	}
	// The wrappers are built the way production builds them: a recorder over
	// the shared adapter, and a lane wrapper around that recorder.
	const trunk = "main"
	inner := fake.New(trunk, time.Now, 0)
	wrappers := []struct {
		name string
		f    forge.Forge
	}{
		{name: "obs.Recorder", f: obs.NewRecorder(inner, io.Discard, "gate")},
		{name: "laneForge", f: laneForge{Forge: inner, lane: LaneName(0), base: trunk, route: ByNumber(1)}},
	}
	for _, w := range wrappers {
		typ := reflect.TypeOf(w.f)
		for _, opt := range optional {
			if !typ.Implements(opt.iface) {
				t.Errorf("%s does not implement %s: the feature behind it stops working through the wrapper, add the forwarder", w.name, opt.name)
			}
		}
	}
}
