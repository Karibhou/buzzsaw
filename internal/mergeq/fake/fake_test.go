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
		return forgetest.FakeHarness(f, f, &now)
	})
}
