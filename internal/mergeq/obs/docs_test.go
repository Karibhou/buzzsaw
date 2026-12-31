package obs

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

// TestEventLogDocGolden keeps docs/event-log.md in step with the Event struct
// and the event names this package defines, the way TestOpenAPIGolden keeps
// docs/openapi.json honest in internal/server: a field or event added or
// renamed here without a matching doc row fails the test.
func TestEventLogDocGolden(t *testing.T) {
	doc, err := os.ReadFile("../../../docs/event-log.md")
	if err != nil {
		t.Fatal(err)
	}
	s := string(doc)
	typ := reflect.TypeOf(Event{})
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if !strings.Contains(s, "`"+name+"`") {
			t.Errorf("docs/event-log.md does not document field %s", name)
		}
	}
	for _, ev := range []string{EvAdmit, EvBuild, EvConflict, EvResult, EvLand,
		EvEject, EvCancel, EvMoved, EvStats, EvComment, EvGate, EvTick} {
		if !strings.Contains(s, "`"+ev+"`") {
			t.Errorf("docs/event-log.md does not document event %s", ev)
		}
	}
}
