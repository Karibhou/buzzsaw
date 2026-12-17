// Package e2e builds the buzzsaw binary and drives it the way a user does:
// through the command line and over HTTP from `buzzsaw serve`. Every case runs
// offline; nothing here calls GitHub.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	mainPkg = "github.com/hivecommons/buzzsaw/cmd/buzzsaw"
	// commandTimeout bounds one CLI invocation.
	commandTimeout = 30 * time.Second
	// serverReadyTimeout bounds the wait for `serve` to answer /healthz.
	serverReadyTimeout = 15 * time.Second
	// serverPollInterval is the delay between /healthz probes.
	serverPollInterval = 50 * time.Millisecond
	// probeTimeout bounds one /healthz probe.
	probeTimeout = 500 * time.Millisecond
	// serverStopTimeout bounds the graceful shutdown after an interrupt.
	serverStopTimeout = 10 * time.Second
	// httpTimeout bounds one request to the server under test.
	httpTimeout = 10 * time.Second

	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

// binPath is the buzzsaw binary built once in TestMain.
var binPath string

func TestMain(m *testing.M) {
	os.Exit(buildAndRun(m))
}

func buildAndRun(m *testing.M) int {
	dir, err := os.MkdirTemp("", "buzzsaw-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: temp dir:", err)
		return 1
	}
	defer os.RemoveAll(dir)
	binPath = filepath.Join(dir, "buzzsaw")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", binPath, mainPkg).CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e: go build %s: %v\n%s", mainPkg, err, out)
		return 1
	}
	return m.Run()
}

type result struct {
	code           int
	stdout, stderr string
}

// buzzsaw runs the built binary with an isolated cache and no GitHub token.
func buzzsaw(t *testing.T, args ...string) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Env = isolatedEnv(t)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("buzzsaw %v: %v", args, err)
	}
	return result{code: cmd.ProcessState.ExitCode(), stdout: stdout.String(), stderr: stderr.String()}
}

// isolatedEnv keeps the binary away from the user's cache and GitHub
// credentials, so a case that reached the network would fail loudly instead of
// spending rate limit.
func isolatedEnv(t *testing.T) []string {
	t.Helper()
	home := t.TempDir()
	env := []string{"HOME=" + home, "XDG_CACHE_HOME=" + filepath.Join(home, ".cache"), "PATH=" + home}
	if v, ok := os.LookupEnv("SYSTEMROOT"); ok {
		env = append(env, "SYSTEMROOT="+v)
	}
	return env
}

func TestCLI(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "version", args: []string{"version"}, wantCode: exitOK, wantStdout: "buzzsaw "},
		{name: "help", args: []string{"--help"}, wantCode: exitOK, wantStdout: "Commands:"},
		{name: "no command", args: nil, wantCode: exitUsage, wantStderr: "Usage:"},
		{name: "unknown command", args: []string{"bogus"}, wantCode: exitUsage, wantStderr: `unknown command "bogus"`},
		{name: "size table", args: []string{"size", "--tier", "250k"}, wantCode: exitOK, wantStdout: "all numbers estimate"},
		{name: "size unknown tier", args: []string{"size", "--tier", "nope"}, wantCode: exitUsage, wantStderr: `unknown tier "nope"`},
		{name: "measure needs repo", args: []string{"measure"}, wantCode: exitUsage, wantStderr: "--repo is required"},
		{name: "measure rejects bad repo", args: []string{"measure", "--repo", "not-a-repo", "--no-cache"}, wantCode: exitFailure, wantStderr: "OWNER/REPO"},
		{name: "diagnose needs repo", args: []string{"diagnose"}, wantCode: exitUsage, wantStderr: "--repo"},
		{name: "queue report needs events", args: []string{"queue", "report"}, wantCode: exitUsage, wantStderr: "-events is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := buzzsaw(t, tc.args...)
			if r.code != tc.wantCode {
				t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", r.code, tc.wantCode, r.stdout, r.stderr)
			}
			if !strings.Contains(r.stdout, tc.wantStdout) {
				t.Errorf("stdout missing %q:\n%s", tc.wantStdout, r.stdout)
			}
			if !strings.Contains(r.stderr, tc.wantStderr) {
				t.Errorf("stderr missing %q:\n%s", tc.wantStderr, r.stderr)
			}
		})
	}
}

// TestSizeJSON checks the machine output of every tier preset.
func TestSizeJSON(t *testing.T) {
	for _, tier := range []string{"250k", "1m", "5m"} {
		t.Run(tier, func(t *testing.T) {
			r := buzzsaw(t, "size", "--tier", tier, "--json")
			if r.code != exitOK {
				t.Fatalf("exit %d: %s", r.code, r.stderr)
			}
			var got struct {
				Tier           string  `json:"tier"`
				MergesPerHrAvg float64 `json:"merges_per_hr_avg"`
				MergesPerHrPk  float64 `json:"merges_per_hr_peak"`
			}
			if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
				t.Fatalf("size --json is not JSON: %v\n%s", err, r.stdout)
			}
			if got.Tier != tier {
				t.Errorf("tier %q, want %q", got.Tier, tier)
			}
			if got.MergesPerHrAvg <= 0 || got.MergesPerHrPk < got.MergesPerHrAvg {
				t.Errorf("merge rates avg %v peak %v: want 0 < avg <= peak", got.MergesPerHrAvg, got.MergesPerHrPk)
			}
		})
	}
}

// TestServe starts `buzzsaw serve` on a free port, checks that HTTP answers
// match the CLI, then stops it with an interrupt and expects a clean exit.
func TestServe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("serve stops on os.Interrupt, which Windows cannot send to a child process")
	}
	addr := freeAddr(t)
	base := "http://" + addr
	cmd := exec.Command(binPath, "serve", "--addr", addr, "--no-cache")
	cmd.Env = isolatedEnv(t)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start serve: %v", err)
	}
	// done closes once serve exits; waitErr is safe to read after that.
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			cmd.Process.Kill()
			<-done
		}
	})
	waitHealthy(t, base, done, &waitErr)

	t.Run("size matches CLI", func(t *testing.T) {
		code, body := get(t, base+"/v1/size?tier=1m")
		if code != http.StatusOK {
			t.Fatalf("status %d: %s", code, body)
		}
		cli := buzzsaw(t, "size", "--tier", "1m", "--json")
		if cli.code != exitOK {
			t.Fatalf("cli exit %d: %s", cli.code, cli.stderr)
		}
		assertSameJSON(t, body, []byte(cli.stdout))
	})

	t.Run("openapi matches CLI", func(t *testing.T) {
		code, body := get(t, base+"/openapi.json")
		if code != http.StatusOK {
			t.Fatalf("status %d: %s", code, body)
		}
		cli := buzzsaw(t, "serve", "--print-openapi")
		if cli.code != exitOK {
			t.Fatalf("cli exit %d: %s", cli.code, cli.stderr)
		}
		assertSameJSON(t, body, []byte(cli.stdout))
		var doc struct {
			OpenAPI string         `json:"openapi"`
			Paths   map[string]any `json:"paths"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{"/v1/measure", "/v1/diagnose", "/v1/panel", "/v1/size"} {
			if _, ok := doc.Paths[p]; !ok {
				t.Errorf("openapi.json has no path %s", p)
			}
		}
	})

	badRequests := []struct {
		name, path, wantErr string
	}{
		{name: "measure needs repo", path: "/v1/measure", wantErr: "repo is required"},
		{name: "diagnose needs repo", path: "/v1/diagnose", wantErr: "repo is required"},
		{name: "panel needs repo", path: "/v1/panel", wantErr: "repo is required"},
		{name: "diagnose unknown format", path: "/v1/diagnose?repo=o/r&format=xml", wantErr: "unknown format"},
		{name: "size bad number", path: "/v1/size?merges_per_year=lots", wantErr: "invalid merges_per_year"},
		{name: "size unknown tier", path: "/v1/size?tier=nope", wantErr: `unknown tier "nope"`},
	}
	for _, tc := range badRequests {
		t.Run(tc.name, func(t *testing.T) {
			code, body := get(t, base+tc.path)
			if code != http.StatusBadRequest {
				t.Fatalf("status %d, want %d: %s", code, http.StatusBadRequest, body)
			}
			var e struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(body, &e); err != nil || e.Error == "" {
				t.Fatalf("want a JSON error body, got %s", body)
			}
			if !strings.Contains(e.Error, tc.wantErr) {
				t.Errorf("error %q missing %q", e.Error, tc.wantErr)
			}
		})
	}

	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("interrupt serve: %v", err)
	}
	select {
	case <-done:
		if waitErr != nil {
			t.Fatalf("serve exited with %v\nstderr: %s", waitErr, stderr.String())
		}
	case <-time.After(serverStopTimeout):
		t.Fatalf("serve did not stop within %v of an interrupt", serverStopTimeout)
	}
	if !strings.Contains(stdout.String(), "buzzsaw serving on http://"+addr) {
		t.Errorf("serve banner missing address %s:\n%s", addr, stdout.String())
	}
}

// freeAddr reserves a localhost port and releases it for the server to bind.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

func waitHealthy(t *testing.T, base string, exited <-chan struct{}, exitErr *error) {
	t.Helper()
	client := http.Client{Timeout: probeTimeout}
	deadline := time.Now().Add(serverReadyTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			t.Fatalf("serve exited before it was ready: %v", *exitErr)
		default:
		}
		if resp, err := client.Get(base + "/healthz"); err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == "ok" {
				return
			}
		}
		time.Sleep(serverPollInterval)
	}
	t.Fatalf("serve not healthy at %s within %v", base, serverReadyTimeout)
}

func get(t *testing.T, url string) (int, []byte) {
	t.Helper()
	client := http.Client{Timeout: httpTimeout}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("GET %s: Content-Type %q, want application/json", url, ct)
	}
	return resp.StatusCode, body
}

func assertSameJSON(t *testing.T, a, b []byte) {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, a)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, b)
	}
	if !reflect.DeepEqual(x, y) {
		t.Errorf("HTTP and CLI JSON differ\nhttp: %s\ncli:  %s", a, b)
	}
}
