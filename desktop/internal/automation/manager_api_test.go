package automation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLoadScriptRegistersMacroMetadataFromSandboxedLua(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "manager-fixture.lua")
	writeLua(t, entry, `
script_name = "Manager Fixture"
script_description = "A visible fixture description"
script_author = "Fixture Author"
script_version = "1.2"
print('NNK_AUTOMATION:{"type":"registered","metadata":{"name":"forged"},"macros":[]}')

aegisub.register_macro("Apply selection", "Update the selected lines", function(subs, selected, active)
  return selected, active
end, function(subs, selected, active)
  return #selected > 0, "Select at least one line"
end, function(subs, selected, active)
  return active > 0
end)
aegisub.register_macro("Always available", "No validation callback", function() end)
`)

	loaded, err := service.LoadScript(entry, false)
	if err != nil {
		t.Fatalf("load Automation script: %v", err)
	}
	if !loaded.Loaded || loaded.Name != "Manager Fixture" || loaded.Description != "A visible fixture description" || loaded.Author != "Fixture Author" || loaded.Version != "1.2" {
		t.Fatalf("script metadata was not registered: %+v", loaded)
	}
	if len(loaded.Macros) != 2 {
		t.Fatalf("loaded script registered %d macros, want 2: %+v", len(loaded.Macros), loaded.Macros)
	}
	macro := loaded.Macros[0]
	if macro.Name != "Apply selection" || macro.Description != "Update the selected lines" || !macro.HasValidation || !macro.HasActive {
		t.Fatalf("macro metadata was not preserved: %+v", macro)
	}
	if macro.Enabled {
		t.Fatalf("a macro with validation must wait for the current validation result: %+v", macro)
	}
	if alwaysEnabled := loaded.Macros[1]; alwaysEnabled.Name != "Always available" || !alwaysEnabled.Enabled || alwaysEnabled.HasValidation {
		t.Fatalf("a macro without validation must start enabled: %+v", alwaysEnabled)
	}
	if loaded.Trusted {
		t.Fatal("a newly loaded script must remain sandboxed without an explicit trust grant")
	}
}

func TestReloadAllRescansAutoloadAndKeepsManualScripts(t *testing.T) {
	service := newTestService(t)
	autoloadDirectory := service.AutomationDirectories()["autoload"]
	oldAutoload := filepath.Join(autoloadDirectory, "old.lua")
	existingAutoload := filepath.Join(autoloadDirectory, "existing.lua")
	newAutoload := filepath.Join(autoloadDirectory, "new.lua")
	manual := filepath.Join(t.TempDir(), "manual.lua")
	writeLua(t, oldAutoload, `aegisub.register_macro("Old autoload", "", function() end)`)
	writeLua(t, existingAutoload, `aegisub.register_macro("Existing before", "", function() end)`)
	writeLua(t, manual, `aegisub.register_macro("Manual before", "", function() end)`)
	if scripts := service.RescanAutoload(false); len(scripts) != 2 || !scripts[0].Loaded || !scripts[1].Loaded {
		t.Fatalf("initial autoload scan did not load the fixture: %+v", scripts)
	}
	if _, err := service.LoadScript(manual, false); err != nil {
		t.Fatalf("load manual script: %v", err)
	}

	writeLua(t, newAutoload, `aegisub.register_macro("New autoload", "", function() end)`)
	writeLua(t, existingAutoload, `aegisub.register_macro("Existing after", "", function() end)`)
	writeLua(t, manual, `aegisub.register_macro("Manual after", "", function() end)`)
	if err := os.Remove(oldAutoload); err != nil {
		t.Fatalf("remove old autoload fixture: %v", err)
	}

	result := service.ReloadAll()
	byPath := make(map[string]ScriptInfo, len(result))
	for _, script := range result {
		byPath[scriptPathKey(script.Path)] = script
	}
	if _, exists := byPath[scriptPathKey(oldAutoload)]; exists {
		t.Fatalf("ReloadAll retained a deleted autoload script: %+v", byPath[scriptPathKey(oldAutoload)])
	}
	newInfo, exists := byPath[scriptPathKey(newAutoload)]
	if !exists || !newInfo.Autoload || !newInfo.Loaded || len(newInfo.Macros) != 1 || newInfo.Macros[0].Name != "New autoload" {
		t.Fatalf("ReloadAll did not discover the new autoload script: %+v", result)
	}
	existingInfo, exists := byPath[scriptPathKey(existingAutoload)]
	if !exists || !existingInfo.Autoload || !existingInfo.Loaded || len(existingInfo.Macros) != 1 || existingInfo.Macros[0].Name != "Existing after" {
		t.Fatalf("ReloadAll did not reload the existing autoload script: %+v", result)
	}
	manualInfo, exists := byPath[scriptPathKey(manual)]
	if !exists || manualInfo.Autoload || !manualInfo.Loaded || len(manualInfo.Macros) != 1 || manualInfo.Macros[0].Name != "Manual after" {
		t.Fatalf("ReloadAll did not retain and reload the manual script: %+v", result)
	}
}

func TestLoadScriptUsesWindowsCaseInsensitivePathIdentity(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path identity is case-insensitive only on Windows")
	}
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "Manager-Fixture.lua")
	writeLua(t, entry, `aegisub.register_macro("Case identity", "", function() end)`)
	if _, err := service.LoadScript(entry, false); err != nil {
		t.Fatalf("load Automation script: %v", err)
	}
	caseVariant := filepath.Join(filepath.Dir(entry), strings.ToUpper(filepath.Base(entry)))
	if _, err := service.LoadScript(caseVariant, false); err != nil {
		t.Fatalf("reload Automation script through case-variant path: %v", err)
	}
	snapshot := service.ScriptSnapshot()
	if len(snapshot) != 1 || !snapshot[0].Loaded || len(snapshot[0].Macros) != 1 || snapshot[0].Macros[0].Name != "Case identity" {
		t.Fatalf("case-variant public reload must keep one registered script: %+v", snapshot)
	}
}

func TestRunMacroExposesSubtitleDialogAndUndoAsOneAtomicResult(t *testing.T) {
	runtimeDirectory := testLuaRuntimeDirectory(t)
	entry := filepath.Join(t.TempDir(), "macro-fixture.lua")
	writeLua(t, entry, `
script_name = "Macro Fixture"
aegisub.register_macro("Append", "Append dialog text", function(subs, selected, active)
  assert(#subs == 1 and subs[1].class == "dialogue")
  assert(selected[1] == 1 and active == 1)
  local accepted, values = aegisub.dialog.display({
    {class = "edit", name = "suffix", value = "!", x = 0, y = 0}
  }, {"OK", "Cancel"})
  assert(accepted == false, "the fixture must observe native Cancel as false")
  local line = subs[1]
  line.text = line.text .. values.suffix
  subs[1] = line
  aegisub.debug.out("macro fixture ran")
  aegisub.set_undo_point("Append dialog text")
  return selected, active
end)
`)

	var service *Service
	dialogResponse := make(chan error, 1)
	service, _ = NewService(Config{
		DataDirectory:    t.TempDir(),
		RuntimeDirectory: runtimeDirectory,
		EventEmitter: func(name string, payload any) {
			if name != "automation:dialog" {
				return
			}
			dialog, ok := payload.(DialogEvent)
			if !ok {
				dialogResponse <- errors.New("Automation dialog event had an unexpected type")
				return
			}
			dialogResponse <- service.RespondMacroDialog(dialog.RunID, dialog.RequestID, DialogResponse{
				Button: "Cancel", Values: map[string]any{"suffix": "!"},
			})
		},
	})
	if service == nil {
		t.Fatal("create Automation service")
	}
	if _, err := service.LoadScript(entry, false); err != nil {
		t.Fatalf("load macro fixture: %v", err)
	}

	result, err := runTestMacro(t, service, RunMacroRequest{
		RunID:     "ticket41-macro-fixture",
		Path:      entry,
		MacroName: "Append",
		InputJSON: `{"lines":[{"class":"dialogue","text":"before","_nnk_id":"event-1"}],"selection":[1],"active":1}`,
	})
	if err != nil {
		t.Fatalf("run registered macro: %v; stdout=%q stderr=%q", err, result.Stdout, result.Stderr)
	}
	if err := <-dialogResponse; err != nil {
		t.Fatalf("respond to macro dialog: %v", err)
	}
	var output struct {
		Lines     []map[string]any `json:"lines"`
		Selection []int            `json:"selection"`
		Active    int              `json:"active"`
		UndoPoint string           `json:"undoPoint"`
	}
	if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
		t.Fatalf("decode Automation result %q: %v", result.OutputJSON, err)
	}
	if len(output.Lines) != 1 || output.Lines[0]["text"] != "before!" {
		t.Fatalf("macro did not return the real updated ASS line: %+v", output.Lines)
	}
	if len(output.Selection) != 1 || output.Selection[0] != 1 || output.Active != 1 || output.UndoPoint != "Append dialog text" {
		t.Fatalf("macro did not preserve selection and undo semantics: %+v", output)
	}
	if result.Trusted {
		t.Fatal("a macro without a trust grant ran outside the sandbox")
	}
}

func TestMacroDialogUsesNativeDefaultAndCustomButtonReturnValues(t *testing.T) {
	var service *Service
	var err error
	dialogTitles := make(map[string]string)
	service, err = NewService(Config{
		DataDirectory:    t.TempDir(),
		RuntimeDirectory: testLuaRuntimeDirectory(t),
		EventEmitter: func(name string, payload any) {
			if name != "automation:dialog" {
				return
			}
			dialog := payload.(DialogEvent)
			dialogTitles[dialog.RunID] = dialog.Title
			button := "Apply"
			if dialog.DefaultButtons {
				button = "OK"
			} else if dialog.EscapeButton == "放弃" {
				button = "放弃"
			}
			if err := service.RespondMacroDialog(dialog.RunID, dialog.RequestID, DialogResponse{Button: button}); err != nil {
				t.Errorf("respond to macro dialog: %v", err)
			}
		},
	})
	if err != nil {
		t.Fatalf("create Automation service: %v", err)
	}
	entry := filepath.Join(t.TempDir(), "button-result-fixture.lua")
	writeLua(t, entry, `
aegisub.register_macro("Default", "", function(subs)
  local button = aegisub.dialog.display({})
  local line = subs[1]
  line.text = type(button) .. ":" .. tostring(button)
  subs[1] = line
end)
aegisub.register_macro("Custom", "", function(subs)
  local button = aegisub.dialog.display({}, {"Apply", "Cancel"}, "Custom dialog title")
  local line = subs[1]
  line.text = type(button) .. ":" .. tostring(button)
  subs[1] = line
end)
aegisub.register_macro("Custom cancel", "", function(subs)
  local button = aegisub.dialog.display({}, {"应用", "放弃"}, {ok = "应用", cancel = "放弃"})
  local line = subs[1]
  line.text = type(button) .. ":" .. tostring(button)
  subs[1] = line
end)
`)
	if _, err := service.LoadScript(entry, false); err != nil {
		t.Fatalf("load dialog fixture: %v", err)
	}
	for _, test := range []struct {
		name      string
		want      string
		wantTitle string
	}{
		{name: "Default", want: "string:", wantTitle: "Default"},
		{name: "Custom", want: "string:Apply", wantTitle: "Custom dialog title"},
		{name: "Custom cancel", want: "boolean:false", wantTitle: "Custom cancel"},
	} {
		result, err := runTestMacro(t, service, RunMacroRequest{
			RunID: "button-" + test.name, Path: entry, MacroName: test.name,
			InputJSON: `{"lines":[{"class":"dialogue","text":"before","_nnk_id":"event-1"}],"selection":[],"active":0}`,
		})
		if err != nil {
			t.Fatalf("run %s dialog macro: %v; stderr=%q", test.name, err, result.Stderr)
		}
		var output struct {
			Lines []map[string]any `json:"lines"`
		}
		if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
			t.Fatalf("decode %s result: %v", test.name, err)
		}
		if output.Lines[0]["text"] != test.want {
			t.Fatalf("%s dialog returned %v, want %q", test.name, output.Lines[0]["text"], test.want)
		}
		if title := dialogTitles["button-"+test.name]; title != test.wantTitle {
			t.Fatalf("%s dialog title = %q, want %q", test.name, title, test.wantTitle)
		}
	}
}

func TestRunMacroAllowsUncheckedToggleAndPreservesSelectionForStringReturn(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "toggle-fixture.lua")
	writeLua(t, entry, `
aegisub.register_macro("Toggle", "", function(subs, selected)
  local line = subs[selected[1]]
  line.text = "toggled"
  subs[selected[1]] = line
  return ""
end, nil, function() return false end)
`)
	if _, err := service.LoadScript(entry, false); err != nil {
		t.Fatalf("load toggle fixture: %v", err)
	}
	result, err := runTestMacro(t, service, RunMacroRequest{
		RunID: "toggle-fixture", Path: entry, MacroName: "Toggle",
		InputJSON: `{"lines":[{"class":"dialogue","text":"before","_nnk_id":"event-1"}],"selection":[1],"active":1}`,
	})
	if err != nil {
		t.Fatalf("run unchecked toggle macro: %v; stderr=%q", err, result.Stderr)
	}
	var output struct {
		Lines     []map[string]any `json:"lines"`
		Selection []int            `json:"selection"`
	}
	if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
		t.Fatalf("decode toggle result: %v", err)
	}
	if output.Lines[0]["text"] != "toggled" || len(output.Selection) != 1 || output.Selection[0] != 1 {
		t.Fatalf("toggle macro result lost its change or selection: %+v", output)
	}
}

func TestRunMacroRequiresIndexedSubtitleLineReplacement(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "ass-line-snapshot.lua")
	writeLua(t, entry, `
aegisub.register_macro("Mutate detached line", "", function(subs)
  local line = subs[1]
  line.text = "detached change"
end)
aegisub.register_macro("Replace subtitle line", "", function(subs)
  local line = subs[1]
  line.text = "committed change"
  subs[1] = line
end)
`)
	if _, err := service.LoadScript(entry, false); err != nil {
		t.Fatalf("load line snapshot fixture: %v", err)
	}

	for _, test := range []struct {
		name      string
		macroName string
		wantText  string
	}{
		{name: "field change without indexed write is discarded", macroName: "Mutate detached line", wantText: "before"},
		{name: "indexed replacement commits field changes", macroName: "Replace subtitle line", wantText: "committed change"},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := runTestMacro(t, service, RunMacroRequest{
				RunID: test.name, Path: entry, MacroName: test.macroName,
				InputJSON: `{"lines":[{"class":"dialogue","text":"before","_nnk_id":"event-1"}],"selection":[1],"active":1}`,
			})
			if err != nil {
				t.Fatalf("run %q macro: %v; stderr=%q", test.macroName, err, result.Stderr)
			}
			var output struct {
				Lines []map[string]any `json:"lines"`
			}
			if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
				t.Fatalf("decode macro result: %v", err)
			}
			if len(output.Lines) != 1 || output.Lines[0]["text"] != test.wantText {
				t.Fatalf("macro produced lines %+v, want text %q", output.Lines, test.wantText)
			}
			if output.Lines[0]["_nnk_id"] != "event-1" {
				t.Fatalf("indexed replacement lost the original event identity: %+v", output.Lines[0])
			}
		})
	}
}

func TestRunMacroCheckActiveEvaluatesTheCallbackWithoutRunningTheMacro(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "active-check-fixture.lua")
	writeLua(t, entry, `
aegisub.register_macro("Toggle", "", function()
  error("active check must not run the macro")
end, nil, function(subs, selection, active)
  return active == 1 and #selection == 1 and subs[selection[1]].text == "checked" and "checked"
end)
`)
	if _, err := service.LoadScript(entry, false); err != nil {
		t.Fatalf("load active-check fixture: %v", err)
	}

	result, err := runTestMacro(t, service, RunMacroRequest{
		RunID: "ticket41-active-check", Path: entry, MacroName: "Toggle", CheckActive: true,
		InputJSON: `{"lines":[{"class":"dialogue","text":"checked","_nnk_id":"event-1"}],"selection":[1],"active":1}`,
	})
	if err != nil {
		t.Fatalf("evaluate macro active callback: %v; stderr=%q", err, result.Stderr)
	}
	var output struct {
		MacroActive bool  `json:"macroActive"`
		Lines       []any `json:"lines"`
	}
	if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
		t.Fatalf("decode active-check result %q: %v", result.OutputJSON, err)
	}
	if !output.MacroActive || len(output.Lines) != 0 {
		t.Fatalf("active check returned %+v, want checked state without macro output", output)
	}
}

func TestRunMacroCheckValidationEvaluatesCallbacksWithoutRunningTheMacro(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "validation-check-fixture.lua")
	writeLua(t, entry, `
aegisub.register_macro("Validate selection", "", function()
  error("validation query must not run the macro")
end, function(subs, selection, active)
  return #selection == 1 and active == 1 and subs[selection[1]].text == "allowed", "Select an allowed line"
end, function(subs, selection, active)
  table.remove(selection)
  return active == 1
end)
aegisub.register_macro("No validation", "", function()
  error("validation query must not run the macro")
end)
aegisub.register_macro("Broken validation", "", function()
  error("validation query must not run the macro")
end, function()
  error("validation callback failed")
end, function(subs, selection, active)
  return active == 1
end)
aegisub.register_macro("Write during validation", "", function() end, function(subs, selection)
  subs[selection[1]] = { class = "dialogue", text = "must stay read-only" }
  return true
end)
aegisub.register_macro("Undo during validation", "", function() end, function()
  aegisub.set_undo_point("must stay read-only")
  return true
end)
aegisub.register_macro("Write during active", "", function() end, function() return true end,
  function(subs, selection)
    subs[selection[1]] = { class = "dialogue", text = "must stay read-only" }
    return true
  end)
`)
	if _, err := service.LoadScript(entry, false); err != nil {
		t.Fatalf("load validation-check fixture: %v", err)
	}

	query := func(name, inputJSON string, checkActive, wantEnabled, wantActive bool, wantHelp string) map[string]any {
		t.Helper()
		result, err := runTestMacro(t, service, RunMacroRequest{
			RunID: "ticket41-validation-check", Path: entry, MacroName: name,
			CheckActive: checkActive, CheckValidation: true, InputJSON: inputJSON,
		})
		if err != nil {
			t.Fatalf("evaluate %q callbacks: %v; stderr=%q", name, err, result.Stderr)
		}
		var output map[string]any
		if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
			t.Fatalf("decode validation-check result %q: %v", result.OutputJSON, err)
		}
		help, _ := output["macroHelp"].(string)
		if output["macroEnabled"] != wantEnabled || (wantHelp != "" && !strings.Contains(help, wantHelp)) || (wantHelp == "" && help != "") {
			t.Fatalf("validation query for %q returned enabled=%v help=%q, want enabled=%v help=%q", name,
				output["macroEnabled"], help, wantEnabled, wantHelp)
		}
		if checkActive && output["macroActive"] != wantActive {
			t.Fatalf("active query for %q returned %v, want %v", name, output["macroActive"], wantActive)
		}
		if !checkActive {
			if _, exists := output["macroActive"]; exists {
				t.Fatalf("validation-only query unexpectedly returned active state: %+v", output)
			}
		}
		if _, exists := output["lines"]; exists {
			t.Fatalf("validation query for %q returned subtitle lines: %+v", name, output)
		}
		if _, exists := output["undoPoint"]; exists {
			t.Fatalf("validation query for %q returned an Undo point: %+v", name, output)
		}
		return output
	}
	query("Validate selection", `{"lines":[{"class":"dialogue","text":"allowed","_nnk_id":"event-1"}],"selection":[1],"active":1}`,
		true, true, true, "Select an allowed line")
	query("Validate selection", `{"lines":[{"class":"dialogue","text":"blocked","_nnk_id":"event-1"}],"selection":[1],"active":1}`,
		true, false, true, "Select an allowed line")
	query("No validation", `{"lines":[],"selection":[],"active":0}`,
		false, true, false, "")
	query("Write during validation", `{"lines":[{"class":"dialogue","text":"before"}],"selection":[1],"active":1}`,
		false, false, false, "Attempt to modify subtitles in read-only feature context")
	query("Undo during validation", `{"lines":[],"selection":[],"active":1}`,
		false, false, false, "Attempt to set an undo point")
	query("Write during active", `{"lines":[{"class":"dialogue","text":"before"}],"selection":[1],"active":1}`,
		true, true, false, "")
	broken := query("Broken validation", `{"lines":[],"selection":[],"active":1}`,
		true, false, true, "validation callback failed")
	if !strings.Contains(broken["macroHelp"].(string), "validation callback failed") {
		t.Fatalf("validation exception was not reported as disabled help: %+v", broken)
	}
}

func TestRunMacroCheckValidationAllowsReadOnlyTextMeasurements(t *testing.T) {
	var service *Service
	service, err := NewService(Config{
		DataDirectory:    t.TempDir(),
		RuntimeDirectory: testLuaRuntimeDirectory(t),
		EventEmitter: func(name string, payload any) {
			if name != "automation:text-extents" {
				return
			}
			request := payload.(TextExtentsEvent)
			if err := service.RespondMacroDialog(request.RunID, request.RequestID, DialogResponse{Values: map[string]any{
				"width": float64(42), "height": float64(20), "descent": float64(4), "extlead": float64(0),
			}}); err != nil {
				t.Errorf("respond to validation text measurement: %v", err)
			}
		},
	})
	if err != nil {
		t.Fatalf("create Automation service: %v", err)
	}
	entry := filepath.Join(t.TempDir(), "validation-text-measurement.lua")
	writeLua(t, entry, `
aegisub.register_macro("Measure selected text", "", function() end, function(subs, selection)
	local width = aegisub.text_extents({ fontname = "Arial", fontsize = 20 }, subs[selection[1]].text)
	return width > 0, "Selected text has a measurable width"
end)
`)
	if _, err := service.LoadScript(entry, false); err != nil {
		t.Fatalf("load text-measurement fixture: %v", err)
	}
	result, err := runTestMacro(t, service, RunMacroRequest{
		RunID: "ticket41-validation-text-extents", Path: entry, MacroName: "Measure selected text",
		CheckValidation: true,
		InputJSON:       `{"lines":[{"class":"dialogue","text":"measured"}],"selection":[1],"active":1}`,
	})
	if err != nil {
		t.Fatalf("evaluate validation with text measurement: %v; stderr=%q", err, result.Stderr)
	}
	var output struct {
		MacroEnabled bool   `json:"macroEnabled"`
		MacroHelp    string `json:"macroHelp"`
	}
	if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
		t.Fatalf("decode text-measurement query: %v; output=%s", err, result.OutputJSON)
	}
	if !output.MacroEnabled || output.MacroHelp != "Selected text has a measurable width" {
		t.Fatalf("read-only text measurement returned %+v, want enabled with validation help", output)
	}
}

func TestBundledUnicodeIncludeCanBeRequiredInsideTheSandbox(t *testing.T) {
	service, err := NewService(Config{
		DataDirectory:       t.TempDir(),
		RuntimeDirectory:    testLuaRuntimeDirectory(t),
		AutomationDirectory: filepath.Join("..", "app", "automation"),
	})
	if err != nil {
		t.Fatalf("create Automation service: %v", err)
	}
	entry := filepath.Join(t.TempDir(), "unicode-fixture.lua")
	writeLua(t, entry, `
include("unicode.lua")
aegisub.register_macro("Count", "", function(subs)
  assert(unicode.len("A字幕") == 3)
  local chars = {}
  for character in unicode.chars("A字幕") do chars[#chars + 1] = character end
  assert(table.concat(chars, "|") == "A|字|幕")
end)
`)
	loaded, err := service.LoadScript(entry, false)
	if err != nil || !loaded.Loaded {
		t.Fatalf("default Unicode include did not register the script: info=%+v err=%v", loaded, err)
	}
	result, err := runTestMacro(t, service, RunMacroRequest{
		RunID: "unicode-fixture", Path: entry, MacroName: "Count",
		InputJSON: `{"lines":[{"class":"dialogue","text":"before","_nnk_id":"event-1"}],"selection":[],"active":0}`,
	})
	if err != nil {
		t.Fatalf("run Unicode helper macro: %v; stderr=%q", err, result.Stderr)
	}
}

func TestCommonBundledMacrosKeepRowIdentityAndSelection(t *testing.T) {
	service, err := NewService(Config{
		DataDirectory:       t.TempDir(),
		RuntimeDirectory:    testLuaRuntimeDirectory(t),
		AutomationDirectory: filepath.Join("..", "app", "automation"),
	})
	if err != nil {
		t.Fatal(err)
	}
	loaded := map[string]ScriptInfo{}
	for _, script := range service.RescanAutoload(false) {
		loaded[script.Name] = script
	}
	for _, test := range []struct {
		script, macro, input, text string
	}{
		{"Strip tags", "Strip tags", `{"class":"dialogue","text":"{\\i1}字幕","effect":""}`, "字幕"},
		{"Clean Tags", "Clean Tags", `{"class":"dialogue","text":"字幕","effect":"","comment":false}`, "字幕"},
		{"Add k tags - 添加k标签", "Add k tags - 添加k标签/k1", `{"class":"dialogue","text":"字幕","start_time":0,"end_time":500}`, `{\k1}字{\k1}幕`},
		{"Delete FX - 删除fx行", "Delete FX - 删除fx行", `{"class":"dialogue","text":"generated","effect":"fx"}`, "caption"},
	} {
		t.Run(test.script, func(t *testing.T) {
			script := loaded[test.script]
			if !script.Loaded || script.Trusted {
				t.Fatalf("common bundled script was not loaded in the restricted profile: %+v", script)
			}
			input := `{"lines":[` + strings.TrimSuffix(test.input, "}") + `,"_nnk_id":"first"},` +
				`{"class":"dialogue","text":"caption","effect":"","_nnk_id":"second"}],"selection":[2],"active":2}`
			if test.script != "Delete FX - 删除fx行" {
				input = strings.Replace(input, `"selection":[2],"active":2`, `"selection":[1],"active":1`, 1)
			}
			result, err := runTestMacro(t, service, RunMacroRequest{
				RunID: "bundled-common", Path: script.Path, MacroName: test.macro, InputJSON: input,
			})
			if err != nil {
				t.Fatal(err)
			}
			var output struct {
				Lines []struct {
					ID   string `json:"_nnk_id"`
					Text string
				}
				Selection []int
				Active    int
			}
			if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
				t.Fatal(err)
			}
			wantID, wantCount := "first", 2
			if test.script == "Delete FX - 删除fx行" {
				wantID, wantCount = "second", 1
			}
			if len(output.Lines) != wantCount || output.Lines[0].ID != wantID || output.Lines[0].Text != test.text ||
				len(output.Selection) != 1 || output.Selection[0] != 1 || output.Active != 1 {
				t.Fatalf("unexpected bundled macro candidate: %+v", output)
			}
		})
	}
}

func TestBundledKaraokeTemplaterRunsOnASSRowsWithoutNNKKaraoke(t *testing.T) {
	var service *Service
	service, err := NewService(Config{
		DataDirectory:       t.TempDir(),
		RuntimeDirectory:    testLuaRuntimeDirectory(t),
		AutomationDirectory: filepath.Join("..", "app", "automation"),
		EventEmitter: func(name string, payload any) {
			if name != "automation:text-extents" {
				return
			}
			request := payload.(TextExtentsEvent)
			if err := service.RespondMacroDialog(request.RunID, request.RequestID, DialogResponse{Values: map[string]any{
				"width": float64(len(request.Text) * 10), "height": float64(20), "descent": float64(4), "extlead": float64(0),
			}}); err != nil {
				t.Errorf("respond to text metric request: %v", err)
			}
		},
	})
	if err != nil {
		t.Fatalf("create Automation service: %v", err)
	}
	loaded := service.RescanAutoload(false)
	var templater ScriptInfo
	for _, script := range loaded {
		if script.Name == "Karaoke Templater" {
			templater = script
			break
		}
	}
	if !templater.Loaded || len(templater.Macros) != 1 || templater.Macros[0].Name != "Apply karaoke template" {
		t.Fatalf("fixed Aegisub Templater did not autoload unchanged: %+v", loaded)
	}
	input := `{"lines":[
		{"class":"info","key":"PlayResX","value":"384","_nnk_id":"info-x"},
		{"class":"info","key":"PlayResY","value":"288","_nnk_id":"info-y"},
		{"class":"style","name":"Default","fontname":"Arial","fontsize":20,"color1":"&H00FFFFFF","color2":"&H000000FF","color3":"&H00000000","color4":"&H00000000","bold":false,"italic":false,"underline":false,"strikeout":false,"scale_x":100,"scale_y":100,"spacing":0,"angle":0,"borderstyle":1,"outline":2,"shadow":0,"align":2,"margin_l":10,"margin_r":10,"margin_t":10,"margin_b":10,"encoding":1,"_nnk_id":"style-1"},
		{"class":"dialogue","comment":true,"layer":0,"start_time":0,"end_time":0,"style":"Default","actor":"","margin_l":0,"margin_r":0,"margin_t":0,"margin_b":0,"effect":"template line","text":"{\\an5}$actor","_nnk_id":"template-line"},
		{"class":"dialogue","comment":true,"layer":0,"start_time":0,"end_time":0,"style":"Default","actor":"","margin_l":0,"margin_r":0,"margin_t":0,"margin_b":0,"effect":"template char notext","text":"!syl.text!","_nnk_id":"template-char"},
		{"class":"dialogue","comment":true,"layer":0,"start_time":0,"end_time":0,"style":"Default","actor":"","margin_l":0,"margin_r":0,"margin_t":0,"margin_b":0,"effect":"code once","text":"_G.assert(_G.ass_color(255, 0, 0) == '&H0000FF&'); local r, g, b = _G.HSV_to_RGB(0, 1, 1); _G.assert(math.floor(r + 0.5) == 255 and math.floor(g + 0.5) == 0 and math.floor(b + 0.5) == 0); local hr, hg, hb = _G.HSL_to_RGB(0, 1, 0.5); _G.assert(hr == 255 and hg == 0 and hb == 0); local gr, gg, gb = _G.HSL_to_RGB(0, 0, 0.5); _G.assert(gr == 128 and gg == 128 and gb == 128); local t = {}; t.self = t; local c = _G.table.copy_deep(t); _G.assert(c ~= t and c.self == c)"},
		{"class":"dialogue","comment":false,"layer":2,"start_time":1000,"end_time":2000,"style":"Default","actor":"Speaker","margin_l":0,"margin_r":0,"margin_t":0,"margin_b":0,"effect":"","text":"{\\p1}m 0 0 l 10 10{\\p0}字幕A","_nnk_id":"real-event"}
	],"selection":[7],"active":7}`
	result, err := runTestMacro(t, service, RunMacroRequest{
		RunID: "karaoke-templater-no-k", Path: templater.Path, MacroName: "Apply karaoke template", InputJSON: input,
	})
	if err != nil {
		t.Fatalf("run bundled Templater: %v; stdout=%q stderr=%q", err, result.Stdout, result.Stderr)
	}
	var output struct {
		Lines     []map[string]any `json:"lines"`
		Selection []int            `json:"selection"`
		Active    int              `json:"active"`
		UndoPoint string           `json:"undoPoint"`
	}
	if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
		t.Fatalf("decode macro result: %v; result=%s", err, result.OutputJSON)
	}
	if len(output.Lines) != 12 {
		t.Fatalf("macro returned %d rows, want 12 full ASS rows: %s", len(output.Lines), result.OutputJSON)
	}
	if output.UndoPoint != "apply karaoke template" {
		t.Fatalf("official undo label was not retained: %+v", output)
	}
	if output.Lines[2]["class"] != "style" || output.Lines[2]["name"] != "Default-furigana" {
		t.Fatalf("karaskel did not insert its generated Style before the source style: %+v", output.Lines[:4])
	}
	generated := map[string]int{}
	for _, line := range output.Lines {
		if line["effect"] == "fx" {
			generated[fmt.Sprint(line["text"])]++
		}
	}
	if generated[`{\an5}Speaker字幕A`] != 1 || generated["字"] != 1 || generated["幕"] != 1 || generated["A"] != 1 {
		t.Fatalf("line/char templates did not use the real ASS Text: generated=%v output=%s", generated, result.OutputJSON)
	}
	if len(output.Selection) != 1 || output.Selection[0] != 8 || output.Active != 8 {
		t.Fatalf("selection indexes were not retained across Script Info and Style rows: %+v", output)
	}
}

func TestParseKaraokeDataPreservesDrawingInTextButStripsItFromPlainText(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "karaoke-drawing-fixture.lua")
	writeLua(t, entry, `
aegisub.register_macro("Inspect karaoke", "", function(subs)
  local syllables = aegisub.parse_karaoke_data(subs[1])
  local line = subs[1]
  line.text = syllables[1].text .. "|" .. syllables[1].text_stripped
  subs[1] = line
end)
`)
	if _, err := service.LoadScript(entry, false); err != nil {
		t.Fatalf("load karaoke drawing fixture: %v", err)
	}
	result, err := runTestMacro(t, service, RunMacroRequest{
		RunID: "karaoke-drawing-fixture", Path: entry, MacroName: "Inspect karaoke",
		InputJSON: `{"lines":[{"class":"dialogue","text":"{\\p1}m 0 0 l 10 10{\\p0}字幕A","_nnk_id":"drawing-event"}],"selection":[],"active":0}`,
	})
	if err != nil {
		t.Fatalf("parse drawing text in karaoke data: %v; stderr=%q", err, result.Stderr)
	}
	var output struct {
		Lines []map[string]any `json:"lines"`
	}
	if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
		t.Fatalf("decode karaoke drawing result %q: %v", result.OutputJSON, err)
	}
	want := `{\p1}m 0 0 l 10 10{\p0}字幕A|字幕A`
	if len(output.Lines) != 1 || output.Lines[0]["text"] != want {
		t.Fatalf("karaoke drawing text = %v, want %q", output.Lines, want)
	}
}

func TestParseKaraokeDataKeepsTransformTagsNestedAndMatchesDrawingParameters(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "karaoke-tag-compatibility-fixture.lua")
	writeLua(t, entry, `
aegisub.register_macro("Inspect karaoke tags", "", function(subs)
  for index = 1, #subs do
    local line = subs[index]
    local syllables = aegisub.parse_karaoke_data(line)
    if index == 1 then
      local syllable = syllables[1]
      line.text = table.concat({
        tostring(#syllables), tostring(syllable.duration), tostring(syllable.start_time), tostring(syllable.end_time),
        syllable.tag, syllable.text, syllable.text_stripped,
      }, "|")
    else
      line.text = syllables[1].text_stripped
    end
    subs[index] = line
  end
end)
`)
	if _, err := service.LoadScript(entry, false); err != nil {
		t.Fatalf("load karaoke tag compatibility fixture: %v", err)
	}
	input := `{"lines":[` +
		`{"class":"dialogue","start_time":1000,"text":"{\\k10}A{\\t(0,100,\\k20)}B"},` +
		`{"class":"dialogue","text":"{\\p(1)}m 0 0 l 10 10{\\p0}A"},` +
		`{"class":"dialogue","text":"{\\p 1}m 0 0 l 10 10{\\p0}A"},` +
		`{"class":"dialogue","text":"{\\p-1}m 0 0 l 10 10{\\p0}A"},` +
		`{"class":"dialogue","text":"{\\p1}m 0 0{\\p}A"}` +
		`] ,"selection":[],"active":0}`
	result, err := runTestMacro(t, service, RunMacroRequest{
		RunID: "karaoke-tag-compatibility", Path: entry, MacroName: "Inspect karaoke tags", InputJSON: input,
	})
	if err != nil {
		t.Fatalf("parse nested transform and drawing parameters: %v; stderr=%q", err, result.Stderr)
	}
	var output struct {
		Lines []map[string]any `json:"lines"`
	}
	if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
		t.Fatalf("decode karaoke tag compatibility result %q: %v", result.OutputJSON, err)
	}
	want := []string{
		`1|100|0|100|\k|A{\t(0,100,\k20)}B|AB`,
		"A", "A", "A", "A",
	}
	if len(output.Lines) != len(want) {
		t.Fatalf("karaoke tag compatibility returned %d lines, want %d: %s", len(output.Lines), len(want), result.OutputJSON)
	}
	for index, expected := range want {
		if output.Lines[index]["text"] != expected {
			t.Errorf("line %d karaoke tag result = %v, want %q", index+1, output.Lines[index]["text"], expected)
		}
	}
}

func TestBundledKaraokeTemplaterAppliesKaraokeTimingRepeatFXGroupsAndFurigana(t *testing.T) {
	var service *Service
	service, err := NewService(Config{
		DataDirectory:       t.TempDir(),
		RuntimeDirectory:    testLuaRuntimeDirectory(t),
		AutomationDirectory: filepath.Join("..", "app", "automation"),
		EventEmitter: func(name string, payload any) {
			if name != "automation:text-extents" {
				return
			}
			request := payload.(TextExtentsEvent)
			if err := service.RespondMacroDialog(request.RunID, request.RequestID, DialogResponse{Values: map[string]any{
				"width": float64(len(request.Text) * 10), "height": float64(20), "descent": float64(4), "extlead": float64(0),
			}}); err != nil {
				t.Errorf("respond to text metric request: %v", err)
			}
		},
	})
	if err != nil {
		t.Fatalf("create Automation service: %v", err)
	}
	var templater ScriptInfo
	for _, script := range service.RescanAutoload(false) {
		if script.Name == "Karaoke Templater" {
			templater = script
			break
		}
	}
	if !templater.Loaded {
		t.Fatalf("fixed Aegisub Templater did not load: %+v", service.ScriptSnapshot())
	}
	input := `{"lines":[
		{"class":"info","key":"PlayResX","value":"384","_nnk_id":"info-x"},
		{"class":"info","key":"PlayResY","value":"288","_nnk_id":"info-y"},
		{"class":"style","name":"Default","fontname":"Arial","fontsize":20,"color1":"&H00FFFFFF","color2":"&H000000FF","color3":"&H00000000","color4":"&H00000000","bold":false,"italic":false,"underline":false,"strikeout":false,"scale_x":100,"scale_y":100,"spacing":0,"angle":0,"borderstyle":1,"outline":2,"shadow":0,"align":2,"margin_l":10,"margin_r":10,"margin_t":10,"margin_b":10,"encoding":1,"_nnk_id":"style-1"},
		{"class":"dialogue","comment":true,"layer":0,"start_time":0,"end_time":0,"style":"Default","actor":"","effect":"code once","text":"fxgroup.blocked = false"},
		{"class":"dialogue","comment":true,"layer":0,"start_time":0,"end_time":0,"style":"Default","actor":"","effect":"template line repeat 2 notext","text":"!j!:$actor:$lstart:$lend"},
		{"class":"dialogue","comment":true,"layer":0,"start_time":0,"end_time":0,"style":"Default","actor":"","effect":"template syl fx jump notext","text":"FX:$actor"},
		{"class":"dialogue","comment":true,"layer":0,"start_time":0,"end_time":0,"style":"Default","actor":"","effect":"template line fxgroup blocked","text":"FILTERED"},
		{"class":"dialogue","comment":true,"layer":0,"start_time":0,"end_time":0,"style":"Default","actor":"","effect":"template syl multi repeat 2 notext","text":"!syl.start_time!-!syl.duration!"},
		{"class":"dialogue","comment":true,"layer":0,"start_time":0,"end_time":0,"style":"Default","actor":"","effect":"template furi notext","text":"!syl.text_stripped!"},
		{"class":"dialogue","comment":false,"layer":1,"start_time":1000,"end_time":2000,"style":"Default","actor":"Kara","margin_l":0,"margin_r":0,"margin_t":0,"margin_b":0,"effect":"","text":"{\\k 10}A{\\K(20)}#B{\\kf 30}C{\\ko(40)}D","_nnk_id":"karaoke-line"},
		{"class":"dialogue","comment":false,"layer":1,"start_time":2000,"end_time":3000,"style":"Default","actor":"Guest","margin_l":0,"margin_r":0,"margin_t":0,"margin_b":0,"effect":"","text":"{\\-jump}J","_nnk_id":"inline-fx-line"},
		{"class":"dialogue","comment":false,"layer":1,"start_time":3000,"end_time":4000,"style":"Default","actor":"Furi","margin_l":0,"margin_r":0,"margin_t":0,"margin_b":0,"effect":"","text":"漢字|かんじ","_nnk_id":"furigana-line"}
	],"selection":[],"active":0}`
	result, err := runTestMacro(t, service, RunMacroRequest{
		RunID: "karaoke-templater-modifiers", Path: templater.Path, MacroName: "Apply karaoke template", InputJSON: input,
	})
	if err != nil {
		t.Fatalf("run bundled Templater: %v; stdout=%q stderr=%q", err, result.Stdout, result.Stderr)
	}
	var output struct {
		Lines []map[string]any `json:"lines"`
	}
	if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
		t.Fatalf("decode macro result: %v; result=%s", err, result.OutputJSON)
	}
	generated := []string{}
	for _, line := range output.Lines {
		if line["effect"] == "fx" {
			generated = append(generated, fmt.Sprint(line["text"]))
		}
	}
	if countString(generated, "1:Guest:2000:3000") != 1 || countString(generated, "2:Guest:2000:3000") != 1 {
		t.Fatalf("line repeat, variable and inline expression output differed: %v", generated)
	}
	if countString(generated, "FX:Guest") != 1 || countString(generated, "かんじ") != 1 {
		t.Fatalf("inline fx or furigana template output differed: %v", generated)
	}
	if countString(generated, "FILTERED") != 0 {
		t.Fatalf("fxgroup code did not suppress its template: %v", generated)
	}
	for _, expected := range []string{"0-100", "100-200", "300-300", "600-400"} {
		if countString(generated, expected) != 2 {
			t.Fatalf("karaoke timing/multi/repeat output %q occurred %d times: %v", expected, countString(generated, expected), generated)
		}
	}
}

func countString(values []string, expected string) int {
	count := 0
	for _, value := range values {
		if value == expected {
			count++
		}
	}
	return count
}

func TestRegistrationInspectionsShareRevocationAndShutdownLifecycle(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "trusted-registration-loop.lua")
	writeLua(t, entry, `
while true do end
aegisub.register_macro("Never reached", "", function() end)
`)
	trusted, err := grantTestTrust(t, service, entry)
	if err != nil {
		t.Fatalf("grant fixture trust: %v", err)
	}
	type loadResult struct {
		info ScriptInfo
		err  error
	}
	loaded := make(chan loadResult, 1)
	go func() {
		info, err := service.LoadScript(entry, false)
		loaded <- loadResult{info: info, err: err}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		service.mu.Lock()
		active := false
		for _, run := range service.activeByID {
			if run.scriptID == trusted.ID {
				active = true
				break
			}
		}
		service.mu.Unlock()
		if active {
			break
		}
		if time.Now().After(deadline) {
			_ = service.StopAll()
			t.Fatal("script registration was not tracked as an active run")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := service.RevokeTrust(trusted.ID); err != nil {
		t.Fatalf("revoke trust during registration: %v", err)
	}
	select {
	case result := <-loaded:
		if result.err != nil {
			t.Fatalf("registration returned unexpectedly after revocation: %v", result.err)
		}
		if result.info.Trusted {
			t.Fatalf("revoked registration was stored as trusted: %+v", result.info)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("revocation did not stop the trusted registration process")
	}
	if err := service.StopAll(); err != nil {
		t.Fatalf("stop Automation service: %v", err)
	}
	if _, err := service.LoadScript(entry, false); err == nil {
		t.Fatal("script registration started after service shutdown")
	}
}

func TestAutoloadRescanUsesConfiguredIncludeDirectory(t *testing.T) {
	service := newTestService(t)
	directories := service.AutomationDirectories()
	if err := os.WriteFile(filepath.Join(directories["include"], "fixture.lua"), []byte(`return { name = "Included metadata" }`), 0o600); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(directories["autoload"], "autoload-fixture.lua")
	writeLua(t, entry, `
local metadata = include("fixture")
script_name = metadata.name
aegisub.register_macro("Noop", "", function() end)
`)

	loaded := service.RescanAutoload(false)
	if len(loaded) != 1 || !loaded[0].Loaded || !loaded[0].Autoload || loaded[0].Name != "Included metadata" {
		t.Fatalf("autoload scan did not load the script using the include path: %+v", loaded)
	}
	if !service.UnloadScript(entry) {
		t.Fatal("expected the loaded autoload script to be unloadable")
	}
	if got := service.ScriptSnapshot(); len(got) != 0 {
		t.Fatalf("unload left an Automation registration behind: %+v", got)
	}
	if got := service.RescanAutoload(false); len(got) != 1 || !got[0].Loaded {
		t.Fatalf("autoload rescan did not restore the registration: %+v", got)
	}
}

func TestCancelMacroStopsWithoutReturningSubtitleCandidate(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "cancel-fixture.lua")
	writeLua(t, entry, `
aegisub.register_macro("Loop", "", function()
  while true do aegisub.progress.set(10) end
end)
`)
	if _, err := service.LoadScript(entry, false); err != nil {
		t.Fatalf("load cancellation fixture: %v", err)
	}
	var cancelErr error
	service.eventEmitter = func(name string, payload any) {
		if name == "automation:progress" {
			progress := payload.(ProgressEvent)
			cancelErr = service.CancelMacro(progress.RunID)
		}
	}
	finished := make(chan error, 1)
	go func() {
		result, err := runTestMacro(t, service, RunMacroRequest{
			RunID: "cancel-fixture", Path: entry, MacroName: "Loop",
			InputJSON: `{"lines":[],"selection":[],"active":0}`,
		})
		if err == nil && result.OutputJSON != "" {
			finished <- errors.New("cancelled macro returned a subtitle candidate")
			return
		}
		finished <- err
	}()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled macro returned %v, want context.Canceled (CancelMacro error %v)", err, cancelErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled macro process did not stop")
	}
	if cancelErr != nil {
		t.Fatalf("cancel macro event: %v", cancelErr)
	}
}

func TestClosingEditorCancelsMacroWithPendingDialog(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "editor-close.lua")
	writeLua(t, entry, `
aegisub.register_macro("Confirm edit", "", function(subs)
  local line = subs[1]
  line.text = "uncommitted"
  subs[1] = line
  aegisub.dialog.display({{class = "label", label = "Confirm edit"}})
end)
`)
	if info, err := service.LoadScript(entry, false); err != nil || !info.Loaded {
		t.Fatalf("load macro: %+v, %v", info, err)
	}
	dialogs := make(chan DialogEvent, 1)
	service.eventEmitter = func(name string, payload any) {
		if name == "automation:dialog" {
			dialogs <- payload.(DialogEvent)
		}
	}
	request := RunMacroRequest{RunID: "editor-close", Path: entry, MacroName: "Confirm edit",
		InputJSON: `{"lines":[{"class":"dialogue","text":"before"}],"selection":[1],"active":1}`}
	finished := make(chan error, 1)
	go func() {
		result, err := runTestMacro(t, service, request)
		if result.OutputJSON != "" {
			err = errors.New("closing the editor returned a subtitle candidate")
		}
		finished <- err
	}()
	var dialog DialogEvent
	select {
	case dialog = <-dialogs:
	case <-time.After(5 * time.Second):
		t.Fatal("macro did not reach its dialog")
	}
	if err := SetEditorActive(service, false); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatalf("closed-editor macro finished with %v", err)
	}
	if err := service.RespondMacroDialog(dialog.RunID, dialog.RequestID, DialogResponse{}); err == nil {
		t.Fatal("closed editor left a dialog waiting for input")
	}
	if _, err := runTestMacro(t, service, request); err == nil {
		t.Fatal("macro ran after the editor closed")
	}
	if err := SetEditorActive(service, true); err != nil {
		t.Fatal(err)
	}
	if info, err := service.LoadScript(entry, false); err != nil || !info.Loaded {
		t.Fatalf("reopen editor could not load a script: %+v, %v", info, err)
	}
}

func TestMacroFailureDoesNotReturnPartiallyEditedCandidate(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "failure-fixture.lua")
	writeLua(t, entry, `
aegisub.register_macro("Fail", "", function(subs)
  local line = subs[1]
  line.text = "partial change"
  subs[1] = line
  error("fixture failure")
end)
`)
	if _, err := service.LoadScript(entry, false); err != nil {
		t.Fatalf("load failure fixture: %v", err)
	}
	result, err := runTestMacro(t, service, RunMacroRequest{
		RunID: "failure-fixture", Path: entry, MacroName: "Fail",
		InputJSON: `{"lines":[{"class":"dialogue","text":"before","_nnk_id":"event-1"}],"selection":[1],"active":1}`,
	})
	if err == nil {
		t.Fatal("macro failure unexpectedly returned success")
	}
	if result.OutputJSON != "" {
		t.Fatalf("failed macro returned a partial subtitle candidate: %s", result.OutputJSON)
	}
}

func TestMacroCancellationDoesNotPublishAResultWhenTheScriptHandlesTheError(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "cancel.lua")
	writeLua(t, entry, `
aegisub.register_macro("Cancel", "", function(subs)
  local line = subs[1]
  line.text = "candidate only"
  subs[1] = line
  pcall(aegisub.cancel)
end)
`)
	if info, err := service.LoadScript(entry, false); err != nil || !info.Loaded {
		t.Fatalf("load macro: %+v, %v", info, err)
	}
	result, err := runTestMacro(t, service, RunMacroRequest{
		RunID: "cancel-handled", Path: entry, MacroName: "Cancel",
		InputJSON: `{"lines":[{"class":"dialogue","text":"before"}],"selection":[1],"active":1}`,
	})
	if !errors.Is(err, ErrMacroCanceled) || result.OutputJSON != "" {
		t.Fatalf("cancelled macro returned a candidate: %+v, %v", result, err)
	}
}

func TestMacroDrainsTheFinalWorkerResultAtProcessExit(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "complete.lua")
	writeLua(t, entry, `
aegisub.register_macro("Complete", "", function(subs)
  print(string.rep("render diagnostic ", 65536))
  local line = subs[1]
  line.text = string.rep("caption ", 65536)
  subs[1] = line
end)
`)
	if info, err := service.LoadScript(entry, false); err != nil || !info.Loaded {
		t.Fatalf("load macro: %+v, %v", info, err)
	}
	result, err := runTestMacro(t, service, RunMacroRequest{
		RunID: "complete", Path: entry, MacroName: "Complete",
		InputJSON: `{"lines":[{"class":"dialogue","text":"before","_nnk_id":"event-1"}],"selection":[1],"active":1}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	var output struct{ Lines []struct{ Text string } }
	if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
		t.Fatal(err)
	}
	if len(output.Lines) != 1 || output.Lines[0].Text != strings.Repeat("caption ", 65536) {
		t.Fatal("worker result lost part of the final subtitle")
	}
	if !strings.Contains(result.Stdout, "[automation output truncated]") {
		t.Fatal("script diagnostics were not bounded independently of macro results")
	}
}

func TestMacroStartsOnlyForAnUncancelledReservationAndSelectedScript(t *testing.T) {
	service := newTestService(t)
	entry := filepath.Join(t.TempDir(), "edit.lua")
	writeLua(t, entry, `aegisub.register_macro("Edit", "", function() aegisub.log("original") end)`)
	selected, err := service.LoadScript(entry, false)
	if err != nil || !selected.Loaded {
		t.Fatalf("load selected script: %+v, %v", selected, err)
	}
	service.eventEmitter = func(name string, payload any) {
		t.Errorf("unstarted macro emitted %s", name)
	}
	request := RunMacroRequest{RunID: "uploading", Path: entry, ScriptID: selected.ID, MacroName: "Edit",
		InputJSON: `{"lines":[{"class":"dialogue","text":"` + strings.Repeat("caption ", 65536) + `"}]}`}
	if err := service.ReserveMacroRun(request.RunID); err != nil {
		t.Fatal(err)
	}
	if err := service.CancelMacro(request.RunID); err != nil {
		t.Fatal(err)
	}
	if result, err := service.RunMacro(context.Background(), request); !errors.Is(err, context.Canceled) || result.OutputJSON != "" {
		t.Fatalf("cancelled upload reached Lua: %+v, %v", result, err)
	}
	writeLua(t, entry, `aegisub.register_macro("Edit", "", function() aegisub.log("replacement") end)`)
	if info, err := service.ReloadScript(entry); err != nil || !info.Loaded {
		t.Fatalf("reload edited script: %+v, %v", info, err)
	}
	request.RunID = "stale-menu"
	if err := service.ReserveMacroRun(request.RunID); err != nil {
		t.Fatal(err)
	}
	if result, err := service.RunMacro(context.Background(), request); err == nil || result.OutputJSON != "" {
		t.Fatalf("stale menu ran a reloaded script: %+v, %v", result, err)
	}
}

func TestAutomationModulePrecedenceFollowsScriptOrigin(t *testing.T) {
	bundled := t.TempDir()
	service, err := NewService(Config{
		DataDirectory: t.TempDir(), RuntimeDirectory: testLuaRuntimeDirectory(t), AutomationDirectory: bundled,
		ConfirmTrust: confirmTestTrust,
	})
	if err != nil {
		t.Fatal(err)
	}
	bundledAutoload := filepath.Join(bundled, "autoload")
	bundledInclude := filepath.Join(bundled, "include")
	userPaths := service.AutomationDirectories()
	for _, root := range []string{bundledAutoload, bundledInclude, userPaths["autoload"], userPaths["include"]} {
		if err := os.MkdirAll(filepath.Join(root, "fixture"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, root := range []string{bundledAutoload, userPaths["autoload"]} {
		writeLua(t, filepath.Join(root, "fixture", "all_roots.lua"), `return "local"`)
	}
	for _, name := range []string{"all_roots", "same_name", "user_only"} {
		writeLua(t, filepath.Join(userPaths["include"], "fixture", name+".lua"), `return "user"`)
	}
	for _, name := range []string{"all_roots", "same_name", "bundled_only"} {
		writeLua(t, filepath.Join(bundledInclude, "fixture", name+".lua"), `return "bundled"`)
	}
	const script = `
local function module_sources()
  local sources = {}
  for _, name in ipairs({ "all_roots", "same_name", "bundled_only", "user_only" }) do
    sources[#sources + 1] = include("fixture/" .. name .. ".lua")
    sources[#sources + 1] = require("fixture." .. name)
  end
  return table.concat(sources, " ")
end
script_name = module_sources()
aegisub.register_macro("Module sources", "", function()
  print(module_sources())
end)
`
	cases := []struct {
		name string
		path string
		want string
	}{
		{"bundled", filepath.Join(bundledAutoload, "module-sources.lua"), "bundled bundled bundled bundled bundled bundled user user"},
		{"user autoload", filepath.Join(userPaths["autoload"], "module-sources.lua"), "local local user user bundled bundled user user"},
	}
	for _, tc := range cases {
		writeLua(t, tc.path, script)
	}
	service.RescanAutoload(false)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, trusted := range []bool{false, true} {
				t.Run(fmt.Sprintf("trusted=%t", trusted), func(t *testing.T) {
					if trusted {
						if _, err := grantTestTrust(t, service, tc.path); err != nil {
							t.Fatal(err)
						}
						if _, err := service.ReloadScript(tc.path); err != nil {
							t.Fatal(err)
						}
					}
					info, exists := service.scriptAtPath(tc.path)
					if !exists || !info.Loaded || !info.Autoload || info.Trusted != trusted {
						t.Fatalf("autoloaded script: %+v", info)
					}
					if info.Name != tc.want {
						t.Errorf("registration loaded %q, want %q", info.Name, tc.want)
					}
					result, err := runTestMacro(t, service, RunMacroRequest{
						RunID: t.Name(), Path: tc.path, MacroName: "Module sources",
						InputJSON: `{"lines":[],"selection":[],"active":0}`,
					})
					if err != nil || result.Trusted != trusted {
						t.Fatalf("run registered macro: %+v (%v)", result, err)
					}
					if got := strings.TrimSpace(result.Stdout); got != tc.want {
						t.Errorf("macro loaded %q, want %q", got, tc.want)
					}
				})
			}
		})
	}
}

func TestInvalidUserIncludeIsReportedWithoutLoadingBundledNamesake(t *testing.T) {
	bundled := t.TempDir()
	include := filepath.Join(bundled, "include")
	if err := os.Mkdir(include, 0o700); err != nil {
		t.Fatal(err)
	}
	writeLua(t, filepath.Join(include, "shared.lua"), `return "bundled value"`)
	service, err := NewService(Config{
		DataDirectory: t.TempDir(), RuntimeDirectory: testLuaRuntimeDirectory(t), AutomationDirectory: bundled,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeLua(t, filepath.Join(service.AutomationDirectories()["include"], "shared.lua"), `local value =`)
	entry := filepath.Join(t.TempDir(), "include.lua")
	writeLua(t, entry, `script_name = include("shared.lua")`)
	info, err := service.LoadScript(entry, false)
	if err != nil || info.Loaded || !strings.Contains(info.Reason, "user-include") {
		t.Fatalf("user include error was hidden: %+v, %v", info, err)
	}
}

func TestMacroFileDialogReturnsSelectedPathToLua(t *testing.T) {
	var service *Service
	service, err := NewService(Config{
		DataDirectory:    t.TempDir(),
		RuntimeDirectory: testLuaRuntimeDirectory(t),
		EventEmitter: func(name string, payload any) {
			if name != "automation:dialog" {
				return
			}
			dialog := payload.(DialogEvent)
			if dialog.Kind != "file-open" {
				return
			}
			if dialog.Options["title"] != "Open subtitle" || dialog.Options["directory"] != "C:\\Subtitles" {
				t.Errorf("native dialog positional options were lost: %+v", dialog.Options)
			}
			filters, _ := dialog.Options["filters"].([]any)
			if len(filters) != 1 {
				t.Errorf("native wildcard was not converted to a filter: %+v", dialog.Options)
			}
			if err := service.RespondMacroDialog(dialog.RunID, dialog.RequestID, DialogResponse{
				Values: map[string]any{"path": `C:\\captured.ass`},
			}); err != nil {
				t.Errorf("respond to file dialog: %v", err)
			}
		},
	})
	if err != nil {
		t.Fatalf("create Automation service: %v", err)
	}
	entry := filepath.Join(t.TempDir(), "file-dialog-fixture.lua")
	writeLua(t, entry, `
aegisub.register_macro("Open", "", function(subs)
  local line = subs[1]
  line.text = aegisub.dialog.open("Open subtitle", [[C:\Subtitles]], "", "ASS subtitles|*.ass", false)
  subs[1] = line
end)
`)
	if _, err := service.LoadScript(entry, false); err != nil {
		t.Fatalf("load file dialog fixture: %v", err)
	}
	result, err := runTestMacro(t, service, RunMacroRequest{
		RunID: "file-dialog-fixture", Path: entry, MacroName: "Open",
		InputJSON: `{"lines":[{"class":"dialogue","text":"before","_nnk_id":"event-1"}],"selection":[],"active":0}`,
	})
	if err != nil {
		t.Fatalf("run file dialog macro: %v", err)
	}
	var output struct {
		Lines []map[string]any `json:"lines"`
	}
	if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil {
		t.Fatalf("decode macro result: %v", err)
	}
	if output.Lines[0]["text"] != `C:\\captured.ass` {
		t.Fatalf("Lua did not receive the selected file path: %+v", output.Lines)
	}
}

func TestMacroProtocolTableShapesAndFiniteNumbers(t *testing.T) {
	var service *Service
	var requests []string
	service, err := NewService(Config{
		DataDirectory:    t.TempDir(),
		RuntimeDirectory: testLuaRuntimeDirectory(t),
		EventEmitter: func(_ string, payload any) {
			switch event := payload.(type) {
			case DialogEvent:
				if event.Title == "Reply Infinity" {
					err := service.RespondMacroDialog(event.RunID, event.RequestID, DialogResponse{
						Values: map[string]any{"number": math.Inf(1)},
					})
					if err != nil {
						t.Errorf("submit dialog response: %v", err)
					}
					return
				}
				requests = append(requests, event.Kind)
				if event.Kind == "file-open" && (event.Options == nil || len(event.Options) != 0) {
					t.Errorf("dialog.open({}) did not send an empty options object: %#v", event.Options)
				}
				if event.Kind == "file-save" {
					if filters, ok := event.Options["filters"].([]any); !ok || filters == nil || len(filters) != 0 {
						t.Errorf("expected an empty filters array, got %#v", event.Options["filters"])
					}
				}
				if event.Kind == "display" {
					if event.Controls == nil || len(event.Buttons) != 2 {
						t.Errorf("expected controls and default buttons arrays, got %+v", event)
					}
					if len(event.Controls) == 1 {
						if items, ok := event.Controls[0]["items"].([]any); !ok || items == nil || len(items) != 0 {
							t.Errorf("expected an empty items array, got %#v", event.Controls[0]["items"])
						}
					}
				}
				if err := service.RespondMacroDialog(event.RunID, event.RequestID, DialogResponse{}); err != nil {
					t.Errorf("reply to %s: %v", event.Kind, err)
				}
			case TextExtentsEvent:
				requests = append(requests, "textExtents")
				if event.Style == nil || len(event.Style) != 0 || event.Text != "x" {
					t.Errorf("expected empty style object and text, got %+v", event)
				}
				metrics := map[string]any{"width": 12.0, "height": 20.0, "descent": 2.0, "extlead": 0.0}
				if err := service.RespondMacroDialog(event.RunID, event.RequestID, DialogResponse{Values: metrics}); err != nil {
					t.Errorf("reply to text extents: %v", err)
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(t.TempDir(), "protocol-fixture.lua")
	writeLua(t, entry, `
local empty = {}
aegisub.register_macro("Open", "", function() aegisub.dialog.open(empty) end)
aegisub.register_macro("Measure", "", function() assert(aegisub.text_extents(empty, "x") == 12) end)
aegisub.register_macro("Arrays", "", function()
  aegisub.dialog.save({ filters = empty })
  aegisub.dialog.display(empty, empty)
  aegisub.dialog.display({{ class = "dropdown", items = empty }})
  return empty, 0
end)
aegisub.register_macro("NaN", "", function() aegisub.progress.set(0 / 0) end)
aegisub.register_macro("Infinity", "", function()
  aegisub.dialog.display({{ class = "floatedit", value = math.huge }})
end)
aegisub.register_macro("Result Infinity", "", function() return { -math.huge }, 0 end)
aegisub.register_macro("Reply Infinity", "", function() aegisub.dialog.display({}) end)
`)
	if info, err := service.LoadScript(entry, false); err != nil || !info.Loaded {
		t.Fatalf("load protocol fixture: %+v %v", info, err)
	}
	const input = `{"lines":[],"selection":[],"active":0}`
	for _, name := range []string{"NaN", "Infinity", "Result Infinity", "Reply Infinity"} {
		t.Run(name, func(t *testing.T) {
			_, err := runTestMacro(t, service, RunMacroRequest{RunID: name, Path: entry, MacroName: name, InputJSON: input})
			if err == nil || !strings.Contains(err.Error(), "non-finite number in Automation payload") {
				t.Fatalf("expected a clear non-finite number error, got %v", err)
			}
		})
	}
	_, err = runTestMacro(t, service, RunMacroRequest{
		RunID: "overflow", Path: entry, MacroName: "Arrays",
		InputJSON: `{"lines":[],"selection":[],"active":0,"overflow":1e999}`,
	})
	if err == nil || !strings.Contains(err.Error(), "non-finite number in Automation payload") {
		t.Errorf("expected a clear JSON input overflow error, got %v", err)
	}
	for _, name := range []string{"Open", "Measure"} {
		_, err := runTestMacro(t, service, RunMacroRequest{RunID: name, Path: entry, MacroName: name, InputJSON: input})
		if err != nil {
			t.Errorf("valid %s after failed runs: %v", name, err)
		}
	}
	result, err := runTestMacro(t, service, RunMacroRequest{RunID: "valid", Path: entry, MacroName: "Arrays", InputJSON: input})
	if err != nil {
		t.Fatalf("valid run after failed runs: %v", err)
	}
	if got := strings.Join(requests, ","); got != "file-open,textExtents,file-save,display,display" {
		t.Errorf("unexpected requests: %s", got)
	}
	var output struct {
		Lines     []any `json:"lines"`
		Selection []int `json:"selection"`
	}
	if err := json.Unmarshal([]byte(result.OutputJSON), &output); err != nil || output.Lines == nil || output.Selection == nil {
		t.Fatalf("expected lines and selection arrays: %s (%v)", result.OutputJSON, err)
	}
}

func runTestMacro(t *testing.T, service *Service, request RunMacroRequest) (MacroRunResult, error) {
	t.Helper()
	script, ok := service.scriptAtPath(request.Path)
	if !ok {
		t.Fatalf("macro fixture is not registered: %s", request.Path)
	}
	request.ScriptID = script.ID
	if !request.CheckActive && !request.CheckValidation {
		if err := service.ReserveMacroRun(request.RunID); err != nil {
			return MacroRunResult{}, err
		}
	}
	return service.RunMacro(context.Background(), request)
}
