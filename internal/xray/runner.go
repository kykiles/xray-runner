// Package xray finds, checks and runs the xray-core binary.
package xray

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"xray-runner/internal/netcap"
)

type Runner struct {
	binary string
	// config is the core's config, handed to it on stdin (`-c stdin:`) at every
	// start. It never touches the disk: a file of it was one more copy of the
	// server's keys to protect, clean up after a crash, and keep out of reach
	// of other users of the machine (H01).
	config  []byte
	mu      sync.Mutex
	cmd     *exec.Cmd
	restart bool // set by RequestRestart, consumed by RunWithRetry
	// pipes tracks the stdout/stderr drain goroutines of the current process.
	// os/exec closes the pipes inside Wait, so Wait must not run until the
	// goroutines have finished reading (M-3).
	pipes sync.WaitGroup
	// assetDir, when set, is where the core reads geoip.dat and geosite.dat
	// (XRAY_LOCATION_ASSET) instead of wherever this process's own
	// environment points it.
	assetDir string
}

var osExecutable = os.Executable

func New(binary string, config []byte) *Runner {
	return &Runner{binary: binary, config: config}
}

// SetAssetDir makes every core this runner starts or tests read its geo
// databases from dir. A service session runs on the databases its interface
// handed over; the service's own environment stays as it is for the next one.
func (r *Runner) SetAssetDir(dir string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.assetDir = dir
}

// env is the core's environment: this process's, with the asset directory on
// top when one is set; nil, meaning this process's own, when none is.
func (r *Runner) env() []string {
	if r.assetDir == "" {
		return nil
	}
	// os/exec takes the last of two equal keys, so this one wins over an
	// XRAY_LOCATION_ASSET inherited from the process.
	return append(os.Environ(), "XRAY_LOCATION_ASSET="+r.assetDir)
}

// stdinConfig is how the core is told to read its config from stdin.
const stdinConfig = "stdin:"

// FindBinary locates the xray executable next to our own binary, in bin/ beside
// it, or on PATH. H-3: the current working directory is deliberately excluded so
// a planted ./xray cannot be executed (a real risk under sudo in a writable
// directory).
func FindBinary() (string, error) {
	name := "xray"
	if runtime.GOOS == "windows" {
		name = "xray.exe"
	}

	if exe, err := osExecutable(); err == nil {
		dir := filepath.Dir(exe)
		// Next to the binary first: that is where older installs keep the core,
		// and where a run from a flash drive still finds it. bin/ is where the
		// bundles put it now, so the folder the user opens holds the app alone.
		for _, candidate := range []string{filepath.Join(dir, name), filepath.Join(dir, "bin", name)} {
			if _, err := os.Stat(candidate); err == nil {
				return candidate, nil
			}
		}
	}

	// A run given CAP_NET_ADMIN hands it to the core, so a core off PATH comes
	// only from a directory root owns — PATH is the caller's to set (H07).
	if p, err := netcap.LookPath(name); err == nil {
		return p, nil
	}

	if netcap.Delegated() {
		return "", fmt.Errorf("xray не найден: положите %s рядом с исполняемым файлом, в bin/ или в системную папку вроде /usr/local/bin — "+
			"программа с CAP_NET_ADMIN не запускает ядро из других папок PATH", name)
	}
	return "", fmt.Errorf("xray не найден: положите %s рядом с исполняемым файлом, в bin/ или в PATH", name)
}

// Bundled reports whether the core at binary is the program's own: in
// programDir or in bin/ inside it, the places FindBinary looks first. A core
// found on PATH belongs to whatever put it there — a package manager, most
// often — and the program does not overwrite it or write beside it (H05).
func Bundled(binary, programDir string) bool {
	if programDir == "" {
		return false
	}
	dir, own := filepath.Dir(filepath.Clean(binary)), filepath.Clean(programDir)
	return dir == own || dir == filepath.Join(own, "bin")
}

// Version returns the first line of `xray version`. Failure is non-fatal; the
// caller only logs it (X-4). The timeout is internal so the signature stays put:
// this runs on the startup path, and a wedged binary would otherwise hang the
// app before it ever draws a screen.
func Version(binary string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, binary, "version").Output()
	if err != nil {
		return "", fmt.Errorf("xray version: %w", err)
	}
	line := strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]
	return line, nil
}

// MinVersion is the oldest core TUN and split routing run on. 26.3.27, which
// releases/latest still names, has no TUN "gateway" and loops the tunnel into
// itself.
const MinVersion = "26.7.28"

// BundledVersion is the core scripts/deploy.sh and CI pin into bundles and test
// against — they read this line, so keep its shape. It may be newer than
// MinVersion: a core someone already has keeps working until it falls below
// that.
const BundledVersion = "26.11.9"

// MeetsMinVersion reports whether a version line names a core at MinVersion or
// newer, comparing the full major.minor.patch triple. An unreadable line is
// taken as new enough: refusing to start over a version string we failed to
// parse is worse than letting the core answer.
func MeetsMinVersion(version string) bool {
	minV, _ := parseTriple(MinVersion)
	for f := range strings.FieldsSeq(version) {
		if v, ok := parseTriple(f); ok {
			return slices.Compare(v, minV) >= 0
		}
	}
	return true
}

// parseTriple reads "26.7.28" into its three numbers.
func parseTriple(s string) ([]int, bool) {
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return nil, false
	}
	v := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		v[i] = n
	}
	return v, true
}

func (r *Runner) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.cmd = exec.CommandContext(ctx, r.binary, "run", "-c", stdinConfig) //nolint:gosec // G204: argument vector, no shell: the core on our own config
	r.cmd.Stdin = bytes.NewReader(r.config)
	r.cmd.Env = r.env()
	prepareChild(r.cmd)

	stdout, err := r.cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := r.cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("stderr pipe: %w", err)
	}

	if err := r.cmd.Start(); err != nil {
		return fmt.Errorf("start xray: %w", err)
	}
	adoptChild(r.cmd.Process)

	// xray prints its fatal "Failed to start" on stdout, so DEBUG would hide the
	// one line that explains why a session never came up.
	r.pipes.Add(2)
	go func() { defer r.pipes.Done(); logPipe(stdout, slog.LevelInfo) }()
	go func() { defer r.pipes.Done(); logPipe(stderr, slog.LevelWarn) }()
	return nil
}

// maxLogLine bounds one logged line of the core's output; a longer one is
// logged in pieces of this size.
const maxLogLine = 64 << 10

// logPipe logs the core's output line by line until the core closes it. The
// pipe is drained to the end whatever happens: a reader that stopped early —
// bufio.Scanner does, on a line past its 64 KiB default — closed it, and the
// core's next write then died on SIGPIPE, taking the session with it (G12).
func logPipe(rc io.ReadCloser, level slog.Level) {
	defer rc.Close()
	scanner := bufio.NewScanner(rc)
	scanner.Buffer(nil, maxLogLine)
	scanner.Split(splitLinesCapped)
	for scanner.Scan() {
		slog.Log(context.Background(), level, scanner.Text())
	}
	_, _ = io.Copy(io.Discard, rc)
}

// splitLinesCapped is bufio.ScanLines that hands out a line longer than
// maxLogLine in pieces instead of failing on it.
func splitLinesCapped(data []byte, atEOF bool) (int, []byte, error) {
	advance, token, err := bufio.ScanLines(data, atEOF)
	if advance == 0 && token == nil && err == nil && len(data) >= maxLogLine {
		return maxLogLine, data[:maxLogLine], nil
	}
	return advance, token, err
}

func (r *Runner) Stop() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cmd == nil || r.cmd.Process == nil {
		return nil
	}
	if err := r.cmd.Process.Signal(os.Interrupt); err != nil {
		return r.cmd.Process.Kill()
	}
	return nil
}

// RequestRestart asks RunWithRetry to restart xray regardless of the exit
// code, then stops the current process. Without this explicit flag the SIGINT
// stop would count as a crash: backoff and a spent attempt for a restart that
// was asked for.
func (r *Runner) RequestRestart() {
	r.mu.Lock()
	r.restart = true
	r.mu.Unlock()
	_ = r.Stop()
}

// takeRestart reports whether a restart was requested and clears the flag.
func (r *Runner) takeRestart() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.restart
	r.restart = false
	return v
}

// TestConfig validates the config without starting the tunnel. A failure here
// is a deterministic config error and must not be retried.
func (r *Runner) TestConfig(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, r.binary, "run", "-test", "-c", stdinConfig) //nolint:gosec // G204: argument vector, no shell: the core on our own config
	cmd.Stdin = bytes.NewReader(r.config)
	r.mu.Lock()
	cmd.Env = r.env()
	r.mu.Unlock()
	out, err := cmd.CombinedOutput()
	if err != nil {
		// A check killed by the cancel says nothing of the config.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("config test failed: %w\n%s", err, lastLines(out, 10))
	}
	return nil
}

func lastLines(b []byte, n int) string {
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func (r *Runner) Wait() error {
	r.mu.Lock()
	cmd := r.cmd
	r.mu.Unlock()
	if cmd == nil {
		return fmt.Errorf("Wait called before Start")
	}
	// M-3: cmd.Wait closes the pipes, so the drain goroutines have to be done
	// first — otherwise xray's last output, including the line explaining why it
	// failed to start, is dropped mid-read.
	r.pipes.Wait()
	return cmd.Wait()
}

func (r *Runner) PID() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cmd != nil && r.cmd.Process != nil {
		return r.cmd.Process.Pid
	}
	return 0
}

// RunHooks is what a session does around every core process (C01): a restarted
// core brings up a new TUN interface, and whatever was set up on the old one is
// gone with it. Both hooks run one after the other on the RunWithRetryHooks
// goroutine, without r.mu held, so a hook may call the Runner.
type RunHooks struct {
	// AfterStart runs once the process is up. Its context ends when that
	// process does or the session is cancelled.
	AfterStart func(context.Context) error
	// AfterStop runs once the process is gone and reaped, also after a failed
	// AfterStart, and before the next process is started.
	AfterStop func() error
}

func (r *Runner) RunWithRetry(ctx context.Context, maxRetries int) error {
	return r.RunWithRetryHooks(ctx, maxRetries, RunHooks{})
}

// RunWithRetryHooks is RunWithRetry with the hooks called around every process.
// An AfterStart error while the core is still up ends the run with that error —
// restarting the core would not fix a route that would not go in. An AfterStop
// error ends it too: a new core is not started over a network in a state
// nobody knows.
func (r *Runner) RunWithRetryHooks(ctx context.Context, maxRetries int, hooks RunHooks) error {
	attempt := 0
	var lastErr error
	for attempt < maxRetries {
		start := time.Now()
		err, fatal := r.generation(ctx, hooks)
		if fatal != nil {
			return fatal
		}

		if ctx.Err() != nil {
			return nil
		}

		// Explicit restart request (health check): restart regardless of exit
		// code — xray exits 0 on SIGINT, so exit code alone can't signal it.
		if r.takeRestart() {
			slog.Info("restart requested by health check, restarting xray")
			attempt = 0
			continue
		}

		// A09: an exit nobody asked for is a dead core, exit code 0 included.
		// Returning nil for it left the session "connected" in front of nothing.
		if err == nil {
			err = errors.New("exit status 0")
		}
		lastErr = err

		// An almost-immediate exit is a deterministic config/runtime error;
		// retrying it just burns the budget without changing the outcome.
		if time.Since(start) < 2*time.Second {
			return fmt.Errorf("xray exited immediately (%v), likely a config error: %w", time.Since(start), err)
		}

		// R-1: a process that stayed up long enough counts as stable; isolated
		// crashes after long uptime shouldn't exhaust the retry budget.
		if time.Since(start) > 60*time.Second {
			attempt = 0
		}

		delay := time.Duration(1<<attempt) * time.Second
		attempt++
		slog.Warn("xray crashed", "attempt", attempt, "max_retries", maxRetries, "error", err, "retry_in", delay)

		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil
		}
	}
	return fmt.Errorf("xray crashed %d times, giving up: %w", maxRetries, lastErr)
}

// generation runs one core process: Start, AfterStart, the wait for the
// process to end, AfterStop. exit is how the process ended; a non-nil fatal
// ends the run without a retry.
func (r *Runner) generation(ctx context.Context, hooks RunHooks) (exit, fatal error) {
	// The process runs under genCtx, so cancelling it kills the process.
	genCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := r.Start(genCtx); err != nil {
		return nil, err
	}
	slog.Info("xray started", "pid", r.PID())

	// The only Wait for this process. Its exit ends genCtx, so a setup still
	// waiting on the core's interface gives up rather than times out.
	waited := make(chan error, 1)
	go func() {
		err := r.Wait()
		cancel()
		waited <- err
	}()

	var setupErr error
	if hooks.AfterStart != nil {
		setupErr = hooks.AfterStart(genCtx)
	}
	if setupErr != nil && genCtx.Err() == nil {
		// Setup failed under a live core: stop it and report the setup error.
		cancel()
	} else {
		// The core died or the session ended under the setup; whatever the hook
		// ran into is a symptom of that, and the exit below decides what next.
		setupErr = nil
	}
	exit = <-waited

	if hooks.AfterStop != nil {
		if err := hooks.AfterStop(); err != nil {
			fatal = fmt.Errorf("cleanup after xray failed: %w", err)
		}
	}
	if setupErr != nil {
		return exit, errors.Join(setupErr, fatal)
	}
	return exit, fatal
}
