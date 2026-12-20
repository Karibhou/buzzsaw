package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
)

// syncBuffer is a goroutine-safe stderr for code that logs from goroutines.
type syncBuffer struct {
	lockedWriter
	b bytes.Buffer
}

func newSyncBuffer() *syncBuffer {
	s := &syncBuffer{}
	s.w = &s.b
	return s
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A listener that cannot bind at start is retried, so metrics come up once
// the port frees instead of being gone for the rest of the run.
func TestServeMetricsRetriesBind(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	addr := busy.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stderr := newSyncBuffer()
	serveMetrics(ctx, addr, func(w io.Writer) { io.WriteString(w, "buzzsaw_queue_up 1\n") }, stderr)

	deadline := time.Now().Add(5 * metricsRetryMin)
	for !strings.Contains(stderr.String(), "retrying in") {
		if time.Now().After(deadline) {
			t.Fatalf("no retry logged; stderr %q", stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !timestamped.MatchString(stderr.String()) {
		t.Errorf("metrics error is not timestamped: %q", stderr.String())
	}
	busy.Close()

	for {
		resp, err := http.Get("http://" + addr + "/metrics")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if !strings.Contains(string(body), "buzzsaw_queue_up 1") {
				t.Fatalf("body %q", body)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("metrics never came up after the port freed: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

var timestamped = regexp.MustCompile(`(?m)^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} `)

// failingForge fails every tick, the way a revoked App token does.
type failingForge struct{ *fake.Forge }

func (failingForge) ListQueued(context.Context, string) ([]forge.PR, error) {
	return nil, errors.New("401 Bad credentials")
}

func TestLoopLogsTimestampedTickErrors(t *testing.T) {
	f := failingForge{fake.New("main", time.Now, 0)}
	rec := obs.NewRecorder(f, io.Discard, "live")
	q := mergeq.New(rec, mergeq.Config{Base: "main", BatchSize: 1, Depth: 1, MaxWait: time.Minute})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	stderr := newSyncBuffer()
	loop(ctx, q, rec, 10*time.Millisecond, stderr)

	out := stderr.String()
	line := regexp.MustCompile(`(?m)^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} live tick: 401 Bad credentials$`)
	if !line.MatchString(out) {
		t.Fatalf("want a timestamped tick error line, got %q", out)
	}
	if n := q.Stats().TickErrors; n == 0 {
		t.Fatal("tick errors were not counted")
	}
}
