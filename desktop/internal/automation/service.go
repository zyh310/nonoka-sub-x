package automation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxScriptOutputBytes = 1 << 20
	maxScriptSourceBytes = 4 << 20
	maxScriptBundleBytes = 16 << 20
	maxScriptFiles       = 2048
)

var ErrRuntimeUnavailable = errors.New("LuaJIT automation runtime is unavailable")

// Config identifies the private data directory and the staged LuaJIT runtime.
// RuntimeDirectory contains the executable and LuaJIT's trusted jit modules.
type Config struct {
	EnsureResources     func() error
	DataDirectory       string
	RuntimeDirectory    string
	AutomationDirectory string
	EventEmitter        func(name string, payload any)
	ConfirmTrust        func(context.Context, ScriptInfo) (bool, error)
}

// ScriptInfo identifies the entry script and its staged Lua dependencies.
type ScriptInfo struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Path        string      `json:"path"`
	Trusted     bool        `json:"trusted"`
	Description string      `json:"description"`
	Author      string      `json:"author"`
	Version     string      `json:"version"`
	Loaded      bool        `json:"loaded"`
	Autoload    bool        `json:"autoload"`
	Reason      string      `json:"reason"`
	Macros      []MacroInfo `json:"macros"`
}

// MacroInfo is the user-visible part of an Automation macro registration.
type MacroInfo struct {
	Name          string `json:"name"`
	Description   string `json:"description"`
	HasValidation bool   `json:"hasValidation"`
	HasActive     bool   `json:"hasActive"`
	Enabled       bool   `json:"enabled"`
	Active        bool   `json:"active"`
	Help          string `json:"help"`
}

// RunResult contains bounded diagnostics from one isolated Lua process.
type RunResult struct {
	ScriptID   string `json:"scriptId"`
	Trusted    bool   `json:"trusted"`
	ExitCode   int    `json:"exitCode"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	OutputJSON string `json:"outputJson"`
}

// Service owns script loading, one-run-per-process isolation, and trust state.
// It deliberately has no hook from ASS import, preview, or NNK plugin loading:
// a script runs only after an explicit RunScript call.
type Service struct {
	ensureResources  func() error
	runtimeDirectory string
	dataDirectory    string
	bundledAutoload  string
	bundledInclude   string
	userInclude      string
	eventEmitter     func(name string, payload any)
	confirmTrust     func(context.Context, ScriptInfo) (bool, error)
	trust            *trustStore

	mu                  sync.Mutex
	trustPrompt         sync.Mutex
	activeByID          map[string]*activeRun
	reservedMacroRuns   map[string]struct{}
	scripts             map[string]ScriptInfo
	nextRun             uint64
	shuttingDown        bool
	editorInactive      bool
	probeMu             sync.Mutex
	runtimeVerifiedPath string
}

type activeRun struct {
	scriptID   string
	entryPath  string
	frontendID string
	macroTitle string
	cancel     context.CancelFunc
	done       chan struct{}
	dialogs    map[string]chan DialogResponse
}

func NewService(config Config) (*Service, error) {
	if strings.TrimSpace(config.DataDirectory) == "" {
		return nil, errors.New("automation data directory is required")
	}
	dataDirectory, err := filepath.Abs(config.DataDirectory)
	if err != nil {
		return nil, fmt.Errorf("resolve automation data directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(dataDirectory, "automation"), 0o700); err != nil {
		return nil, fmt.Errorf("create automation data directory: %w", err)
	}
	userIncludeDirectory := filepath.Join(dataDirectory, "automation", "include")
	if err := os.MkdirAll(userIncludeDirectory, 0o700); err != nil {
		return nil, fmt.Errorf("create Automation include directory: %w", err)
	}
	userAutoloadDirectory := filepath.Join(dataDirectory, "automation", "autoload")
	if err := os.MkdirAll(userAutoloadDirectory, 0o700); err != nil {
		return nil, fmt.Errorf("create Automation autoload directory: %w", err)
	}
	var bundledAutoload, bundledInclude string
	if root := strings.TrimSpace(config.AutomationDirectory); root != "" {
		resolved, resolveErr := filepath.Abs(root)
		if resolveErr != nil {
			return nil, fmt.Errorf("resolve bundled Automation directory: %w", resolveErr)
		}
		bundledInclude = filepath.Join(resolved, "include")
		bundledAutoload = filepath.Join(resolved, "autoload")
	}
	runtimeDirectory := strings.TrimSpace(config.RuntimeDirectory)
	if runtimeDirectory != "" {
		runtimeDirectory, err = filepath.Abs(runtimeDirectory)
		if err != nil {
			return nil, fmt.Errorf("resolve LuaJIT runtime directory: %w", err)
		}
	}
	trust, err := newTrustStore(filepath.Join(dataDirectory, "automation", "trust.json"))
	if err != nil {
		return nil, err
	}
	return &Service{
		runtimeDirectory:  runtimeDirectory,
		ensureResources:   config.EnsureResources,
		dataDirectory:     dataDirectory,
		bundledAutoload:   bundledAutoload,
		bundledInclude:    bundledInclude,
		userInclude:       userIncludeDirectory,
		eventEmitter:      config.EventEmitter,
		confirmTrust:      config.ConfirmTrust,
		trust:             trust,
		activeByID:        make(map[string]*activeRun),
		reservedMacroRuns: make(map[string]struct{}),
		scripts:           make(map[string]ScriptInfo),
	}, nil
}

// InspectScript validates an explicit .lua file without executing it.
func (s *Service) InspectScript(path string) (ScriptInfo, error) {
	bundle, err := s.readScriptBundle(path)
	if err != nil {
		return ScriptInfo{}, err
	}
	info := scriptInfo(bundle)
	s.mu.Lock()
	info.Trusted = s.trust.contains(bundle.id)
	s.mu.Unlock()
	return info, nil
}

// RunScript starts one fresh Lua state in one child process. Scripts are
// sandboxed until a user grants trust for this exact bundle through GrantTrust.
func (s *Service) RunScript(path string) (RunResult, error) {
	bundle, err := s.readScriptBundle(path)
	if err != nil {
		return RunResult{}, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run, err := s.registerRun("", "", cancel, false)
	if err != nil {
		return RunResult{}, err
	}
	defer s.finishRun(run)

	return s.runBundle(ctx, bundle, s.bindRunBundle(run, bundle))
}

// registerRun gives every child process the same shutdown/revocation lifecycle,
// including registration-only inspections that do not publish a macro result.
func (s *Service) registerRun(frontendID, macroTitle string, cancel context.CancelFunc, reserved bool) (*activeRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shuttingDown {
		return nil, errors.New("Automation service is shutting down")
	}
	if s.editorInactive {
		return nil, errors.New("Automation requires an open editor")
	}
	if reserved {
		if _, exists := s.reservedMacroRuns[frontendID]; !exists {
			return nil, context.Canceled
		}
		delete(s.reservedMacroRuns, frontendID)
	}
	s.nextRun++
	if frontendID == "" {
		frontendID = fmt.Sprintf("run-%d", s.nextRun)
	}
	if s.activeByID[frontendID] != nil {
		return nil, errors.New("Automation run ID is already active")
	}
	run := &activeRun{
		frontendID: frontendID, macroTitle: macroTitle, cancel: cancel,
		done: make(chan struct{}), dialogs: make(map[string]chan DialogResponse),
	}
	s.activeByID[frontendID] = run
	return run, nil
}

func (s *Service) bindRunBundle(run *activeRun, bundle *scriptBundle) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	run.scriptID = bundle.id
	run.entryPath = bundle.entryPath
	return s.trust.contains(bundle.id)
}

// GrantTrust requests desktop confirmation for the snapshot selected by the
// user. The renderer can request the prompt but cannot grant the permission.
func (s *Service) GrantTrust(ctx context.Context, path, expectedID string) (ScriptInfo, error) {
	if s.confirmTrust == nil {
		return ScriptInfo{}, errors.New("Automation trust confirmation is unavailable")
	}
	if !s.trustPrompt.TryLock() {
		return ScriptInfo{}, errors.New("An Automation trust confirmation is already open")
	}
	defer s.trustPrompt.Unlock()
	bundle, err := s.readScriptBundle(path)
	if err != nil {
		return ScriptInfo{}, err
	}
	if bundle.id != expectedID {
		return ScriptInfo{}, errors.New("Automation script or dependencies changed; reload the script before granting trust")
	}
	info := scriptInfo(bundle)
	confirmed, err := s.confirmTrust(ctx, info)
	if err != nil || !confirmed {
		return info, err
	}
	current, err := s.readScriptBundle(path)
	if err != nil {
		return ScriptInfo{}, err
	}
	if current.id != bundle.id {
		return ScriptInfo{}, errors.New("Automation script or dependencies changed during confirmation; reload the script before granting trust")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return ScriptInfo{}, err
	}
	if s.shuttingDown {
		return ScriptInfo{}, errors.New("Automation service is shutting down")
	}
	if s.editorInactive {
		return ScriptInfo{}, errors.New("Automation requires an open editor")
	}
	if err := s.trust.grant(info); err != nil {
		return ScriptInfo{}, err
	}
	info.Trusted = true
	key := scriptPathKey(info.Path)
	if current, exists := s.scripts[key]; exists && current.ID == info.ID {
		current.Trusted = true
		s.scripts[key] = current
	}
	return info, nil
}

// RevokeTrust removes one exact grant and terminates any run using it.
func (s *Service) RevokeTrust(scriptID string) error {
	s.mu.Lock()
	record, hasGrant := s.trust.record(scriptID)
	if err := s.trust.revoke(scriptID); err != nil {
		s.mu.Unlock()
		return err
	}
	var active []*activeRun
	for _, run := range s.activeByID {
		if run.scriptID == scriptID || (hasGrant && sameScriptPath(run.entryPath, record.Path)) {
			run.cancel()
			active = append(active, run)
		}
	}
	for path, info := range s.scripts {
		if info.ID == scriptID {
			info.Trusted = false
			s.scripts[path] = info
		}
	}
	s.mu.Unlock()
	return waitForRuns(active)
}

// TrustedScripts returns stored grants and marks only the current matching
// script bundle as trusted. Missing or edited files never inherit an old grant.
func (s *Service) TrustedScripts() []ScriptInfo {
	s.mu.Lock()
	records := s.trust.allRecords()
	s.mu.Unlock()
	result := make([]ScriptInfo, 0, len(records))
	for _, record := range records {
		info := ScriptInfo{ID: record.ID, Name: record.Name, Path: record.Path}
		if current, err := s.readScriptBundle(record.Path); err == nil {
			info.Trusted = current.id == record.ID
		}
		result = append(result, info)
	}
	return result
}

// StopAll cancels every script process owned by the service and waits for the
// process trees to exit. Application shutdown uses this to keep Automation work
// from surviving its host.
func (s *Service) StopAll() error {
	s.mu.Lock()
	s.shuttingDown = true
	active := s.cancelActiveRunsLocked()
	s.mu.Unlock()
	return waitForRuns(active)
}

// SetEditorActive ties Automation's children to the desktop editor lifetime.
// The next editor may use the same service and trust store.
func SetEditorActive(s *Service, active bool) error {
	s.mu.Lock()
	s.editorInactive = !active
	var running []*activeRun
	if !active {
		running = s.cancelActiveRunsLocked()
	}
	s.mu.Unlock()
	return waitForRuns(running)
}

func (s *Service) cancelActiveRunsLocked() []*activeRun {
	clear(s.reservedMacroRuns)
	var active []*activeRun
	for _, run := range s.activeByID {
		run.cancel()
		active = append(active, run)
	}
	return active
}

func (s *Service) finishRun(run *activeRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.activeByID, run.frontendID)
	close(run.done)
}

func scriptInfo(bundle *scriptBundle) ScriptInfo {
	return ScriptInfo{ID: bundle.id, Name: filepath.Base(bundle.entryPath), Path: bundle.entryPath}
}

func waitForRuns(active []*activeRun) error {
	if len(active) == 0 {
		return nil
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for _, run := range active {
		select {
		case <-run.done:
		case <-timer.C:
			return errors.New("Automation process did not stop after cancellation")
		}
	}
	return nil
}

func (s *Service) runtimeExecutable() (string, error) {
	if s.runtimeDirectory == "" {
		return "", ErrRuntimeUnavailable
	}
	name := "luajit"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	executable := filepath.Join(s.runtimeDirectory, name)
	if info, err := os.Stat(executable); err != nil || info.IsDir() {
		if err == nil {
			err = errors.New("path is a directory")
		}
		return "", fmt.Errorf("%w: %s: %v", ErrRuntimeUnavailable, executable, err)
	}
	s.probeMu.Lock()
	if s.runtimeVerifiedPath != executable {
		if err := verifyRuntime(executable); err != nil {
			s.probeMu.Unlock()
			return "", fmt.Errorf("%w: %v", ErrRuntimeUnavailable, err)
		}
		s.runtimeVerifiedPath = executable
	}
	s.probeMu.Unlock()
	return executable, nil
}

func (s *Service) runBundle(ctx context.Context, bundle *scriptBundle, trusted bool) (RunResult, error) {
	result := RunResult{ScriptID: bundle.id, Trusted: trusted, ExitCode: -1}
	command, cleanup, err := s.prepareAutomationCommand(bundle, trusted, "script", nil)
	if err != nil {
		return result, err
	}
	defer cleanup()
	stdout := newOutputBuffer(maxScriptOutputBytes)
	stderr := newOutputBuffer(maxScriptOutputBytes)
	command.Stdout = stdout
	command.Stderr = stderr
	input, err := command.StdinPipe()
	if err != nil {
		return result, err
	}
	commandErr := runAutomationProcess(ctx, command, input)
	result.Stdout = stdout.String()
	result.Stderr = stderr.String()
	if commandErr == nil {
		result.ExitCode = 0
		return result, nil
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	var exitError *exec.ExitError
	if errors.As(commandErr, &exitError) {
		result.ExitCode = exitError.ExitCode()
	}
	return result, fmt.Errorf("run Lua Automation script: %w: %s", commandErr, strings.TrimSpace(result.Stderr))
}

func (s *Service) prepareAutomationCommand(bundle *scriptBundle, trusted bool, mode string, input any) (*exec.Cmd, func(), error) {
	executable, err := s.runtimeExecutable()
	if err != nil {
		return nil, nil, err
	}
	workDirectory, err := os.MkdirTemp("", "nonoka-automation-")
	if err != nil {
		return nil, nil, fmt.Errorf("create automation run directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(workDirectory) }
	_ = os.Chmod(workDirectory, 0o700)
	if err := bundle.files.writeTo(filepath.Join(workDirectory, "scripts")); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("stage automation script bundle: %w", err)
	}
	if err := bundle.runtime.writeTo(filepath.Join(workDirectory, "runtime", "jit")); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("stage trusted LuaJIT modules: %w", err)
	}
	userInclude := filepath.Join(workDirectory, "user-include")
	if err := bundle.userInclude.writeTo(userInclude); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("stage user Automation includes: %w", err)
	}
	bundledInclude := filepath.Join(workDirectory, "bundled-include")
	if err := bundle.bundledInclude.writeTo(bundledInclude); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("stage bundled Automation includes: %w", err)
	}
	workerPath := filepath.Join(workDirectory, "sandbox.lua")
	if err := os.WriteFile(workerPath, sandboxWorker, 0o600); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("write automation worker: %w", err)
	}
	inputPath := ""
	if input != nil {
		inputPath = filepath.Join(workDirectory, "macro-input.lua")
		inputSource, encodeErr := luaInputSource(input)
		if encodeErr != nil {
			cleanup()
			return nil, nil, encodeErr
		}
		if err := os.WriteFile(inputPath, inputSource, 0o600); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("write Automation macro input: %w", err)
		}
	}
	if mode == "script" {
		mode = "sandbox"
		if trusted {
			mode = "trusted"
		}
	}
	args := []string{
		"-E", workerPath, mode,
		filepath.ToSlash(bundle.entryRelative),
		filepath.ToSlash(filepath.Join(workDirectory, "scripts")),
		filepath.ToSlash(filepath.Join(workDirectory, "runtime")),
		filepath.ToSlash(userInclude),
	}
	if inputPath != "" {
		args = append(args, filepath.ToSlash(inputPath))
	} else {
		args = append(args, "")
	}
	if trusted {
		args = append(args, "trusted")
	} else {
		args = append(args, "sandbox")
	}
	args = append(args, filepath.ToSlash(bundledInclude), strconv.FormatBool(bundle.bundledEntry))
	command := exec.Command(executable, args...)
	command.Dir = workDirectory
	if trusted {
		command.Dir = filepath.Dir(bundle.entryPath)
	}
	configureAutomationProcess(command)
	return command, cleanup, nil
}

type outputBuffer struct {
	mu        sync.Mutex
	limit     int
	buffer    strings.Builder
	truncated bool
}

func newOutputBuffer(limit int) *outputBuffer { return &outputBuffer{limit: limit} }

func (b *outputBuffer) Write(value []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	count := len(value)
	remaining := b.limit - b.buffer.Len()
	if remaining > 0 {
		if len(value) > remaining {
			value = value[:remaining]
			b.truncated = true
		}
		_, _ = b.buffer.Write(value)
	} else if len(value) > 0 {
		b.truncated = true
	}
	return count, nil
}

func (b *outputBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	value := b.buffer.String()
	if b.truncated {
		value += "\n[automation output truncated]"
	}
	return value
}
