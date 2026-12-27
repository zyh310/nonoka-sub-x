package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Ricori/nonoka-x/desktop/internal/automation"
	"github.com/Ricori/nonoka-x/desktop/internal/preferences"
	"github.com/wailsapp/wails/v3/pkg/application"
)

func TestAutomationTrustWindowUsesWindowsCustomChrome(t *testing.T) {
	store, err := preferences.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	options := automationTrustWindowOptions(store, "current-request")
	if options.Frameless != (runtime.GOOS == "windows") {
		t.Fatalf("frameless = %t on %s", options.Frameless, runtime.GOOS)
	}
	if runtime.GOOS == "windows" && (!options.Windows.NonClientRegionSupport || !options.Windows.WebView2CompositionHosting) {
		t.Fatal("Windows trust window must support the editor's draggable titlebar and close control")
	}
	if !options.Hidden || !options.DisableResize || options.Title != automationTrustTitle {
		t.Fatal("trust window must retain its hidden, fixed-size confirmation shell")
	}
}

func TestAutomationTrustWindowGrantsOnlyItsCurrentRequest(t *testing.T) {
	for _, tc := range []struct {
		name      string
		confirm   bool
		closeOnly bool
	}{
		{name: "confirm", confirm: true},
		{name: "cancel"},
		{name: "window close", closeOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "subtitles.lua")
			if err := os.WriteFile(path, []byte("print('caption')"), 0o600); err != nil {
				t.Fatal(err)
			}
			editor := &application.WebviewWindow{}
			dialog := &application.WebviewWindow{}
			ownerContext := context.WithValue(context.Background(), application.WindowKey, editor)
			dialogContext := context.WithValue(context.Background(), application.WindowKey, dialog)
			windows := &WindowService{editor: editor}
			data := t.TempDir()
			service, err := automation.NewService(automation.Config{
				DataDirectory: data,
				ConfirmTrust: func(_ context.Context, selected automation.ScriptInfo) (bool, error) {
					prompt := &automationTrustPrompt{
						window: dialog, token: "current-request", path: selected.Path,
						ready: make(chan struct{}), result: make(chan bool, 1),
					}
					windows.automationTrust = prompt
					if _, err := windows.AutomationTrustPath(ownerContext, prompt.token); err == nil {
						t.Fatal("editor received the pending confirmation")
					}
					if err := windows.ResolveAutomationTrust(ownerContext, prompt.token, true); err == nil {
						t.Fatal("editor confirmed its own request")
					}
					if err := windows.ResolveAutomationTrust(dialogContext, prompt.token, true); err == nil {
						t.Fatal("confirmation arrived before the script path was displayed")
					}
					if got, err := windows.AutomationTrustPath(dialogContext, prompt.token); err != nil || got != selected.Path {
						t.Fatalf("confirmation disclosure = %q, %v", got, err)
					}
					if err := windows.ResolveAutomationTrust(dialogContext, "previous-request", true); err == nil {
						t.Fatal("stale request was accepted")
					}
					if tc.closeOnly {
						prompt.respond(false)
					} else if err := windows.ResolveAutomationTrust(dialogContext, prompt.token, tc.confirm); err != nil {
						t.Fatal(err)
					}
					if err := windows.ResolveAutomationTrust(dialogContext, prompt.token, true); err == nil {
						t.Fatal("closed request was reused")
					}
					return <-prompt.result, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			selected, err := service.InspectScript(path)
			if err != nil {
				t.Fatal(err)
			}
			result, err := service.GrantTrust(ownerContext, selected.Path, selected.ID)
			if err != nil || result.Trusted != tc.confirm {
				t.Fatalf("grant returned trusted=%t, err=%v", result.Trusted, err)
			}
			contents, err := os.ReadFile(filepath.Join(data, "automation", "trust.json"))
			if tc.confirm {
				if err != nil || !strings.Contains(string(contents), selected.ID) {
					t.Fatalf("the confirmed snapshot was not persisted: %v", err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("dismissal persisted a grant: %v", err)
			}
		})
	}
}
