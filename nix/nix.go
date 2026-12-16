package nix

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/nomad/helper/pluginutils/hclutils"
)

const (
	nixProfileAttemptPrefix  = ".nix-profile-attempt-"
	nixProfileCommitLockFile = ".nix-profile.lock"
	nixAttemptLockFile       = ".lock"

	maxNixStderrLineBytes    = 1024 * 1024
	maxCapturedErrorBytes    = 4096 // summarizeNixErrors caps output at 2000 bytes
	maxPendingMsgBytes       = 64 * 1024
	maxLoggedLineBytes       = 4096
	maxRequisitesStderrBytes = 64 * 1024
	maxNixVersionOutputBytes = 4 * 1024
)

var (
	ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

	// Configurable timings and hooks for deterministic tests.
	nixCancelGracePeriod      = 500 * time.Millisecond
	nixPostKillPipeDrainGrace = 200 * time.Millisecond
	commitLockPollInterval    = 10 * time.Millisecond
	nixVersionTimeout         = 5 * time.Second

	atomicSymlinkCounter atomic.Uint64

	nixCommand = func(args ...string) *exec.Cmd {
		return exec.Command("nix", args...)
	}

	killProcessGroupFn = func(pid int, sig syscall.Signal) error {
		return syscall.Kill(-pid, sig)
	}

	waitNixCmdFn = func(cmd *exec.Cmd) error {
		return cmd.Wait()
	}

	waitLeaderExitNoReapFn = waitLeaderExitNoReap

	resolveProfileLinkFn = resolveProfileLink

	errProfileLinkNotSymlink = errors.New("profile link is not a symlink")

	wrapNixStderrPipe = func(r io.ReadCloser) io.ReadCloser {
		return r
	}

	// Optional test hook invoked when acquireCommitLock observes contention.
	onCommitLockContended func()
)

// NixOptions holds optional nix CLI flags for remote builders and substituters.
type NixOptions struct {
	Builders               []string
	ExtraSubstituters      []string
	ExtraTrustedPublicKeys []string
	PostBuildHook          string
	NetrcFile              string
}

func (o *NixOptions) Args() []string {
	if o == nil {
		return nil
	}
	var args []string
	if len(o.Builders) > 0 {
		args = append(args, "--builders", strings.Join(o.Builders, " ; "))
	}
	if len(o.ExtraSubstituters) > 0 {
		args = append(args, "--extra-substituters", strings.Join(o.ExtraSubstituters, " "))
	}
	if len(o.ExtraTrustedPublicKeys) > 0 {
		args = append(args, "--extra-trusted-public-keys", strings.Join(o.ExtraTrustedPublicKeys, " "))
	}
	if o.PostBuildHook != "" {
		args = append(args, "--post-build-hook", o.PostBuildHook)
	}
	if o.NetrcFile != "" {
		args = append(args, "--netrc-file", o.NetrcFile)
	}
	return args
}

// ProgressFunc is called with human-readable progress messages during nix operations.
type ProgressFunc func(message string)

// nixAction represents a parsed nix internal-json log event.
type nixAction struct {
	Action string          `json:"action"`
	ID     uint64          `json:"id,omitempty"`
	Level  int             `json:"level,omitempty"`
	Type   int             `json:"type,omitempty"`
	Text   string          `json:"text,omitempty"`
	Msg    string          `json:"msg,omitempty"`
	Fields json.RawMessage `json:"fields,omitempty"`
}

// Nix activity type constants (from nix logging.hh).
const (
	actCopyPath      = 100
	actFileTransfer  = 101
	actCopyPaths     = 103
	actBuilds        = 104
	actBuild         = 105
	actSubstitute    = 108
	actPostBuildHook = 110
	actFetchTree     = 112
)

// Nix result type constants.
const (
	resBuildLogLine = 101
	resSetPhase     = 104
)

// NixPrepResult holds the results of preparing Nix packages for a task.
type NixPrepResult struct {
	// ProfilePath is the resolved Nix profile store path.
	ProfilePath string
	// Mounts maps host paths to container paths (for isolated execution).
	Mounts hclutils.MapStrStr
	// BinPath is the profile's bin directory (for non-isolated PATH).
	BinPath string
	// ClosurePaths lists all store paths in the closure.
	ClosurePaths []string
}

// prepareNixPackages builds the task's Nix profile into an isolated per-attempt
// directory, computes closure requisites, and atomically publishes the profile.
// Concurrent calls on the same taskDir are safe (last-committer-wins) with
// respect to profile symlinks and GC roots; full per-taskID StartTask
// deduplication is tracked separately in taskStore.
func prepareNixPackages(ctx context.Context, taskDir, localDir string, packages []string, nixpkgs string, opts *NixOptions, logger hclog.Logger, progress ProgressFunc) (*NixPrepResult, error) {
	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	mounts := make(hclutils.MapStrStr)

	// Build into a unique per-attempt directory so concurrent or retried StartTask
	// calls never clobber an in-progress nix build. Hold .nix-profile.lock briefly
	// across MkdirTemp + attempt .lock acquisition so a concurrent committer's
	// pruner can never observe or remove a newly created attempt before it is locked.
	// On success, this directory is kept intact because `nix profile add` registers
	// an indirect GC root pointing at `<attemptDir>/current-profile-1-link`.
	createLock, err := acquireCommitLock(ctx, taskDir)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire nix profile lock for attempt creation: %w", err)
	}
	attemptDir, err := os.MkdirTemp(taskDir, nixProfileAttemptPrefix+"*")
	if err != nil {
		_ = createLock.Close()
		return nil, fmt.Errorf("failed to create nix profile attempt directory: %w", err)
	}
	attemptLock, err := acquireAttemptLock(attemptDir)
	_ = createLock.Close()
	if err != nil {
		_ = os.RemoveAll(attemptDir)
		return nil, fmt.Errorf("failed to lock nix profile attempt directory: %w", err)
	}

	keepAttemptDir := false
	defer func() {
		if !keepAttemptDir {
			// Remove while still holding attemptLock so a concurrent committer's
			// pruner cannot race with our cleanup.
			_ = os.RemoveAll(attemptDir)
		}
		if attemptLock != nil {
			_ = attemptLock.Close()
		}
	}()

	attemptProfileLink := filepath.Join(attemptDir, "current-profile")
	profile, err := nixBuildProfile(ctx, taskDir, packages, attemptProfileLink, opts, logger, progress)
	if err != nil {
		return nil, fmt.Errorf("build of nix profile failed: %w", err)
	}

	// Get all store paths in the closure directly from the profile.
	// This replaces the old closureNix approach that required x86_64-linux.
	requisites, err := nixRequisites(ctx, profile, opts)
	if err != nil {
		return nil, fmt.Errorf("couldn't determine nix requisites: %w", err)
	}

	logger.Info("nix", "closure-paths", len(requisites.Paths), "closure-size", formatSize(requisites.TotalSize), "profile", profile)
	if progress != nil {
		progress(fmt.Sprintf("Nix closure: %d paths, %s (profile: %s)", len(requisites.Paths), formatSize(requisites.TotalSize), profile))
	}

	mounts[profile] = profile

	if entries, err := os.ReadDir(profile); err != nil {
		return nil, fmt.Errorf("couldn't read profile directory: %w", err)
	} else {
		for _, entry := range entries {
			if name := entry.Name(); name != "etc" {
				mounts[filepath.Join(profile, name)] = "/" + name
				continue
			}

			etcEntries, err := os.ReadDir(filepath.Join(profile, "etc"))
			if err != nil {
				return nil, fmt.Errorf("couldn't read profile's /etc directory: %w", err)
			}

			for _, etcEntry := range etcEntries {
				etcName := etcEntry.Name()
				mounts[filepath.Join(profile, "etc", etcName)] = "/etc/" + etcName
			}
		}
	}

	for _, requisite := range requisites.Paths {
		mounts[requisite] = requisite
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Serialize the brief commit + prune phase under .nix-profile.lock. When
	// localDir is set, localDir/nix-profile is the single authoritative atomic
	// switch and taskDir/current-profile is a static indirection symlink to it,
	// so steady-state updates flip both paths in a single rename(2).
	commitLock, err := acquireCommitLock(ctx, taskDir)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire nix profile commit lock: %w", err)
	}
	defer commitLock.Close()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	profileLink := filepath.Join(taskDir, "current-profile")
	var localProfileLink string
	releaseAttemptLock := func() {
		if attemptLock != nil {
			if err := attemptLock.Close(); err != nil {
				logger.Debug("failed to close nix attempt lock", "error", err)
			}
			attemptLock = nil
		}
	}
	if localDir != "" {
		localProfileLink = filepath.Join(localDir, "nix-profile")
		if err := atomicSymlink(profile, localProfileLink); err != nil {
			return nil, fmt.Errorf("failed to symlink nix profile into task dir: %w", err)
		}
		// localDir/nix-profile is now live and pointing at this build's profile:
		// keep attemptDir alive even if creating/updating the current-profile
		// indirection fails so the published profile never loses its GC root.
		keepAttemptDir = true

		wantIndirection := indirectionTarget(taskDir, localProfileLink)
		curTarget, exists, err := readSymlinkTarget(profileLink)
		if err != nil {
			// EINVAL means profileLink exists as a non-symlink (e.g., regular file
			// or directory); attempt atomicSymlink to replace a regular file and
			// surface EISDIR/ENOTEMPTY if it is a directory. Propagate all other
			// inspection errors directly.
			if !errors.Is(err, syscall.EINVAL) {
				pruneOldProfileAttempts(taskDir, localProfileLink, filepath.Base(attemptDir), true, logger)
				releaseAttemptLock()
				return nil, fmt.Errorf("failed to inspect nix profile symlink: %w", err)
			}
		}
		if !exists || curTarget != wantIndirection {
			if err := atomicSymlink(wantIndirection, profileLink); err != nil {
				pruneOldProfileAttempts(taskDir, localProfileLink, filepath.Base(attemptDir), true, logger)
				releaseAttemptLock()
				return nil, fmt.Errorf("failed to update nix profile indirection symlink: %w", err)
			}
		}
	} else {
		if err := atomicSymlink(profile, profileLink); err != nil {
			return nil, fmt.Errorf("failed to update nix profile symlink: %w", err)
		}
		keepAttemptDir = true
	}

	pruneOldProfileAttempts(taskDir, localProfileLink, filepath.Base(attemptDir), false, logger)

	// Release attemptLock before commitLock so a subsequent committer can prune
	// this attempt once it has been superseded.
	releaseAttemptLock()

	return &NixPrepResult{
		ProfilePath:  profile,
		Mounts:       mounts,
		BinPath:      filepath.Join(profile, "bin"),
		ClosurePaths: requisites.Paths,
	}, nil
}

func nixBuildProfile(ctx context.Context, taskDir string, flakes []string, link string, opts *NixOptions, logger hclog.Logger, progress ProgressFunc) (string, error) {
	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("nix profile add canceled: %w", err)
	}

	args := []string{
		"--extra-experimental-features", "nix-command",
		"--extra-experimental-features", "flakes",
		"-v",
		"--print-build-logs",
		"--log-format", "internal-json",
	}
	args = append(args, opts.Args()...)
	args = append(args, "profile", "add", "--profile", link)
	args = append(args, flakes...)
	cmd := nixCommand(args...)
	cmd.Dir = taskDir
	configureNixSubprocessAttr(cmd)

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return "", fmt.Errorf("failed to create stderr pipe: %w", err)
	}
	stderrReader := wrapNixStderrPipe(stderrPipe)

	unlockThread := lockNixSubprocessThread()
	defer unlockThread()

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("failed to start nix: %w", err)
	}
	pid := cmd.Process.Pid

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var closeOnce sync.Once
	var closedPipesOnCancel atomic.Bool
	closePipes := func(forCancel bool) {
		if forCancel {
			closedPipesOnCancel.Store(true)
		}
		closeOnce.Do(func() {
			_ = stderrReader.Close()
		})
	}

	pipeDone := make(chan struct{})
	var errorMsgs, nonJSONLines []string
	var readErr error
	go func() {
		defer close(pipeDone)
		errorMsgs, nonJSONLines, readErr = parseNixStderr(stderrReader, logger, progress)
		if readErr != nil {
			closePipes(false)
			cancelRun()
		}
	}()

	watchDone, bothDone, getObserveErr := startProcessGroupWatcher(runCtx, cancelRun, pid, pipeDone, func() {
		closePipes(true)
	})
	<-watchDone
	<-bothDone

	waitErr := waitNixCmdFn(cmd)
	obsErr := getObserveErr()
	if obsErr != nil {
		if closedPipesOnCancel.Load() {
			return "", fmt.Errorf("failed observing nix subprocess: %w", errors.Join(obsErr, waitErr))
		}
		return "", fmt.Errorf("failed observing nix subprocess: %w", errors.Join(readErr, obsErr, waitErr))
	}
	if readErr != nil && !closedPipesOnCancel.Load() {
		if waitErr != nil {
			return "", fmt.Errorf("failed reading nix stderr: %w", errors.Join(readErr, waitErr))
		}
		return "", fmt.Errorf("failed reading nix stderr: %w", readErr)
	}
	if waitErr != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("nix profile add canceled: %w", ctx.Err())
		}
		summary := summarizeNixErrors(errorMsgs, nonJSONLines)
		if summary == "" {
			return "", fmt.Errorf("nix profile add failed: %w", waitErr)
		}
		return "", fmt.Errorf("nix profile add failed: %s (%w)", summary, waitErr)
	}
	if ctx.Err() != nil && closedPipesOnCancel.Load() {
		return "", fmt.Errorf("nix profile add canceled: %w", ctx.Err())
	}

	return resolveProfileLink(link)
}

func parseNixStderr(r io.Reader, logger hclog.Logger, progress ProgressFunc) ([]string, []string, error) {
	return parseNixStderrWithLimit(r, maxNixStderrLineBytes, logger, progress)
}

// parseNixStderrWithLimit drains r completely until EOF (or non-EOF read error),
// bounding each line to maxLineBytes and discarding any excess bytes up to the
// next newline so the subprocess can never block on a full stderr pipe.
func parseNixStderrWithLimit(r io.Reader, maxLineBytes int, logger hclog.Logger, progress ProgressFunc) ([]string, []string, error) {
	if logger == nil {
		logger = hclog.NewNullLogger()
	}

	// Collect error-level messages and non-JSON stderr lines for failure reporting.
	// Avoid buffering the full @nix internal-json stream since it can be megabytes.
	var errorMsgs []string
	errorMsgsBytes := 0

	var nonJSONLines []string
	nonJSONBytes := 0

	// Buffer for combining multi-line msg events (e.g. "this derivation will be built:"
	// followed by indented store paths). inGroup stays true across flushed or
	// directly-emitted oversized headers/continuations until the next "start" event.
	var pendingMsgs []string
	pendingMsgsBytes := 0
	inGroup := false
	flushPendingMsg := func() {
		if len(pendingMsgs) > 0 {
			if progress != nil {
				progress(strings.Join(pendingMsgs, " "))
			}
			pendingMsgs = nil
			pendingMsgsBytes = 0
		}
	}

	br := bufio.NewReaderSize(r, 64*1024)
	var lineBuf []byte

	for {
		var truncated bool
		var discarded int
		var hasLine bool
		var readErr error
		lineBuf, truncated, discarded, hasLine, readErr = readBoundedLine(br, lineBuf, maxLineBytes)

		if hasLine {
			if truncated {
				logger.Warn("nix",
					"msg", "stderr line exceeded limit and was truncated",
					"max_bytes", maxLineBytes,
					"discarded_bytes", discarded,
				)
			}

			line := string(lineBuf)
			nixJSON, isNixJSON := strings.CutPrefix(line, "@nix ")
			if !isNixJSON {
				logLine := line
				if truncated && len(logLine) > maxLoggedLineBytes {
					logLine = logLine[:maxLoggedLineBytes] + "… (truncated)"
				}
				logger.Info("nix", "output", logLine)
				if trimmed := strings.TrimSpace(line); trimmed != "" && nonJSONBytes < maxCapturedErrorBytes {
					remaining := maxCapturedErrorBytes - nonJSONBytes
					if len(trimmed) > remaining {
						trimmed = trimmed[:remaining]
					}
					cloned := strings.Clone(trimmed)
					nonJSONLines = append(nonJSONLines, cloned)
					nonJSONBytes += len(cloned)
				}
			} else {
				var action nixAction
				if err := json.Unmarshal([]byte(nixJSON), &action); err != nil {
					logLine := line
					if len(logLine) > maxLoggedLineBytes {
						logLine = logLine[:maxLoggedLineBytes] + "… (truncated)"
					}
					logger.Debug("nix", "unparseable-json", logLine)
				} else {
					switch action.Action {
					case "msg":
						msg := ansiEscapeRe.ReplaceAllString(action.Msg, "")
						// Nix verbosity: 0=Error, 1=Warn, 2=Notice, 3=Info, 4=Talkative, 5+=Debug
						switch {
						case action.Level <= 1:
							logger.Warn("nix", "msg", msg)
						case action.Level <= 3:
							logger.Info("nix", "msg", msg)
						default:
							logger.Trace("nix", "msg", msg)
						}
						if action.Level == 0 {
							collapsed := strings.Join(strings.Fields(msg), " ")
							if collapsed == "error:" {
								collapsed = ""
							} else {
								collapsed = strings.TrimPrefix(collapsed, "error: ")
							}
							if collapsed != "" && errorMsgsBytes < maxCapturedErrorBytes {
								captured := collapsed
								if remaining := maxCapturedErrorBytes - errorMsgsBytes; len(captured) > remaining {
									captured = captured[:remaining]
								}
								cloned := strings.Clone(captured)
								errorMsgs = append(errorMsgs, cloned)
								errorMsgsBytes += len(cloned)
							}
						}
						if action.Level <= 3 && progress != nil {
							// Indented lines (e.g. store paths) belong with the previous header
							if strings.HasPrefix(msg, " ") || strings.HasPrefix(msg, "\t") {
								trimmed := strings.TrimSpace(msg)
								if trimmed != "" && inGroup {
									if len(pendingMsgs) == 0 {
										if len(trimmed) > maxPendingMsgBytes {
											progress(trimmed)
										} else {
											cloned := strings.Clone(trimmed)
											pendingMsgs = append(pendingMsgs, cloned)
											pendingMsgsBytes = len(cloned)
										}
									} else {
										addedBytes := len(" ") + len(trimmed)
										if pendingMsgsBytes+addedBytes > maxPendingMsgBytes {
											flushPendingMsg()
											if len(trimmed) > maxPendingMsgBytes {
												progress(trimmed)
											} else {
												cloned := strings.Clone(trimmed)
												pendingMsgs = append(pendingMsgs, cloned)
												pendingMsgsBytes = len(cloned)
											}
										} else {
											pendingMsgs = append(pendingMsgs, strings.Clone(trimmed))
											pendingMsgsBytes += addedBytes
										}
									}
								}
							} else {
								flushPendingMsg()
								// Collapse internal newlines (e.g. lock file warnings)
								collapsed := strings.Join(strings.Fields(msg), " ")
								if collapsed != "" {
									inGroup = true
									if len(collapsed) > maxPendingMsgBytes {
										progress(collapsed)
									} else {
										cloned := strings.Clone(collapsed)
										pendingMsgs = append(pendingMsgs, cloned)
										pendingMsgsBytes = len(cloned)
									}
								} else {
									inGroup = false
								}
							}
						}
					case "start":
						flushPendingMsg()
						inGroup = false
						text := ansiEscapeRe.ReplaceAllString(action.Text, "")
						switch action.Type {
						case actBuild:
							logger.Info("nix", "build-start", text)
							if progress != nil {
								progress(text)
							}
						case actFetchTree:
							logger.Info("nix", "fetch-start", text)
							if progress != nil {
								progress(text)
							}
						case actCopyPaths:
							logger.Info("nix", "copy-paths", text)
							if progress != nil && text != "" {
								progress(text)
							}
						case actBuilds:
							logger.Info("nix", "builds", text)
							if progress != nil && text != "" {
								progress(text)
							}
						case actSubstitute:
							desc := text
							if desc == "" {
								var fields []string
								if err := json.Unmarshal(action.Fields, &fields); err == nil && len(fields) >= 2 {
									desc = fmt.Sprintf("substituting '%s' from '%s'", fields[0], fields[1])
								}
							}
							logger.Debug("nix", "substitute", desc)
						case actCopyPath:
							logger.Info("nix", "copy-path", text)
							if progress != nil {
								progress(text)
							}
						case actPostBuildHook:
							logger.Info("nix", "post-build-hook", text)
							if progress != nil {
								progress(text)
							}
						case actFileTransfer:
							logger.Info("nix", "download", text)
							if progress != nil {
								progress(text)
							}
						default:
							logger.Debug("nix", "activity", text, "type", action.Type)
						}
					case "result":
						switch action.Type {
						case resBuildLogLine:
							var fields []string
							if err := json.Unmarshal(action.Fields, &fields); err == nil && len(fields) > 0 {
								logger.Info("nix", "build-log", fields[0])
								if progress != nil {
									progress(fields[0])
								}
							}
						case resSetPhase:
							var fields []string
							if err := json.Unmarshal(action.Fields, &fields); err == nil && len(fields) > 0 {
								logger.Info("nix", "phase", fields[0])
							}
						}
					case "stop":
						// Activity completed
					}
				}
			}
		}

		if readErr != nil {
			flushPendingMsg()
			if errors.Is(readErr, io.EOF) {
				return errorMsgs, nonJSONLines, nil
			}
			return errorMsgs, nonJSONLines, readErr
		}
	}
}

// readBoundedLine reads a single '\n'-delimited line from br, retaining at most
// maxBytes of content (without trailing '\n' or '\r\n') and discarding any
// overflow bytes until '\n' or EOF.
func readBoundedLine(br *bufio.Reader, buf []byte, maxBytes int) ([]byte, bool, int, bool, error) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	buf = buf[:0]
	discarded := 0
	readAny := false
	// +1 allows a trailing '\r' right before '\n' on an exact-maxBytes line
	// without falsely treating the line as truncated.
	limit := maxBytes + 1

	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			readAny = true
		}

		if err == nil {
			// chunk ends with '\n'
			chunk = chunk[:len(chunk)-1]
			if len(chunk) > 0 && chunk[len(chunk)-1] == '\r' {
				chunk = chunk[:len(chunk)-1]
			} else if len(chunk) == 0 && discarded == 0 && len(buf) > 0 && buf[len(buf)-1] == '\r' {
				buf = buf[:len(buf)-1]
			}
			if rem := limit - len(buf); rem > 0 {
				if len(chunk) <= rem {
					buf = append(buf, chunk...)
				} else {
					buf = append(buf, chunk[:rem]...)
					discarded += len(chunk) - rem
				}
			} else {
				discarded += len(chunk)
			}
			break
		}

		if rem := limit - len(buf); rem > 0 {
			if len(chunk) <= rem {
				buf = append(buf, chunk...)
			} else {
				buf = append(buf, chunk[:rem]...)
				discarded += len(chunk) - rem
			}
		} else {
			discarded += len(chunk)
		}

		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if !readAny {
				return buf[:0], false, 0, false, io.EOF
			}
			if discarded == 0 && len(buf) > 0 && buf[len(buf)-1] == '\r' {
				buf = buf[:len(buf)-1]
			}
			if len(buf) > maxBytes {
				discarded += len(buf) - maxBytes
				buf = buf[:maxBytes]
			}
			return buf, discarded > 0, discarded, true, io.EOF
		}

		if len(buf) > maxBytes {
			discarded += len(buf) - maxBytes
			buf = buf[:maxBytes]
		}
		return buf, discarded > 0, discarded, readAny, err
	}

	if len(buf) > maxBytes {
		discarded += len(buf) - maxBytes
		buf = buf[:maxBytes]
	}
	return buf, discarded > 0, discarded, true, nil
}

// startProcessGroupWatcher keeps cancellation active until BOTH the leader
// process has exited (detected without reaping via waitLeaderExitNoReapFn) AND
// pipeDone has closed. Callers MUST wait for <-watchDone and <-bothDone before
// calling cmd.Wait() so no signal can ever race with reaping or PID reuse.
// On cancellation or observer failure, it sends SIGTERM to -pid, waits up to
// nixCancelGracePeriod for clean leader exit + pipe EOF (unless the observer
// itself failed), sends a final SIGKILL to -pid before reaping so detached
// SIGTERM-ignoring descendants cannot survive, and bounds post-SIGKILL pipe
// draining by closing parent read ends if a setsid()'d descendant still holds
// a pipe open.
func startProcessGroupWatcher(runCtx context.Context, cancelRun context.CancelFunc, pid int, pipeDone <-chan struct{}, closePipes func()) (<-chan struct{}, <-chan struct{}, func() error) {
	var observeErr atomic.Pointer[error]
	leaderExited := make(chan struct{})
	go func() {
		defer close(leaderExited)
		if err := waitLeaderExitNoReapFn(pid); err != nil {
			observeErr.Store(&err)
			cancelRun()
		}
	}()

	bothDone := make(chan struct{})
	go func() {
		<-leaderExited
		<-pipeDone
		close(bothDone)
	}()

	watchDone := make(chan struct{})
	gracePeriod := nixCancelGracePeriod
	pipeDrainGrace := nixPostKillPipeDrainGrace

	go func() {
		defer close(watchDone)
		select {
		case <-bothDone:
			if runCtx.Err() != nil || observeErr.Load() != nil {
				if pid > 0 {
					_ = killProcessGroupFn(pid, syscall.SIGKILL)
				}
			}
			return
		case <-runCtx.Done():
			select {
			case <-bothDone:
				if pid > 0 {
					_ = killProcessGroupFn(pid, syscall.SIGKILL)
				}
				return
			default:
			}
		}

		if pid > 0 {
			if err := killProcessGroupFn(pid, syscall.SIGTERM); !errors.Is(err, syscall.ESRCH) {
				timer := time.NewTimer(gracePeriod)
				if observeErr.Load() == nil {
					// Responsive groups exit cleanly on SIGTERM (preserving exit status)
					// and wake immediately without waiting the full grace period.
					select {
					case <-bothDone:
					case <-timer.C:
					}
				} else {
					// Leader exit cannot be observed reliably after an observer error;
					// wait the grace period before escalating to SIGKILL.
					<-timer.C
				}
				timer.Stop()

				// Always send a final SIGKILL to -pid before cmd.Wait() reaps the leader
				// so detached SIGTERM-ignoring descendants that closed inherited pipes
				// cannot survive once the PGID is relinquished.
				_ = killProcessGroupFn(pid, syscall.SIGKILL)
			}
		}

		// Bound post-SIGKILL pipe draining in case a setsid()'d descendant outside
		// our process group still holds a write end open.
		pipeTimer := time.NewTimer(pipeDrainGrace)
		defer pipeTimer.Stop()
		select {
		case <-pipeDone:
		case <-pipeTimer.C:
			if closePipes != nil {
				closePipes()
			}
			<-pipeDone
		}
	}()

	getObserveErr := func() error {
		if p := observeErr.Load(); p != nil {
			return *p
		}
		return nil
	}
	return watchDone, bothDone, getObserveErr
}

// resolveProfileLink verifies link is a symlink and resolves it via the real
// filesystem (handling directory symlinks + ".." in kernel traversal order).
func resolveProfileLink(link string) (string, error) {
	fi, err := os.Lstat(link)
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return "", fmt.Errorf("%w: %s", errProfileLinkNotSymlink, link)
	}
	return filepath.EvalSymlinks(link)
}

func readSymlinkTarget(path string) (string, bool, error) {
	target, err := os.Readlink(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	return target, true, nil
}

func indirectionTarget(taskDir, localProfileLink string) string {
	if rel, err := filepath.Rel(taskDir, localProfileLink); err == nil &&
		rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return rel
	}
	return localProfileLink
}

// atomicSymlink atomically creates or replaces the symlink at linkPath to point
// to target via a unique temporary symlink in the same directory and os.Rename.
func atomicSymlink(target, linkPath string) error {
	dir := filepath.Dir(linkPath)
	base := filepath.Base(linkPath)
	for attempt := 0; attempt < 32; attempt++ {
		tmpName := fmt.Sprintf(".%s.tmp-%d-%d", base, os.Getpid(), atomicSymlinkCounter.Add(1))
		tmpPath := filepath.Join(dir, tmpName)
		err := os.Symlink(target, tmpPath)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := os.Rename(tmpPath, linkPath); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		return nil
	}
	return fmt.Errorf("failed to allocate unique temp symlink for %s", linkPath)
}

func flockExclusive(f *os.File, nonBlocking bool) error {
	how := syscall.LOCK_EX
	if nonBlocking {
		how |= syscall.LOCK_NB
	}
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return err
	}
}

func acquireAttemptLock(attemptDir string) (*os.File, error) {
	lockPath := filepath.Join(attemptDir, nixAttemptLockFile)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := flockExclusive(f, false); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func acquireCommitLock(ctx context.Context, taskDir string) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(taskDir, nixProfileCommitLockFile)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	pollInterval := commitLockPollInterval
	contendedHook := onCommitLockContended
	for {
		err := flockExclusive(f, true)
		if err == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				_ = f.Close()
				return nil, ctxErr
			}
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = f.Close()
			return nil, err
		}
		if contendedHook != nil {
			contendedHook()
		}
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func pruneOldProfileAttempts(taskDir, localProfileLink, keepAttemptName string, preserveLegacyLinks bool, logger hclog.Logger) {
	// Track which active published store paths still need a GC-root attempt dir.
	// Retain at most ONE verified root per active store path, preferring
	// keepAttemptName first so repeated builds producing the same store path
	// prune older duplicate attempt dirs instead of accumulating them.
	// Fail safe: if inspecting any published symlink returns an unexpected error
	// (anything other than an absent path or non-symlink blocker), abort pruning
	// before removing legacy links or attempt directories so an active GC root
	// can never be deleted blindly.
	unmatchedActivePaths := make(map[string]struct{}, 2)
	for _, link := range []string{localProfileLink, filepath.Join(taskDir, "current-profile")} {
		if link == "" {
			continue
		}
		resolved, err := resolveProfileLinkFn(link)
		if err == nil {
			unmatchedActivePaths[resolved] = struct{}{}
			continue
		}
		if errors.Is(err, errProfileLinkNotSymlink) {
			continue
		}
		if errors.Is(err, os.ErrNotExist) {
			// A genuinely absent path has no symlink target, whereas an existing
			// dangling symlink must fail safe and abort pruning.
			if fi, lstatErr := os.Lstat(link); lstatErr != nil && errors.Is(lstatErr, os.ErrNotExist) {
				continue
			} else if lstatErr == nil && fi.Mode()&os.ModeSymlink == 0 {
				continue
			}
		}
		logger.Debug("skipping nix attempt pruning due to published profile symlink inspection error", "path", link, "error", err)
		return
	}
	if keepAttemptName != "" {
		if resolved, err := resolveProfileLinkFn(filepath.Join(taskDir, keepAttemptName, "current-profile")); err == nil {
			delete(unmatchedActivePaths, resolved)
		}
	}

	// Clean up legacy generation links created directly in taskDir by older versions,
	// only after published-link inspection succeeded and unless preserving legacy links.
	if !preserveLegacyLinks {
		if matches, err := filepath.Glob(filepath.Join(taskDir, "current-profile-*-link")); err == nil {
			for _, m := range matches {
				_ = os.Remove(m)
			}
		}
	}

	entries, err := os.ReadDir(taskDir)
	if err != nil {
		logger.Debug("failed to read taskDir while pruning nix attempts", "error", err)
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == keepAttemptName || !strings.HasPrefix(name, nixProfileAttemptPrefix) || !entry.IsDir() {
			continue
		}
		dirPath := filepath.Join(taskDir, name)
		lockFile, ok := tryLockAttemptForPrune(dirPath)
		if !ok {
			continue
		}
		if len(unmatchedActivePaths) > 0 {
			resolved, err := resolveProfileLinkFn(filepath.Join(dirPath, "current-profile"))
			if err != nil {
				logger.Debug("preserving nix attempt dir due to profile inspection error while active root is unmatched", "path", dirPath, "error", err)
				if lockFile != nil {
					_ = lockFile.Close()
				}
				continue
			}
			if _, needed := unmatchedActivePaths[resolved]; needed {
				delete(unmatchedActivePaths, resolved)
				if lockFile != nil {
					_ = lockFile.Close()
				}
				continue
			}
		}
		if err := os.RemoveAll(dirPath); err != nil {
			logger.Debug("failed to remove old nix profile attempt directory", "path", dirPath, "error", err)
		}
		if lockFile != nil {
			_ = lockFile.Close()
		}
	}
}

func tryLockAttemptForPrune(attemptDir string) (*os.File, bool) {
	lockPath := filepath.Join(attemptDir, nixAttemptLockFile)
	f, err := os.Open(lockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Because attempt creation + .lock acquisition is serialized by
			// .nix-profile.lock (which the caller holds), any attempt directory
			// without .lock is guaranteed to be abandoned rather than newly created.
			return nil, true
		}
		return nil, false
	}
	if err := flockExclusive(f, true); err != nil {
		_ = f.Close()
		return nil, false
	}
	return f, true
}

type nixPathInfo struct {
	Path             string   `json:"path"`
	NarHash          string   `json:"narHash"`
	NarSize          uint64   `json:"narSize"`
	References       []string `json:"references"`
	Deriver          string   `json:"deriver"`
	RegistrationTime uint64   `json:"registrationTime"`
	Signatures       []string `json:"signatures"`
}

// nixRequisitesResult holds the closure paths and total size.
type nixRequisitesResult struct {
	Paths     []string
	TotalSize uint64
}

// boundedBuffer retains up to maxBytes written to it and discards any excess
// bytes while returning (len(p), nil) so io.Copy always drains pipes to EOF.
type boundedBuffer struct {
	buf       bytes.Buffer
	maxBytes  int
	truncated bool
}

func newBoundedBuffer(maxBytes int) *boundedBuffer {
	return &boundedBuffer{maxBytes: maxBytes}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if rem := b.maxBytes - b.buf.Len(); rem > 0 {
		if len(p) <= rem {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:rem])
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	if b.truncated {
		return b.buf.String() + "… (truncated)"
	}
	return b.buf.String()
}

func nixRequisites(ctx context.Context, path string, opts *NixOptions) (*nixRequisitesResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("nix path-info canceled: %w", err)
	}

	args := []string{
		"--extra-experimental-features", "nix-command",
		"--extra-experimental-features", "flakes",
	}
	args = append(args, opts.Args()...)
	args = append(args, "path-info", "--json", "--recursive", path)
	cmd := nixCommand(args...)
	configureNixSubprocessAttr(cmd)

	stdoutPipe, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}
	stderrPipe, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdoutPipe.Close()
		_ = stdoutW.Close()
		return nil, fmt.Errorf("failed to create stderr pipe: %w", err)
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	unlockThread := lockNixSubprocessThread()
	defer unlockThread()

	if err := cmd.Start(); err != nil {
		_ = stdoutPipe.Close()
		_ = stdoutW.Close()
		_ = stderrPipe.Close()
		_ = stderrW.Close()
		return nil, fmt.Errorf("failed to start nix path-info: %w", err)
	}
	_ = stdoutW.Close()
	_ = stderrW.Close()
	defer func() {
		_ = stdoutPipe.Close()
		_ = stderrPipe.Close()
	}()
	pid := cmd.Process.Pid

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var closeOnce sync.Once
	var closedPipesOnCancel atomic.Bool
	closePipes := func(forCancel bool) {
		if forCancel {
			closedPipesOnCancel.Store(true)
		}
		closeOnce.Do(func() {
			_ = stdoutPipe.Close()
			_ = stderrPipe.Close()
		})
	}

	pipeDone := make(chan struct{})
	var stdoutBuf bytes.Buffer
	stderrBuf := newBoundedBuffer(maxRequisitesStderrBytes)
	var stdoutErr, stderrErr error
	go func() {
		defer close(pipeDone)
		var ioWG sync.WaitGroup
		ioWG.Add(2)
		go func() {
			defer ioWG.Done()
			_, stdoutErr = io.Copy(&stdoutBuf, stdoutPipe)
			if stdoutErr != nil {
				closePipes(false)
				cancelRun()
			}
		}()
		go func() {
			defer ioWG.Done()
			_, stderrErr = io.Copy(stderrBuf, stderrPipe)
			if stderrErr != nil {
				closePipes(false)
				cancelRun()
			}
		}()
		ioWG.Wait()
	}()

	watchDone, bothDone, getObserveErr := startProcessGroupWatcher(runCtx, cancelRun, pid, pipeDone, func() {
		closePipes(true)
	})
	<-watchDone
	<-bothDone

	readErr := errors.Join(stdoutErr, stderrErr)
	waitErr := waitNixCmdFn(cmd)
	obsErr := getObserveErr()
	if obsErr != nil {
		if closedPipesOnCancel.Load() {
			return nil, fmt.Errorf("%v failed observing subprocess: %w", cmd.Args, errors.Join(obsErr, waitErr))
		}
		return nil, fmt.Errorf("%v failed observing subprocess: %w", cmd.Args, errors.Join(readErr, obsErr, waitErr))
	}
	if readErr != nil && !closedPipesOnCancel.Load() {
		if waitErr != nil {
			return nil, fmt.Errorf("%v failed reading output: %w", cmd.Args, errors.Join(readErr, waitErr))
		}
		return nil, fmt.Errorf("%v failed reading output: %w", cmd.Args, readErr)
	}
	if waitErr != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%v canceled: %w", cmd.Args, ctx.Err())
		}
		return nil, fmt.Errorf("%v failed: %s. Err: %w", cmd.Args, stderrBuf.String(), waitErr)
	}
	if ctx.Err() != nil && closedPipesOnCancel.Load() {
		return nil, fmt.Errorf("%v canceled: %w", cmd.Args, ctx.Err())
	}

	// nix path-info --json output format changed across versions:
	// older nix returns an array: [{path: ...}, ...]
	// newer nix (≥2.19) returns an object keyed by store path: {"/nix/store/...": {...}, ...}
	data := stdoutBuf.Bytes()
	result := &nixRequisitesResult{}

	// Try object format first (newer nix)
	var objResult map[string]*nixPathInfo
	if err := json.Unmarshal(data, &objResult); err == nil {
		for storePath, info := range objResult {
			result.Paths = append(result.Paths, storePath)
			result.TotalSize += info.NarSize
		}
	} else {
		// Fall back to array format (older nix)
		var arrResult []*nixPathInfo
		if err := json.Unmarshal(data, &arrResult); err != nil {
			return nil, err
		}
		for _, r := range arrResult {
			result.Paths = append(result.Paths, r.Path)
			result.TotalSize += r.NarSize
		}
	}

	return result, nil
}

// nixVersion returns the installed nix version string, bounded by ctx and
// nixVersionTimeout with process-group cleanup on timeout or cancellation.
func nixVersion(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("nix --version canceled: %w", err)
	}

	vCtx, cancelTimeout := context.WithTimeout(ctx, nixVersionTimeout)
	defer cancelTimeout()

	cmd := nixCommand("--version")
	configureNixSubprocessAttr(cmd)

	stdoutPipe, stdoutW, err := os.Pipe()
	if err != nil {
		return "", fmt.Errorf("failed to create stdout pipe: %w", err)
	}
	stderrPipe, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdoutPipe.Close()
		_ = stdoutW.Close()
		return "", fmt.Errorf("failed to create stderr pipe: %w", err)
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	unlockThread := lockNixSubprocessThread()
	defer unlockThread()

	if err := vCtx.Err(); err != nil {
		_ = stdoutPipe.Close()
		_ = stdoutW.Close()
		_ = stderrPipe.Close()
		_ = stderrW.Close()
		return "", fmt.Errorf("nix --version canceled: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdoutPipe.Close()
		_ = stdoutW.Close()
		_ = stderrPipe.Close()
		_ = stderrW.Close()
		return "", err
	}
	_ = stdoutW.Close()
	_ = stderrW.Close()
	defer func() {
		_ = stdoutPipe.Close()
		_ = stderrPipe.Close()
	}()
	pid := cmd.Process.Pid

	runCtx, cancelRun := context.WithCancel(vCtx)
	defer cancelRun()

	var closeOnce sync.Once
	var closedPipesOnCancel atomic.Bool
	closePipes := func(forCancel bool) {
		if forCancel {
			closedPipesOnCancel.Store(true)
		}
		closeOnce.Do(func() {
			_ = stdoutPipe.Close()
			_ = stderrPipe.Close()
		})
	}

	pipeDone := make(chan struct{})
	stdoutBuf := newBoundedBuffer(maxNixVersionOutputBytes)
	stderrBuf := newBoundedBuffer(maxNixVersionOutputBytes)
	var stdoutErr, stderrErr error
	go func() {
		defer close(pipeDone)
		var ioWG sync.WaitGroup
		ioWG.Add(2)
		go func() {
			defer ioWG.Done()
			_, stdoutErr = io.Copy(stdoutBuf, stdoutPipe)
			if stdoutErr != nil {
				closePipes(false)
				cancelRun()
			}
		}()
		go func() {
			defer ioWG.Done()
			_, stderrErr = io.Copy(stderrBuf, stderrPipe)
			if stderrErr != nil {
				closePipes(false)
				cancelRun()
			}
		}()
		ioWG.Wait()
	}()

	watchDone, bothDone, getObserveErr := startProcessGroupWatcher(runCtx, cancelRun, pid, pipeDone, func() {
		closePipes(true)
	})
	<-watchDone
	<-bothDone

	readErr := errors.Join(stdoutErr, stderrErr)
	waitErr := waitNixCmdFn(cmd)
	obsErr := getObserveErr()
	if obsErr != nil {
		if closedPipesOnCancel.Load() {
			return "", fmt.Errorf("nix --version failed observing subprocess: %w", errors.Join(obsErr, waitErr))
		}
		return "", fmt.Errorf("nix --version failed observing subprocess: %w", errors.Join(readErr, obsErr, waitErr))
	}
	if vCtx.Err() != nil {
		return "", fmt.Errorf("nix --version canceled: %w", vCtx.Err())
	}
	if readErr != nil && !closedPipesOnCancel.Load() {
		return "", fmt.Errorf("nix --version pipe read failed: %w", errors.Join(readErr, waitErr))
	}
	if waitErr != nil {
		if msg := strings.TrimSpace(stderrBuf.String()); msg != "" {
			return "", fmt.Errorf("nix --version failed: %s (%w)", msg, waitErr)
		}
		return "", waitErr
	}

	// Output is like "nix (Nix) 2.18.1" on the first line.
	firstLine, _, _ := strings.Cut(stdoutBuf.String(), "\n")
	out := strings.TrimSpace(firstLine)
	parts := strings.Fields(out)
	if len(parts) >= 3 {
		return parts[len(parts)-1], nil
	}
	return out, nil
}

// summarizeNixErrors joins level-0 error messages from the nix output, capped
// at maxLen so the failure event description stays readable. Nix emits the
// root cause first followed by cascade summaries — keeping them in order
// preserves that signal without dumping the full internal-json stream.
func summarizeNixErrors(errorMsgs, nonJSONLines []string) string {
	const maxLen = 2000
	truncate := func(s string) string {
		if len(s) > maxLen {
			return s[:maxLen] + "… (truncated)"
		}
		return s
	}
	seen := make(map[string]struct{}, len(errorMsgs))
	var uniq []string
	for _, m := range errorMsgs {
		if _, ok := seen[m]; ok {
			continue
		}
		seen[m] = struct{}{}
		uniq = append(uniq, m)
	}
	if len(uniq) > 0 {
		return truncate(strings.Join(uniq, " | "))
	}
	if len(nonJSONLines) > 0 {
		return truncate(strings.Join(nonJSONLines, " | "))
	}
	return ""
}

func formatSize(bytes uint64) string {
	const (
		mib = 1024 * 1024
		gib = 1024 * mib
	)
	switch {
	case bytes >= gib:
		return fmt.Sprintf("%.1f GiB", float64(bytes)/float64(gib))
	case bytes >= mib:
		return fmt.Sprintf("%.1f MiB", float64(bytes)/float64(mib))
	default:
		return fmt.Sprintf("%.1f KiB", float64(bytes)/1024)
	}
}
