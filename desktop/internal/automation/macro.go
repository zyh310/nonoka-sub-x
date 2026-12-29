package automation

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const maxMacroPayloadBytes = 16 << 20

var ErrMacroCanceled = errors.New("Automation macro was cancelled")

type RunMacroRequest struct {
	RunID           string `json:"runId"`
	ScriptID        string `json:"scriptId"`
	Path            string `json:"path"`
	MacroName       string `json:"macroName"`
	InputJSON       string `json:"inputJson"`
	CheckActive     bool   `json:"checkActive"`
	CheckValidation bool   `json:"checkValidation"`
}

type MacroRunResult struct {
	RunID      string `json:"runId"`
	ScriptID   string `json:"scriptId"`
	Trusted    bool   `json:"trusted"`
	ExitCode   int    `json:"exitCode"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	OutputJSON string `json:"outputJson"`
}

type DialogEvent struct {
	RunID          string           `json:"runId"`
	RequestID      string           `json:"requestId"`
	Kind           string           `json:"kind"`
	Title          string           `json:"title"`
	Controls       []map[string]any `json:"controls"`
	Buttons        []string         `json:"buttons"`
	DefaultButtons bool             `json:"defaultButtons"`
	EscapeButton   string           `json:"escapeButton"`
	Options        map[string]any   `json:"options"`
}

type DialogResponse struct {
	Button string         `json:"button"`
	Values map[string]any `json:"values"`
}

type ProgressEvent struct {
	RunID   string `json:"runId"`
	Kind    string `json:"kind"`
	Value   int    `json:"value"`
	Message string `json:"message"`
}

type LogEvent struct {
	RunID   string `json:"runId"`
	Message string `json:"message"`
}

// TextExtentsEvent requests measured font metrics from the editor UI. The
// Lua worker pauses until the frontend answers it through RespondMacroDialog.
type TextExtentsEvent struct {
	RunID     string         `json:"runId"`
	RequestID string         `json:"requestId"`
	Style     map[string]any `json:"style"`
	Text      string         `json:"text"`
}

type macroProtocolMessage struct {
	Type           string           `json:"type"`
	RequestID      string           `json:"requestId"`
	Title          string           `json:"title"`
	Controls       []map[string]any `json:"controls"`
	Buttons        []string         `json:"buttons"`
	DefaultButtons bool             `json:"defaultButtons"`
	EscapeButton   string           `json:"escapeButton"`
	Options        map[string]any   `json:"options"`
	Kind           string           `json:"kind"`
	Value          float64          `json:"value"`
	Message        string           `json:"message"`
	Style          map[string]any   `json:"style"`
	Text           string           `json:"text"`
	Output         json.RawMessage  `json:"output"`
}

func validMacroRunID(runID string) bool {
	return strings.TrimSpace(runID) != "" && len(runID) <= 128 && !strings.ContainsAny(runID, "\r\n\x00")
}

// ReserveMacroRun lets Stop cancel a run even while its subtitle input is
// still being delivered to the host.
func (s *Service) ReserveMacroRun(runID string) error {
	if !validMacroRunID(runID) {
		return errors.New("Automation macro run ID is invalid")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shuttingDown || s.editorInactive {
		return errors.New("Automation requires an open editor")
	}
	if _, exists := s.reservedMacroRuns[runID]; exists || s.activeByID[runID] != nil {
		return errors.New("Automation run ID is already active")
	}
	if len(s.reservedMacroRuns) >= 64 {
		return errors.New("Too many pending Automation macro runs")
	}
	s.reservedMacroRuns[runID] = struct{}{}
	return nil
}

// RunMacro executes one registered macro in an isolated Lua process. The
// returned ASS candidate is kept separate from the live editor until the
// caller accepts the complete result.
func (s *Service) RunMacro(parent context.Context, request RunMacroRequest) (MacroRunResult, error) {
	result := MacroRunResult{RunID: request.RunID, ExitCode: -1}
	if !validMacroRunID(request.RunID) {
		return result, errors.New("Automation macro run ID is invalid")
	}
	var ctx context.Context
	var cancel context.CancelFunc
	query := request.CheckActive || request.CheckValidation
	if query {
		ctx, cancel = context.WithTimeout(parent, 2*time.Second)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	defer cancel()
	run, err := s.registerRun(request.RunID, request.MacroName, cancel, !query)
	if err != nil {
		return result, err
	}
	defer s.finishRun(run)
	if strings.TrimSpace(request.MacroName) == "" {
		return result, errors.New("Automation macro name is required")
	}
	if len(request.InputJSON) == 0 || len(request.InputJSON) > maxMacroPayloadBytes {
		return result, errors.New("Automation macro input is empty or exceeds the size limit")
	}

	var input any
	decoder := json.NewDecoder(strings.NewReader(request.InputJSON))
	decoder.UseNumber()
	if err := decoder.Decode(&input); err != nil {
		return result, fmt.Errorf("read Automation macro input: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return result, errors.New("Automation macro input must contain one JSON object")
	}
	inputObject, ok := input.(map[string]any)
	if !ok {
		return result, errors.New("Automation macro input must be a JSON object")
	}
	inputObject["macroName"] = request.MacroName
	inputObject["checkActive"] = request.CheckActive
	inputObject["checkValidation"] = request.CheckValidation
	bundle, err := s.readScriptBundle(request.Path)
	if err != nil {
		return result, err
	}
	result.ScriptID = bundle.id
	if request.ScriptID != bundle.id {
		return result, errors.New("Automation script or dependencies changed; reload the script before running a macro")
	}
	trusted := s.bindRunBundle(run, bundle)
	result.Trusted = trusted

	loaded, exists := s.scriptAtPath(bundle.entryPath)
	if !exists || loaded.ID != bundle.id || !loaded.Loaded {
		return result, errors.New("Automation script changed or is not loaded; reload it before running a macro")
	}
	foundMacro := false
	for _, macro := range loaded.Macros {
		if macro.Name == request.MacroName {
			foundMacro = true
			break
		}
	}
	if !foundMacro {
		return result, fmt.Errorf("Automation macro %q is not registered", request.MacroName)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	command, cleanup, err := s.prepareAutomationCommand(bundle, trusted, "macro", input)
	if err != nil {
		return result, err
	}
	defer cleanup()
	result.OutputJSON, result.Stdout, result.Stderr, result.ExitCode, err = s.runWorkerProtocol(ctx, command, run,
		"result", query)
	if err != nil {
		return result, err
	}
	return result, nil
}

// RespondMacroDialog supplies the controls for one pending dialog request.
func (s *Service) RespondMacroDialog(runID, requestID string, response DialogResponse) error {
	s.mu.Lock()
	run := s.activeByID[runID]
	var responseChannel chan DialogResponse
	if run != nil {
		responseChannel = run.dialogs[requestID]
		delete(run.dialogs, requestID)
	}
	s.mu.Unlock()
	if responseChannel == nil {
		return errors.New("Automation dialog request is no longer active")
	}
	select {
	case responseChannel <- response:
		return nil
	case <-run.done:
		return errors.New("Automation dialog request is no longer active")
	case <-time.After(5 * time.Second):
		return errors.New("Automation dialog response timed out")
	}
}

// CancelMacro stops an active run; an interrupted macro never produces an
// output candidate for the editor to commit.
func (s *Service) CancelMacro(runID string) error {
	s.mu.Lock()
	run := s.activeByID[runID]
	_, reserved := s.reservedMacroRuns[runID]
	delete(s.reservedMacroRuns, runID)
	s.mu.Unlock()
	if reserved {
		return nil
	}
	if run == nil {
		return errors.New("Automation macro run is no longer active")
	}
	run.cancel()
	return nil
}

func (s *Service) runWorkerProtocol(ctx context.Context, command *exec.Cmd, run *activeRun, finalType string, query bool) (string, string, string, int, error) {
	processCtx, cancelProcess := context.WithCancel(ctx)
	defer cancelProcess()
	stdin, err := command.StdinPipe()
	if err != nil {
		return "", "", "", -1, err
	}
	defer stdin.Close()
	channel, err := prepareWorkerChannel(command)
	if err != nil {
		return "", "", "", -1, err
	}
	defer channel.close()
	stdout := newOutputBuffer(maxScriptOutputBytes)
	stderr := newOutputBuffer(maxScriptOutputBytes)
	command.Stdout = stdout
	command.Stderr = stderr
	process, err := startAutomationProcess(processCtx, command, stdin)
	if err != nil {
		return "", stdout.String(), stderr.String(), -1, err
	}
	stream, err := channel.connect(process.done)
	if err != nil {
		cancelProcess()
		_ = process.wait()
		if ctx.Err() != nil {
			return "", stdout.String(), stderr.String(), -1, ctx.Err()
		}
		return "", stdout.String(), stderr.String(), -1, fmt.Errorf("connect to Automation worker: %w: %s", err, stderr.String())
	}
	defer stream.Close()

	var result string
	scanner := bufio.NewScanner(stream)
	scanner.Buffer(make([]byte, 64<<10), maxMacroPayloadBytes+2)
	var protocolErr error
	for scanner.Scan() {
		if result != "" {
			protocolErr = errors.New("Automation worker emitted a message after its final result")
			break
		}
		payload := scanner.Bytes()
		if !utf8.Valid(payload) {
			protocolErr = errors.New("Automation worker returned invalid UTF-8")
			break
		}
		var message macroProtocolMessage
		if err := json.Unmarshal(payload, &message); err != nil {
			protocolErr = fmt.Errorf("read Automation worker protocol: %w", err)
			break
		}
		switch {
		case message.Type == finalType && finalType == "registered":
			result = string(payload)
		case message.Type == finalType && len(message.Output) > 0 && string(message.Output) != "null":
			result = string(message.Output)
		case finalType == "registered" || query && message.Type != "textExtents":
			protocolErr = fmt.Errorf("Automation worker sent unexpected %q in this context", message.Type)
		default:
			protocolErr = s.handleMacroProtocol(ctx, process.done, stdin, run, message)
		}
		if protocolErr != nil {
			break
		}
	}
	if protocolErr == nil {
		if err := scanner.Err(); err != nil {
			protocolErr = fmt.Errorf("read Automation worker output: %w", err)
		}
	}
	if protocolErr != nil {
		cancelProcess()
	}
	commandErr := process.wait()
	if ctx.Err() != nil {
		return "", stdout.String(), stderr.String(), -1, ctx.Err()
	}
	if protocolErr != nil {
		return "", stdout.String(), stderr.String(), -1, protocolErr
	}
	if commandErr != nil {
		code := -1
		var exitError *exec.ExitError
		if errors.As(commandErr, &exitError) {
			code = exitError.ExitCode()
		}
		return "", stdout.String(), stderr.String(), code, fmt.Errorf("run Lua Automation worker: %w: %s", commandErr, strings.TrimSpace(stderr.String()))
	}
	if result == "" {
		return "", stdout.String(), stderr.String(), 0, fmt.Errorf("Automation worker completed without returning %q", finalType)
	}
	if len(result) > maxMacroPayloadBytes {
		return "", stdout.String(), stderr.String(), 0, errors.New("Automation macro output exceeds the size limit")
	}
	return result, stdout.String(), stderr.String(), 0, nil
}

func (s *Service) handleMacroProtocol(ctx context.Context, processDone <-chan struct{}, stdin io.Writer, run *activeRun, message macroProtocolMessage) error {
	switch message.Type {
	case "dialog", "fileOpen", "fileSave", "textExtents":
		if message.RequestID == "" {
			return errors.New("Automation dialog request has no request ID")
		}
		responseChannel := make(chan DialogResponse, 1)
		s.mu.Lock()
		if run.dialogs[message.RequestID] != nil {
			s.mu.Unlock()
			return errors.New("Automation macro reused a dialog request ID")
		}
		run.dialogs[message.RequestID] = responseChannel
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(run.dialogs, message.RequestID)
			s.mu.Unlock()
		}()
		if s.eventEmitter == nil {
			return errors.New("Automation request host is unavailable")
		}
		if message.Type == "textExtents" {
			if message.Style == nil {
				return errors.New("Automation text extents style must be an object")
			}
			s.eventEmitter("automation:text-extents", TextExtentsEvent{
				RunID: run.frontendID, RequestID: message.RequestID, Style: message.Style, Text: message.Text,
			})
		} else {
			kind := "display"
			switch message.Type {
			case "dialog":
				if message.Controls == nil || message.Buttons == nil {
					return errors.New("Automation dialog controls and buttons must be arrays")
				}
			case "fileOpen":
				kind = "file-open"
			case "fileSave":
				kind = "file-save"
			}
			if kind != "display" && message.Options == nil {
				return errors.New("Automation file dialog options must be an object")
			}
			title := message.Title
			if title == "" {
				title = run.macroTitle
			}
			s.eventEmitter("automation:dialog", DialogEvent{
				RunID: run.frontendID, RequestID: message.RequestID, Kind: kind, Title: title,
				Controls: message.Controls, Buttons: message.Buttons, DefaultButtons: message.DefaultButtons,
				EscapeButton: message.EscapeButton, Options: message.Options,
			})
		}
		var response DialogResponse
		select {
		case response = <-responseChannel:
		case <-ctx.Done():
			return ctx.Err()
		case <-processDone:
			return errors.New("Automation worker exited while awaiting a dialog response")
		}
		var reply any = response.Values
		if message.Type != "textExtents" {
			reply = map[string]any{"button": response.Button, "values": response.Values}
		}
		responseLua, err := luaInputSource(reply)
		if err != nil {
			return err
		}
		if len(responseLua) > maxMacroPayloadBytes {
			return errors.New("Automation dialog response exceeds the size limit")
		}
		_, err = stdin.Write(bytes.TrimPrefix(responseLua, []byte("return ")))
		return err
	case "progress":
		if s.eventEmitter != nil {
			s.eventEmitter("automation:progress", ProgressEvent{RunID: run.frontendID, Kind: message.Kind, Value: int(message.Value), Message: message.Message})
		}
	case "log":
		if s.eventEmitter != nil {
			s.eventEmitter("automation:log", LogEvent{RunID: run.frontendID, Message: message.Message})
		}
	case "cancelled":
		return ErrMacroCanceled
	case "poll":
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := io.WriteString(stdin, "false\n")
		return err
	default:
		return fmt.Errorf("unknown Automation macro protocol message %q", message.Type)
	}
	return nil
}

func luaInputSource(value any) ([]byte, error) {
	literal, err := luaLiteral(value)
	if err != nil {
		return nil, err
	}
	return []byte("return " + literal + "\n"), nil
}

func luaLiteral(value any) (string, error) {
	switch item := value.(type) {
	case nil:
		return "nil", nil
	case bool:
		return strconv.FormatBool(item), nil
	case string:
		return luaQuote(item), nil
	case json.Number:
		number, err := item.Float64()
		if math.IsNaN(number) || math.IsInf(number, 0) {
			return "", errors.New("non-finite number in Automation payload")
		}
		if err != nil {
			return "", fmt.Errorf("invalid number in Automation payload: %w", err)
		}
		return item.String(), nil
	case float64:
		if math.IsNaN(item) || math.IsInf(item, 0) {
			return "", errors.New("non-finite number in Automation payload")
		}
		return strconv.FormatFloat(item, 'g', -1, 64), nil
	case []any:
		parts := make([]string, len(item))
		for index, child := range item {
			encoded, err := luaLiteral(child)
			if err != nil {
				return "", err
			}
			parts[index] = encoded
		}
		return "{" + strings.Join(parts, ",") + "}", nil
	case map[string]any:
		keys := make([]string, 0, len(item))
		for key := range item {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			encoded, err := luaLiteral(item[key])
			if err != nil {
				return "", err
			}
			parts = append(parts, "["+luaQuote(key)+"]="+encoded)
		}
		return "{" + strings.Join(parts, ",") + "}", nil
	default:
		return "", fmt.Errorf("unsupported Automation payload type %T", value)
	}
}

func luaQuote(value string) string {
	var builder bytes.Buffer
	builder.WriteByte('"')
	for index := 0; index < len(value); index++ {
		character := value[index]
		switch character {
		case '\\', '"':
			builder.WriteByte('\\')
			builder.WriteByte(character)
		case '\n':
			builder.WriteString("\\n")
		case '\r':
			builder.WriteString("\\r")
		case '\t':
			builder.WriteString("\\t")
		default:
			if character < 32 || character == 127 {
				builder.WriteString("\\")
				builder.WriteString(fmt.Sprintf("%03d", character))
			} else {
				builder.WriteByte(character)
			}
		}
	}
	builder.WriteByte('"')
	return builder.String()
}
