package app

import (
	"context"
	"crypto/rand"
	"errors"
	"runtime"
	"time"

	"github.com/Ricori/nonoka-x/desktop/internal/preferences"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

const automationTrustTitle = "授予 Automation 脚本完整权限？"

// The editor's GrantTrust call owns this prompt. Fields mutated during the
// prompt lifetime are guarded by WindowService.mu.
type automationTrustPrompt struct {
	window *application.WebviewWindow
	token  string
	path   string
	ready  chan struct{}
	result chan bool
	loaded bool
	closed bool
}

func (p *automationTrustPrompt) respond(confirmed bool) {
	if !p.closed {
		p.closed = true
		p.result <- confirmed
	}
}

func (s *WindowService) confirmAutomationTrust(ctx context.Context, path string) (bool, error) {
	owner, _ := ctx.Value(application.WindowKey).(*application.WebviewWindow)
	s.mu.Lock()
	if owner == nil || s.app == nil || s.editor != owner || s.closing || s.automationTrust != nil {
		s.mu.Unlock()
		return false, errors.New("Automation 授权确认窗口尚未就绪")
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return false, err
	}
	prompt := &automationTrustPrompt{
		token: rand.Text(), path: path,
		ready: make(chan struct{}), result: make(chan bool, 1),
	}
	// Wails binding calls carry renderer-supplied window identifiers. The
	// fragment is issued only to this WebView and is required as well.
	options := automationTrustWindowOptions(s.preferences, prompt.token)
	prompt.window = s.app.Window.NewWithOptions(options)
	s.automationTrust = prompt
	prompt.window.RegisterHook(events.Common.WindowClosing, func(_ *application.WindowEvent) {
		s.mu.Lock()
		prompt.respond(false)
		s.mu.Unlock()
	})
	s.mu.Unlock()

	owner.SetEnabled(false)
	defer func() {
		s.mu.Lock()
		s.automationTrust = nil
		restoreFocus := s.editor == owner && !s.closing
		s.mu.Unlock()
		prompt.window.Close()
		owner.SetEnabled(true)
		if restoreFocus {
			owner.Focus()
		}
	}()

	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case <-prompt.ready:
		timer.Stop()
	case result := <-prompt.result:
		return result, nil
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
		return false, errors.New("Automation 授权确认窗口未能加载")
	}
	prompt.window.Show()
	prompt.window.Focus()
	select {
	case result := <-prompt.result:
		return result, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func automationTrustWindowOptions(store *preferences.Service, token string) application.WebviewWindowOptions {
	return applyWindowTheme(store, "editor", application.WebviewWindowOptions{
		Title: automationTrustTitle, URL: "/automation-trust.html#" + token,
		Width: 500, Height: 310, DisableResize: true, Hidden: true,
		InitialPosition:     application.WindowCentered,
		MinimiseButtonState: application.ButtonHidden, MaximiseButtonState: application.ButtonHidden,
		Frameless: runtime.GOOS == "windows",
		Windows: application.WindowsWindow{
			NonClientRegionSupport:     true,
			WebView2CompositionHosting: true,
		},
	})
}

func (s *WindowService) automationTrustFrom(ctx context.Context, token string) (*automationTrustPrompt, error) {
	window, _ := ctx.Value(application.WindowKey).(*application.WebviewWindow)
	prompt := s.automationTrust
	if window == nil || prompt == nil || prompt.closed || s.closing || prompt.window != window || prompt.token != token {
		return nil, errors.New("Automation 授权确认请求已失效")
	}
	return prompt, nil
}

// AutomationTrustPath gives the current confirmation window its script path.
func (s *WindowService) AutomationTrustPath(ctx context.Context, token string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prompt, err := s.automationTrustFrom(ctx, token)
	if err != nil {
		return "", err
	}
	if !prompt.loaded {
		prompt.loaded = true
		close(prompt.ready)
	}
	return prompt.path, nil
}

// ResolveAutomationTrust completes the currently displayed request once.
func (s *WindowService) ResolveAutomationTrust(ctx context.Context, token string, confirmed bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prompt, err := s.automationTrustFrom(ctx, token)
	if err != nil {
		return err
	}
	if !prompt.loaded {
		return errors.New("Automation 授权确认窗口尚未加载")
	}
	prompt.respond(confirmed)
	return nil
}
