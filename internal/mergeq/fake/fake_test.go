package fake_test

import (
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgetest"
)

func TestFakeConforms(t *testing.T) {
	forgetest.Run(t, func(t *testing.T) forgetest.Harness {
		now := time.Unix(0, 0)
		f := fake.New("main", func() time.Time { return now }, time.Minute)
		return forgetest.Harness{
			Forge: f, Base: "main",
			AddQueuedPR: func(n int, files map[string]string) string {
				h := f.AddPR(n, "main", files, 0)
				f.Enqueue(n)
				return h
			},
			SetHold:      func(n int, hold bool) { f.SetHold(n, hold) },
			ExternalPush: func(files map[string]string) { f.ExternalPush("main", files) },
			FinishCI:     func() { now = now.Add(time.Hour) },
			Merged:       func(n int) bool { return f.Merged(n, "main") },
		}
	})
}
