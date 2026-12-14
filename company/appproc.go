// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package company

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
)

// Gitea owns department app processes directly: there is no root on the
// deploy server, so no systemd units, no per-app OS users, no sudo. An app
// is a child process of this one. See docs/company/app-platform.md.
//
// Everything that changes an app's lifecycle goes through appSupervisor's
// mutex — deploys, start/stop/restart, the watchdog, and startup
// reconciliation alike. Separate paths would race in ways that are very
// hard to reproduce: a restart landing between "current swapped" and
// "health checked", a watchdog kill arriving while an admin's stop is
// already tearing the process down.

// errNoRelease means start was pressed before any deploy ever succeeded —
// a different situation from an app that is broken, and the only one the
// department fixes by deploying rather than by editing code.
// The admin half differs because the admin does not press Deploy Request —
// the department does, and the admin approves it. Telling an operator to do
// the requester's job is worse than telling them nothing.
var errNoRelease = audienceKeyError("company.err.no_release", "company.err.no_release.admin")

// errStartSuperseded is a start that found the app stopped again by the time
// it could act. Not a failure: the later decision stands.
var errStartSuperseded = userKeyError("company.err.start_superseded")

// errStillStopping is a start that waited for a stop in progress and the
// process still had not gone.
var errStillStopping = userKeyError("company.err.still_stopping")

func stopFailedError(pid int) error {
	return audienceKeyError("company.err.stop_failed", "company.err.stop_failed.admin", pid)
}

// stopGracePeriod is how long a process gets to finish in-flight requests
// after SIGTERM before SIGKILL. uvicorn drains on TERM; the point of the wait
// is that a deploy or restart doesn't cut off someone mid-request. A var so a
// test need not wait this long.
var stopGracePeriod = 10 * time.Second

// appWaitDelay bounds how long reaping an app waits, once the app itself has
// exited, for anything it started that still holds its output. A var for the
// same reason.
var appWaitDelay = 2 * time.Second

const (
	// crashRestartLimit is how many times a crashing app is restarted before
	// giving up. Restarting forever would hide a broken deploy behind an app
	// that is technically "up" every few seconds, which is worse than it
	// being visibly down.
	crashRestartLimit = 3
	crashRestartDelay = 5 * time.Second
	// crashStreakReset: an app that ran this long before exiting did not die
	// on start, so its exit begins a new streak rather than extending one
	// from days ago.
	crashStreakReset = 5 * time.Minute

	// maxUnixSocketPath is the smaller of the two platform limits for
	// sun_path — 104 on macOS and the BSDs, 108 on Linux — so a path that
	// fits here fits everywhere this runs.
	maxUnixSocketPath = 104
)

// appPaths is the on-disk layout for one app. Everything lives under
// AppDataPath because that is the one directory this process is guaranteed
// to be able to write without root.
type appPaths struct {
	home     string // .../company-apps/<hash>
	releases string
	current  string // symlink — the atomic switch point
	previous string // symlink — the rollback target
	run      string // the only writable dir bind-mounted into the sandbox
	ctl      string // the platform's inputs to its runners; read-only in the sandbox
	socket   string
	broker   string // the outbound broker's socket, beside the app's
	logs     string
}

func appPathsFor(owner, repo string) appPaths {
	home := filepath.Join(setting.AppDataPath, "company-apps", appKey(owner, repo))
	return appPaths{
		home:     home,
		releases: filepath.Join(home, "releases"),
		current:  filepath.Join(home, "current"),
		previous: filepath.Join(home, "previous"),
		run:      filepath.Join(home, "run"),
		ctl:      filepath.Join(home, "ctl"),
		broker:   filepath.Join(home, "run", "b"+socketToken(owner, repo)+".sock"),
		// Short: sun_path allows 104 bytes and a deep data directory uses most
		// of them (TestSocketPathFitsInSunPath).
		socket: filepath.Join(home, "run", socketToken(owner, repo)+".sock"),
		logs:   filepath.Join(home, "logs"),
	}
}

// socketToken names an app's sockets in a way no other app can guess.
//
// Without a mount namespace every app's socket is on the same filesystem,
// owned by the same user, at a path made of names everyone knows — and
// connecting to a unix socket is not a file open, so the sandbox's file
// rules do not stop it. An app cannot list another app's run directory, so
// a name it cannot derive is one it cannot reach. Keyed by the instance's
// own secret; a deployment without one (tests) falls back to a fixed name.
func socketToken(owner, repo string) string {
	if setting.InternalToken == "" {
		return "0"
	}
	mac := hmac.New(sha256.New, []byte(setting.InternalToken))
	mac.Write([]byte(appKey(owner, repo)))
	return hex.EncodeToString(mac.Sum(nil))[:12]
}

func releaseDir(p appPaths, sha string) string {
	// The SHA comes from git, but it reaches here through a state file and
	// an HTTP handler, so it is hashed rather than trusted as a path
	// component — a "../.." in this position would otherwise escape the app
	// home. Hashing removes the question entirely.
	sum := sha256.Sum256([]byte(sha))
	return filepath.Join(p.releases, hex.EncodeToString(sum[:16]))
}

// appSupervisor owns one app's process. Created lazily and kept for the
// lifetime of the instance — there is one per department app, so the map
// never grows meaningfully.
type appSupervisor struct {
	owner, repo string
	paths       appPaths
	// preview is a copy run for an administrator to look at
	// (company/apppreview.go): it records no state and is never restarted,
	// so a crash of the copy cannot make the platform believe in an app that
	// was never deployed. rootPath is where it is mounted, when not the
	// app's own place.
	preview  bool
	rootPath string

	// mu guards everything below and is held across whole lifecycle
	// transitions, not just field writes. That is the point: a stop must not
	// interleave with a deploy's symlink swap.
	// deployMu serializes whole deploys for this app. Separate from mu
	// because a deploy holds it for minutes (pip install) while mu must stay
	// available for the start/stop steps the deploy itself performs.
	deployMu sync.Mutex

	mu       sync.Mutex
	cmd      *exec.Cmd
	stopping bool // set while an intentional stop is in progress, so the
	// process-exit watcher doesn't treat it as a crash
	crashes   int
	envVer    int64 // the env version this process was started with
	startedAt time.Time
}

var (
	supervisorsMu sync.Mutex
	supervisors   = map[string]*appSupervisor{}
)

// supervisorFor returns the supervisor for one app, creating it on first
// use. Only the map access is globally locked; per-app work happens under
// that app's own mutex, so one slow deploy can't block every other app.
func supervisorFor(owner, repo string) *appSupervisor {
	key := appKey(owner, repo)
	supervisorsMu.Lock()
	defer supervisorsMu.Unlock()
	s, ok := supervisors[key]
	if !ok {
		s = &appSupervisor{owner: owner, repo: repo, paths: appPathsFor(owner, repo)}
		supervisors[key] = s
	}
	return s
}

// lookupSupervisor returns an app's supervisor only if one exists. Unlike
// supervisorFor it never creates one, so a request for an invented app name
// cannot grow the map — that path is reachable from a URL.
func lookupSupervisor(owner, repo string) *appSupervisor {
	supervisorsMu.Lock()
	defer supervisorsMu.Unlock()
	return supervisors[appKey(owner, repo)]
}

// pid returns the running process id, or 0.
func (s *appSupervisor) pid() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd == nil || s.cmd.Process == nil {
		return 0
	}
	return s.cmd.Process.Pid
}

// IsAppRunning reports whether the app currently has a live process. Used by
// the proxy to answer "app not running" without touching state files.
func IsAppRunning(owner, repo string) bool {
	s := lookupSupervisor(owner, repo)
	return s != nil && s.pid() != 0
}

// AppSocketPath is where the proxy connects. Exposed so the proxy doesn't
// have to know the directory layout.
func AppSocketPath(owner, repo string) string { return appPathsFor(owner, repo).socket }

// buildEnv constructs the child's environment explicitly.
//
// This does NOT inherit Gitea's environment, and that is the whole point:
// exec.Cmd with a nil Env passes the parent's environment through, so a
// Gitea started with database credentials or SECRET_KEY in its environment
// would hand them to every department app. The sandbox blocks the files;
// this blocks the other half. See docs/company/app-platform-impl.md §5.
func buildEnv(p appPaths, rootPath, dataDir string, appEnv map[string]string, brokerOn bool) []string {
	home, tmp := appHomeAndTmp(p)
	env := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		// Private, per-app, and inside the one directory the app may write.
		// Never /tmp: without a mount namespace that is shared with every
		// other app on the host.
		"HOME=" + home,
		"TMPDIR=" + tmp,
		"LANG=C.UTF-8",
		"PYTHONDONTWRITEBYTECODE=1", // the release tree is read-only in the sandbox
		"PYTHONUNBUFFERED=1",        // otherwise logs arrive in 4KB bursts, or not at all on a crash
		"SOCKET=" + appSocketForProcess(p),
		"ROOT_PATH=" + rootPath,
	}
	if inSandbox := appDataDirForProcess(dataDir); inSandbox != "" {
		// The app never writes a path of its own: DB_PATH is the contract, so
		// the same code works under bubblewrap, under Landlock and on a
		// developer's machine, where this directory has three different names.
		env = append(env,
			"DATA_DIR="+inSandbox,
			"DB_PATH="+filepath.Join(inSandbox, appDataDBName))
	}
	if brokerOn {
		// Where the app reaches the outside world, when it may at all. Under
		// the sandbox this is the corresponding path inside the mount; the
		// run directory is the one thing bind-mounted read-write either way.
		env = append(env, "BROKER_SOCKET="+filepath.Join(filepath.Dir(appSocketForProcess(p)), filepath.Base(p.broker)))
		// Only bubblewrap leaves the app with no network of its own, so only
		// there does the shim send its TCP through the broker.
		if mode, _ := sandboxMode(); mode == SandboxBubblewrap {
			env = append(env, brokerTCPEnv+"=1")
		}
	}
	for k, v := range appEnv {
		// Names are validated on the way in (see envstore.go); this is a
		// second, cheap guard so a value that somehow got stored can't
		// redefine what the platform just set.
		if isReservedEnvName(k) {
			continue
		}
		env = append(env, k+"="+v)
	}
	// For the cgroup wrapper only; it takes them away again before the app
	// runs (company/cgroup.go).
	if cgroupActive() {
		env = append(env, sessionBusEnv()...)
	}
	return env
}

// startLocked launches the app. Caller holds s.mu.
func (s *appSupervisor) startLocked(settings AppSettings, appEnv map[string]string, envVer int64, dataDir string) error {
	if s.cmd != nil && s.stopping {
		// A stop still waiting for its process: starting now would take the
		// dying process for a live one and start nothing.
		s.waitReaped(s.cmd)
	}
	if s.cmd != nil && s.cmd.Process != nil {
		if s.stopping {
			return errStillStopping
		}
		return nil // already running
	}
	// Against what is recorded now, under the lock: every stop records its
	// intent before it begins, so a start that raced one stands down here
	// rather than bringing back an app someone has just stopped.
	if !s.preview && LoadAppState(s.owner, s.repo).Desired == AppStateStopped {
		return errStartSuperseded // a preview has no record, and no stop to respect
	}
	target, err := os.Readlink(s.paths.current)
	if err != nil {
		// Deliberately not wrapped: the underlying error carries an absolute
		// path inside Gitea's data directory, and this message reaches a
		// department's screen.
		return errNoRelease
	}
	// The app contract is a fixed convention, not a config file, so its
	// entry file is the one thing we can and must check up front — otherwise
	// the failure surfaces as an opaque uvicorn traceback.
	runtime, staticRoot := releaseRuntime(target)
	entry := "main.py"
	if runtime == RuntimeStatic {
		entry = path.Join(staticRoot, "index.html")
	}
	if _, err := os.Stat(filepath.Join(target, "app", filepath.FromSlash(entry))); err != nil {
		return userKeyError("company.err.no_main_py")
	}

	if err := os.MkdirAll(s.paths.run, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(s.paths.logs, 0o700); err != nil {
		return err
	}
	// HOME and TMPDIR point here; pip, matplotlib and plenty of libraries
	// write caches on import and fail confusingly if the directory is absent.
	for _, dir := range []string{filepath.Join(s.paths.run, "home"), filepath.Join(s.paths.run, "tmp")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	// Checked here rather than left to the app: uvicorn reports this as
	// "OSError: AF_UNIX path too long" from deep inside asyncio, which says
	// nothing about which path or what the limit is.
	if len(s.paths.socket) >= maxUnixSocketPath {
		return audienceKeyError("company.err.socket_too_long", "company.err.socket_too_long.admin",
			len(s.paths.socket), maxUnixSocketPath, s.paths.socket)
	}

	// A socket left behind by a process that died without cleaning up makes
	// bind() fail with "address already in use", so it has to go. But
	// "nothing of ours is running" is not the same as "nothing is running":
	// a hard kill of Gitea leaves the app orphaned and still serving, and
	// deleting the socket underneath it would take a working app off the air
	// without anything saying so, then start a second copy beside it.
	//
	// So the socket is asked first. Something answering means the old process
	// is alive, and refusing is the only safe move — an operator can see that
	// and kill it, which is recoverable, while two live copies writing to one
	// app's files is not.
	// Whatever is at the socket's path that is not a socket — a link the app
	// planted, pointing at another app's — is removed before it is probed,
	// or the probe would answer through the link and refuse to start forever.
	if fi, err := os.Lstat(s.paths.socket); err == nil && fi.Mode()&os.ModeSocket == 0 {
		log.Warn("company: %s/%s: %s is not a socket; removing it", s.owner, s.repo, s.paths.socket)
		_ = os.RemoveAll(s.paths.socket)
	}
	if socketInUse(s.paths.socket) {
		return audienceKeyError("company.err.already_running", "company.err.already_running.admin", s.paths.socket)
	}
	if err := os.Remove(s.paths.socket); err != nil && !os.IsNotExist(err) {
		log.Warn("company: %s/%s: could not remove stale socket: %v", s.owner, s.repo, err)
	}
	// Nothing of the app is running, so nothing needs what is in its temporary
	// directory — and a process that was killed never deleted its own files.
	// Best-effort: something left behind that cannot be deleted must not keep
	// the app down.
	tmp := filepath.Join(s.paths.run, "tmp")
	if err := os.RemoveAll(tmp); err != nil {
		log.Warn("company: %s/%s: could not clear the temporary directory: %v", s.owner, s.repo, err)
	}
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return err
	}

	if settings.Network.Mode == NetworkNone && freeOutboundGrantor(context.Background()) != nil {
		settings.Network.Mode = NetworkBroker // the broker lets anything through and records it
	}
	rootPath := s.rootPath
	if rootPath == "" {
		rootPath = "/apps/" + s.owner + "/" + s.repo
	}
	cmd, err := buildAppCommand(target, s.paths, settings, rootPath, dataDir)
	if err != nil {
		return err
	}
	// A virtualenv is not relocatable: its console scripts name the
	// interpreter by absolute path, so a moved one execs into nothing and
	// reports "no such file or directory" about a file that plainly exists.
	// Saying so here beats letting that reach anybody.
	if _, statErr := os.Stat(cmd.Path); statErr != nil {
		return audienceKeyError("company.err.venv_broken", "company.err.venv_broken.admin", cmd.Path)
	}
	if runtime == RuntimePython {
		if err := installPlatformShim(filepath.Join(target, ".venv")); err != nil {
			return err
		}
	}
	brokerOn := settings.Network.Mode == NetworkBroker || settings.Network.Mode == NetworkOpen
	if brokerOn {
		// Before the app, so its first request cannot race the listener. A
		// broker that failed to start fails the start: an app approved for
		// outbound access whose calls all mysteriously refuse is worse than
		// one that did not come up.
		if err := startBroker(s.owner, s.repo, s.paths); err != nil {
			return err
		}
	}
	cmd.Env = buildEnv(s.paths, rootPath, dataDir, appEnv, brokerOn)
	cmd.Dir = filepath.Join(target, "app")
	cmd.Env = append(cmd.Env, platformShimEnv+"="+appCodeDirForProcess(cmd.Dir))

	logFile, err := openAppLog(s.paths.logs)
	if err != nil {
		return err
	}
	// Through a writer rather than straight to the file, so every line is
	// stamped with when it arrived (company/applogtime.go).
	stamped := newTimestampWriter(logFile)
	if fi, err := logFile.Stat(); err == nil {
		stamped.size = fi.Size()
	}
	stamped.limit = appLogMaxBytes
	stamped.reopen = func() (io.WriteCloser, int64, error) {
		f, err := openAppLog(s.paths.logs) // rotates, since the file is over the cap
		if err != nil {
			return nil, 0, err
		}
		size := int64(0)
		if fi, err := f.Stat(); err == nil {
			size = fi.Size()
		}
		return f, size, nil
	}
	setAppProcessAttrs(cmd, stamped)

	if err := cmd.Start(); err != nil {
		_ = stamped.Close()
		return err
	}
	s.cmd = cmd
	s.stopping = false
	s.envVer = envVer
	s.startedAt = time.Now()
	// Best-effort, and after start because both need a live pid: keep the app
	// behind Gitea for CPU, and ahead of it for the OOM killer.
	deprioritizeAndProtect(cmd.Process.Pid)

	go s.watchExit(cmd, stamped)
	return nil
}

// setAppProcessAttrs is how every app process is run.
func setAppProcessAttrs(cmd *exec.Cmd, output io.Writer) {
	// Its own process group so a stop reaches everything the app spawned,
	// not just the process we launched. (Inside a sandbox with a PID
	// namespace this is belt-and-braces — killing the namespace's PID 1
	// takes the rest with it — but the dev path has no namespace.)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = output, output
	// Output goes through a pipe, and Wait waits for every holder of it — so
	// a child the app started would otherwise keep Wait, and with it the
	// supervisor, believing a dead app is alive.
	cmd.WaitDelay = appWaitDelay
}

// watchExit reaps the child and decides whether its death was expected.
//
// Deliberately not holding s.mu while waiting — Wait blocks for the life of
// the process, and holding the lock would deadlock every other operation on
// this app.
func (s *appSupervisor) watchExit(cmd *exec.Cmd, logFile io.Closer) {
	err := cmd.Wait()
	// The app is gone but what it started may not be — the kernel's OOM
	// killer, for one, takes a single process — and a leftover still holding
	// the app's socket makes every later start refuse as "already running".
	// A group's id is not reissued while any member remains, so this reaches
	// only what is left of the app.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	// Closing the stamping writer flushes a trailing partial line, which on a
	// crash is usually the last thing the app managed to say.
	_ = logFile.Close()

	s.mu.Lock()
	if s.cmd != cmd {
		s.mu.Unlock()
		return // superseded by a newer process; this exit is not about us
	}
	s.cmd = nil
	intentional := s.stopping
	if time.Since(s.startedAt) >= crashStreakReset {
		s.crashes = 0
	}
	s.crashes++
	crashes := s.crashes
	s.mu.Unlock()

	if intentional {
		s.mu.Lock()
		s.crashes = 0
		s.mu.Unlock()
		return
	}
	if s.preview {
		log.Warn("company: preview %s/%s exited: %v", s.owner, s.repo, err)
		return // an administrator rebuilds it; nothing is recorded
	}

	log.Warn("company: %s/%s exited unexpectedly (attempt %d): %v", s.owner, s.repo, crashes, err)
	if crashes >= crashRestartLimit {
		// Giving up is the honest outcome: an app that dies every few
		// seconds is not "up", and restarting forever would keep the badge
		// flickering green while nothing works.
		_ = MutateAppState(s.owner, s.repo, func(st *AppState) bool {
			st.Actual = AppStateFailed
			st.FailedAt = time.Now().Unix()
			st.Reason = ReasonCrashLoop
			st.Message = fmt.Sprintf("the app exited %d times in a row; automatic restart stopped", crashes)
			st.UserMessage = ""
			st.PID = 0
			st.AppendHistory(AppHistoryEntry{Status: AppStateFailed, Reason: ReasonCrashLoop})
			return true
		})
		return
	}

	time.Sleep(crashRestartDelay)
	if st := LoadAppState(s.owner, s.repo); st.Desired == AppStateRunning {
		pid, err := s.startProcess(false)
		switch {
		case errors.Is(err, errStartSuperseded):
		case err != nil:
			log.Error("company: %s/%s: restart after crash failed: %v", s.owner, s.repo, err)
		default:
			_ = s.recordStarted(pid)
		}
	}
}

// stopLocked terminates the process group: SIGTERM, then SIGKILL after the
// grace period. Caller holds s.mu.
//
// An error means the process outlived even SIGKILL — stuck in the kernel,
// usually on I/O — and is still there. Callers must not act as though it
// had gone: starting beside it, or deleting the files it runs from.
func (s *appSupervisor) stopLocked() error {
	if s.cmd == nil || s.cmd.Process == nil {
		return nil
	}
	s.stopping = true
	stopBroker(s.owner, s.repo) // its lifetime is the app's
	pid := s.cmd.Process.Pid
	// Negative pid = the whole process group.
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
		_ = s.cmd.Process.Signal(syscall.SIGTERM) // group may not exist on some platforms
	}

	cmd := s.cmd
	s.waitReaped(cmd)
	if s.cmd == cmd && cmd.Process != nil {
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
			_ = cmd.Process.Kill()
		}
		// Until watchExit reaps it, s.cmd still names the killed process, and
		// the start in a restart would take it for a live one and start
		// nothing — leaving the app down with its state saying running.
		s.waitReaped(cmd)
		if s.cmd == cmd {
			return stopFailedError(pid)
		}
	}
	return nil
}

// waitReaped waits up to stopGracePeriod for watchExit to record cmd's exit.
// Caller holds s.mu; it is released while waiting so watchExit can take it.
func (s *appSupervisor) waitReaped(cmd *exec.Cmd) {
	s.mu.Unlock()
	defer s.mu.Lock()
	for range int(stopGracePeriod / (200 * time.Millisecond)) {
		time.Sleep(200 * time.Millisecond)
		s.mu.Lock()
		gone := s.cmd != cmd
		s.mu.Unlock()
		if gone {
			return
		}
	}
}

// Start brings the app up and records it as running.
//
// A deploy uses startProcess instead: it must not let the state say "running"
// until the health check has passed, or a release that never answers would
// show the department a green badge for the whole check window and only then
// flip to failed.
func (s *appSupervisor) Start() error {
	if err := claimRunning(s.owner, s.repo); err != nil {
		return err
	}
	pid, err := s.startProcess(true)
	if err != nil {
		return err
	}
	return s.recordStarted(pid)
}

// claimRunning records that the app is wanted running before anything is
// done about it, so a stop landing meanwhile records the later decision and
// wins (startLocked). A suspension is not a race to win: an admin lifts it.
func claimRunning(owner, repo string) error {
	suspended := false
	if err := MutateAppState(owner, repo, func(st *AppState) bool {
		if suspended = st.Actual == AppStateSuspended; suspended {
			return false
		}
		st.Desired = AppStateRunning
		return true
	}); err != nil {
		return err
	}
	if suspended {
		return userKeyError("company.err.suspended_dept")
	}
	return nil
}

// recordStarted declares a started process running — unless the app was
// stopped again before this could be written, when the stop's record stands.
func (s *appSupervisor) recordStarted(pid int) error {
	s.mu.Lock()
	envVer := s.envVer
	s.mu.Unlock()

	return MutateAppState(s.owner, s.repo, func(st *AppState) bool {
		if st.Desired == AppStateStopped {
			return false
		}
		st.Actual = AppStateRunning
		// Also heals a state file written before this field existed.
		st.HasRelease = true
		st.Sandboxed, _ = SandboxStatus()
		st.PID = pid
		st.StartedAt = time.Now().Unix()
		st.EnvVersionRunning = envVer
		st.Reason, st.Message, st.UserMessage = "", "", ""
		st.FailedAt = 0
		return true
	})
}

// startProcess launches the app and returns its pid. It records failures —
// those are unambiguous — but leaves success for the caller to declare.
//
// freshAttempt distinguishes a start someone asked for from one the crash
// watcher is retrying. Resetting the counter on every start meant the
// watcher's own restart cleared the tally it had just incremented, so
// crashRestartLimit was never reached: an app that died immediately was
// respawned every five seconds forever while its state still read "running".
func (s *appSupervisor) startProcess(freshAttempt bool) (int, error) {
	settings := SettingsFor(s.owner, s.repo)
	if !settings.IsEnabled() {
		return 0, audienceKeyError("company.err.disabled", "company.err.disabled.admin")
	}
	appEnv, envVer, err := LoadAppEnv(s.owner, s.repo)
	if err != nil {
		// fail-closed: starting with missing secrets would produce a
		// confusing runtime error instead of a clear one here.
		_ = MutateAppState(s.owner, s.repo, func(st *AppState) bool {
			st.Actual = AppStateFailed
			st.FailedAt = time.Now().Unix()
			st.Reason = ReasonSecretError
			st.Message = "environment variables could not be decrypted: " + err.Error()
			st.UserMessage = "" // DepartmentCause has the sentence for this one
			return true
		})
		return 0, err
	}

	// Resolved before the lock: it is a database query, and s.mu is held
	// across whole lifecycle transitions that everything else waits on.
	dataDir, err := appDataForStart(s.owner, s.repo)
	if err != nil {
		return 0, err
	}

	s.mu.Lock()
	if freshAttempt {
		s.crashes = 0
	}
	startErr := s.startLocked(settings, appEnv, envVer, dataDir)
	pid := 0
	if s.cmd != nil && s.cmd.Process != nil {
		pid = s.cmd.Process.Pid
	}
	s.mu.Unlock()

	if errors.Is(startErr, errStartSuperseded) || errors.Is(startErr, errStillStopping) {
		return 0, startErr // about another action in flight, not about the app
	}
	if startErr != nil {
		reason := ReasonContractViolation
		if errors.Is(startErr, errNoRelease) {
			reason = ReasonNoRelease
		}
		// Message keeps the real error for an admin; UserMessage takes it
		// only if it was written for a department in the first place.
		userMsg, _ := userMessage(startErr)
		_ = MutateAppState(s.owner, s.repo, func(st *AppState) bool {
			// A failed start must not erase why the last deploy failed.
			// "There is no release to run" is a consequence of that failure,
			// not a separate problem, and it is the one message that tells
			// nobody what to fix — so pressing start on an app whose build
			// broke would otherwise replace "openpyxl could not be
			// installed" with a sentence carrying no next step.
			if reason == ReasonNoRelease && st.Actual == AppStateFailed && st.Reason != "" {
				return false
			}
			st.Actual = AppStateFailed
			st.FailedAt = time.Now().Unix()
			st.Reason = reason
			// AdminError, not Error(): a userError's Error() is its *staff*
			// sentence, so this field was showing an administrator the
			// department's wording under a heading that said "raw".
			st.Message = AdminError(startErr)
			st.UserMessage = userMsg
			st.PID = 0
			return true
		})
		return 0, startErr
	}
	return pid, nil
}

// Stop takes the app down and records that this was deliberate, so startup
// reconciliation won't bring it back.
//
// The intent is written first. The lock is released while the process winds
// down, and a start that gets in then — a restart, the crash watcher, a
// deploy — has to find the decision already recorded (startLocked).
func (s *appSupervisor) Stop(actor, newActual, reason string) error {
	if err := MutateAppState(s.owner, s.repo, func(st *AppState) bool {
		st.Desired = AppStateStopped
		return true
	}); err != nil {
		return err
	}
	s.mu.Lock()
	stopErr := s.stopLocked()
	s.mu.Unlock()

	if err := MutateAppState(s.owner, s.repo, func(st *AppState) bool {
		st.Desired = AppStateStopped
		st.Actual = newActual
		st.PID = 0
		st.Reason = reason
		st.Health = AppHealth{State: "unknown"}
		st.AppendHistory(AppHistoryEntry{Status: newActual, Actor: actor, Reason: reason})
		return true
	}); err != nil {
		return err
	}
	// Recorded as stopped all the same: it has been sent SIGKILL and goes
	// the moment the kernel lets it, and nothing will start it again.
	return stopErr
}

// Restart is a stop and a start that someone asked for, so it claims the
// app running first: a stop pressed during it is the later decision.
func (s *appSupervisor) Restart() error {
	if err := claimRunning(s.owner, s.repo); err != nil {
		return err
	}
	s.mu.Lock()
	err := s.stopLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.Start()
}

// bounce restarts the app on the platform's own initiative. Unlike Restart
// it claims nothing, so a stop someone pressed meanwhile stands.
func (s *appSupervisor) bounce() error {
	s.mu.Lock()
	err := s.stopLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	pid, err := s.startProcess(true)
	if err != nil {
		return err
	}
	return s.recordStarted(pid)
}

// StartApp / StopApp / RestartApp are the package-level entry points used by
// handlers. They deliberately go through CanTransition first: the
// stopped/suspended distinction is what makes an admin's protective stop
// mean anything (docs/company/app-platform.md).
func StartApp(owner, repo string) error {
	st := LoadAppState(owner, repo)
	if ok, why := st.CanTransition("start", false); !ok {
		return userKeyError(why)
	}
	return supervisorFor(owner, repo).Start()
}

func StopApp(owner, repo, actor string, isAdmin bool) error {
	st := LoadAppState(owner, repo)
	if ok, why := st.CanTransition("stop", isAdmin); !ok {
		return userKeyError(why)
	}
	return supervisorFor(owner, repo).Stop(actor, AppStateStopped, "")
}

func RestartApp(owner, repo string, isAdmin bool) error {
	st := LoadAppState(owner, repo)
	if ok, why := st.CanTransition("restart", isAdmin); !ok {
		return userKeyError(why)
	}
	return supervisorFor(owner, repo).Restart()
}

// SuspendApp is the admin's protective stop. The department cannot undo it —
// that is the difference from Stop, and without it an admin who stops an app
// for eating the machine would simply be restarted by the department.
func SuspendApp(owner, repo, actor, reason string) error {
	st := LoadAppState(owner, repo)
	if ok, why := st.CanTransition("suspend", true); !ok {
		return userKeyError(why)
	}
	if reason == "" {
		// The department only sees "an administrator stopped this app"; the
		// reason is the only thing that tells them what to do next.
		reason = "stopped by an administrator"
	}
	if err := supervisorFor(owner, repo).Stop(actor, AppStateSuspended, ReasonSuspended); err != nil {
		return err
	}
	// The admin's words are the only thing that tells the department what to
	// do next. As the code they went into the reason field, matched nothing,
	// and the department read "the app is not running, contact an
	// administrator".
	return MutateAppState(owner, repo, func(st *AppState) bool {
		st.Message, st.UserMessage = reason, reason
		return true
	})
}

func ResumeApp(owner, repo, actor string) error {
	st := LoadAppState(owner, repo)
	if ok, why := st.CanTransition("resume", true); !ok {
		return userKeyError(why)
	}
	if err := MutateAppState(owner, repo, func(s *AppState) bool {
		s.Actual = AppStateStopped
		s.Reason, s.Message = "", ""
		s.AppendHistory(AppHistoryEntry{Status: AppStateStopped, Actor: actor, Reason: "resumed"})
		return true
	}); err != nil {
		return err
	}
	return supervisorFor(owner, repo).Start()
}

// ReconcileApps brings running processes back in line with recorded intent
// after a Gitea restart. Called once at startup.
//
// It honours `desired`, not `actual`: an app a department deliberately
// switched off must stay off. Reviving everything that was running when
// Gitea last stopped would silently undo their decision.
func ReconcileApps() {
	for _, st := range ListAppStates() {
		owner, repo := st.Owner, st.Repo
		// Anything of this app's still running was started by a previous
		// Gitea and answers on the socket the new process needs.
		reapOrphans(owner, repo)
		// The symlink decides what starts, so the record has to agree with it
		// before anything reads the record — a state left over from before a
		// rollback would otherwise name the failed commit forever.
		_ = MutateAppState(owner, repo, func(s *AppState) bool {
			before := s.SHA
			adoptCurrentReleaseSHA(s, owner, repo)
			return s.SHA != before
		})
		interrupted := interruptedDeploy(st)
		wantRunning := st.Desired == AppStateRunning && st.Actual != AppStateSuspended
		if interrupted == "" && !wantRunning {
			continue
		}
		go func() {
			if wantRunning {
				if err := supervisorFor(owner, repo).Start(); err != nil {
					log.Error("company: reconcile %s/%s: %v", owner, repo, err)
				}
			}
			if interrupted != "" {
				log.Warn("company: %s/%s: a deploy of %s was cut short by a restart; running it again",
					owner, repo, util.TruncateRunes(interrupted, 12))
				QueueDeploy(owner, repo, interrupted, st.PRID)
			}
		}()
	}
}

// interruptedDeploy is the commit a deploy was working on when Gitea
// stopped, or "". The queue lives in memory, so nothing else would finish
// it: the app kept its old version while its record said a deploy was on
// the way — and refused another, as one already in flight.
func interruptedDeploy(st *AppState) string {
	switch st.Actual {
	case AppStateQueued, AppStateBuilding, AppStateActivating:
	default:
		return ""
	}
	for _, h := range st.History {
		if h.Status == AppStateQueued && h.SHA != "" {
			return h.SHA
		}
	}
	return st.SHA
}

// StopAllApps takes every app down as Gitea exits, once the web server has
// drained, so requests proxied to an app finish first. Called from the end of
// cmd/web.go rather than registered with the graceful manager: a SIGTERM
// cancels the manager's parent context, and the process is gone before any
// terminate hook runs.
//
// Without it an app outlived Gitea: nothing watched its memory or its health
// until the next start, which then killed it with no chance to finish what it
// was doing. The recorded intent is left alone, so startup brings back what
// was running.
func StopAllApps() {
	supervisorsMu.Lock()
	all := slices.Collect(maps.Values(supervisors))
	supervisorsMu.Unlock()
	var wg sync.WaitGroup
	for _, s := range all {
		wg.Go(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := s.stopLocked(); err != nil {
				log.Error("company: %s/%s did not stop with Gitea: %s", s.owner, s.repo, AdminError(err))
			}
		})
	}
	wg.Wait()
}

// openAppLog opens the app's log file, rotating it first if it has grown
// past the size cap. Rotation is by rename so an open file handle in the
// previous process keeps writing to the rotated file rather than failing.
func openAppLog(dir string) (*os.File, error) {
	return openRotatingLog(dir, appLogName)
}

// appLogName and buildLogName are the two streams an app produces: what it
// printed while running, and what its deploys printed while building it.
const (
	appLogName   = "app.log"
	buildLogName = "build.log"
)

// openRotatingLog opens one of them, rotating first if it has grown past the
// size cap. Rotation is by rename so an open handle in another process keeps
// writing to the rotated file rather than failing.
// appLogMaxBytes is the size at which a log file is rotated.
const appLogMaxBytes = 10 << 20

func openRotatingLog(dir, name string) (*os.File, error) {
	const keep = 5
	file := filepath.Join(dir, name)
	if fi, err := os.Stat(file); err == nil && fi.Size() >= appLogMaxBytes {
		for i := keep - 1; i >= 1; i-- {
			_ = os.Rename(fmt.Sprintf("%s.%d", file, i), fmt.Sprintf("%s.%d", file, i+1))
		}
		_ = os.Rename(file, file+".1")
	}
	return os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
}

// isReservedEnvName rejects names that would either break the app or hand
// it a way out of the sandbox. LD_PRELOAD is the dangerous one: it injects
// an arbitrary shared library into the process.
func isReservedEnvName(name string) bool {
	upper := strings.ToUpper(name)
	if strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "PYTHON") {
		return true
	}
	switch upper {
	case "PATH", "HOME", "LANG", "SOCKET", "ROOT_PATH", "IFS", "SHELL", "TMPDIR", "DATA_DIR", "DB_PATH", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", platformShimEnv, brokerTCPEnv:
		return true
	}
	return false
}

// socketInUse reports whether something is listening on the app's socket.
//
// A connect, not a stat: the file existing proves nothing — it outlives the
// process that made it, which is the whole reason it has to be cleaned up.
// Only a connection that succeeds means a live listener.
func socketInUse(socket string) bool {
	conn, err := net.DialTimeout("unix", socket, socketProbeTimeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// errSocketReplaced is what dialing an app finds when the file at its socket
// path is not the socket it bound — a link the app put there, to somewhere
// the platform would otherwise connect on its behalf.
var errSocketReplaced = errors.New("the app's socket has been replaced with something that is not its socket")

// dialAppSocket connects to an app's socket, and only to a socket.
func dialAppSocket(ctx context.Context, socket string) (net.Conn, error) {
	if fi, err := os.Lstat(socket); err != nil || fi.Mode()&os.ModeSocket == 0 {
		return nil, errSocketReplaced
	}
	return (&net.Dialer{}).DialContext(ctx, "unix", socket)
}

// socketProbeTimeout is short on purpose: this is on the start path, and a
// local unix socket either accepts immediately or is not there.
const socketProbeTimeout = 200 * time.Millisecond

// stableFor reports whether the process started for this deploy is still the
// one running after d.
//
// The health check proves an app answered three times a second apart. It does
// not prove the app that answered is still alive: one that crashes on its
// first real request, or a few seconds after boot, restarts fast enough to
// answer the probe every time. The badge then reads "running" over an app
// that is dying in a loop, and the release is activated.
//
// Compared by process identity rather than by a crash counter, because the
// counter is reset by an intentional stop and a supervisor that has since
// been handed a different process is exactly the case being caught.
func (s *appSupervisor) stableFor(pid int, d time.Duration) bool {
	time.Sleep(d)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cmd != nil && s.cmd.Process != nil && s.cmd.Process.Pid == pid
}

// reapOrphans kills app processes left over from a previous Gitea.
//
// On the deploy server bwrap's --die-with-parent ties an app's life to
// Gitea's, but the dev path has no namespace and a Gitea that dies hard
// leaves its apps running as orphans. The next start then finds the socket
// answering and refuses — correctly, but with nothing anyone can do about it
// from the UI, and every restart cycle stacks another orphan behind the
// first.
//
// At startup no app has been started yet, so anything found is by
// definition not ours to keep. SIGKILL to the group rather than a graceful
// TERM: these are processes whose supervisor is gone, and there is nobody to
// watch a grace period for them.
func reapOrphans(owner, repo string) {
	p := appPathsFor(owner, repo)
	pids := orphanPIDs(p)
	for _, pid := range pids {
		log.Warn("company: killing orphaned app process %d for %s/%s (left by a previous Gitea)", pid, owner, repo)
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	if len(pids) == 0 {
		return
	}
	// SIGKILL is not synchronous: the reconcile that follows probes the
	// socket, and a corpse that has not released it yet reads as "already
	// running" — which is the exact refusal this reaper exists to prevent.
	for range 20 {
		if !socketInUse(p.socket) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	log.Warn("company: %s/%s: the orphan's socket is still answering after a kill", owner, repo)
}

// orphanPIDs finds processes an earlier Gitea started for this app, by what
// only they carry: the release tree or the socket on the command line, or —
// for what the app started itself, whose command line can be anything, and
// which can hold the socket all the same — the socket in the environment
// every child inherits. The app's directory alone is not enough: an
// administrator's `tail -f` on its log was killed along with the rest.
func orphanPIDs(p appPaths) []int {
	var pids []int
	if out, err := exec.Command("ps", "-axo", "pid=,command=").Output(); err == nil {
		for line := range strings.SplitSeq(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 || !orphanCommandLine(p, line) {
				continue
			}
			if pid, err := strconv.Atoi(fields[0]); err == nil && pid != os.Getpid() {
				pids = append(pids, pid)
			}
		}
	}
	// Linux; elsewhere there is no /proc and this finds nothing. Under
	// bubblewrap the variable names the in-sandbox path and never matches,
	// which is fine: there the app dies with its parent.
	marker := []byte("SOCKET=" + p.socket + "\x00")
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() || slices.Contains(pids, pid) {
			continue
		}
		env, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
		if err == nil && (bytes.HasPrefix(env, marker) || bytes.Contains(env, append([]byte{0}, marker...))) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func orphanCommandLine(p appPaths, line string) bool {
	return strings.Contains(line, p.releases+string(os.PathSeparator)) || strings.Contains(line, p.socket)
}
