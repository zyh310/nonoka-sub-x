// Package aegsubtitles owns the fixed VSFilterMod renderer used by Aeg previews
// and by downstream Aeg frame-composition consumers.
package aegsubtitles

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"
)

const maxRendererFrameBytes = 256 << 20

type subtitleRenderer interface {
	SetTrack(ass string) error
	RenderOverlayPNG(width, height int, seconds float64) ([]byte, error)
	CompositeBGRX(width, height int, seconds float64, frame []byte) ([]byte, error)
	Close() error
}

// Service owns the fixed VSFilterMod resource and its short-lived render
// sessions. Each Aeg preview surface opens one session; V2-11 can use the same
// public composite method while encoding video frames.
type Service struct {
	ensureResources func() error

	// Coordinate native opens with shutdown. Existing sessions can still be
	// looked up while an open verifies the DLL or waits for CSRI.
	openMu  sync.Mutex
	dllPath string
	closed  bool
	host    rendererHost

	mu       sync.Mutex
	sessions map[string]subtitleRenderer
	closing  sync.WaitGroup
}

func NewService() *Service {
	return &Service{sessions: map[string]subtitleRenderer{}}
}

// SetRendererResource injects the packaged fixed DLL selected by the desktop
// resource loader. The path does not select among backends.
func SetRendererResource(service *Service, dllPath string) {
	service.openMu.Lock()
	service.dllPath = filepath.Clean(dllPath)
	service.openMu.Unlock()
}

// SetResourceLoader configures lazy preparation before the service is published.
func SetResourceLoader(s *Service, ensure func() error) { s.ensureResources = ensure }

func (s *Service) OpenRenderer(ass string) (string, error) {
	if s.ensureResources != nil {
		if err := s.ensureResources(); err != nil {
			return "", err
		}
	}
	s.openMu.Lock()
	defer s.openMu.Unlock()
	if s.closed {
		return "", errors.New("字幕渲染服务已关闭")
	}
	if s.dllPath == "" {
		return "", errors.New("固定 VSFilterMod 渲染器资源未配置")
	}
	renderer, err := s.host.open(s.dllPath, ass)
	if err != nil {
		return "", err
	}
	id, err := newSessionID()
	if err != nil {
		_ = renderer.Close()
		return "", fmt.Errorf("创建字幕渲染会话标识：%w", err)
	}
	s.mu.Lock()
	s.sessions[id] = renderer
	s.mu.Unlock()
	return id, nil
}

// SetTrack replaces a session's ASS track. CSRI has no in-place track update.
func (s *Service) SetTrack(id, ass string) error {
	renderer, ok := s.rendererSession(id)
	if !ok {
		return errors.New("字幕渲染会话已关闭")
	}
	return renderer.SetTrack(ass)
}

// RenderOverlay returns a transparent PNG data URL for the Aeg preview canvas.
func (s *Service) RenderOverlay(id string, width, height int, seconds float64) (string, error) {
	renderer, ok := s.rendererSession(id)
	if !ok {
		return "", errors.New("字幕渲染会话已关闭")
	}
	pngBytes, err := renderer.RenderOverlayPNG(width, height, seconds)
	if err != nil {
		return "", err
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes), nil
}

// CompositeBGRX burns subtitles into a top-first BGRX frame. The input frame
// is copied so callers can retain it for other encoders or preview consumers.
func (s *Service) CompositeBGRX(id string, width, height int, seconds float64, frame []byte) ([]byte, error) {
	renderer, ok := s.rendererSession(id)
	if !ok {
		return nil, errors.New("字幕渲染会话已关闭")
	}
	return renderer.CompositeBGRX(width, height, seconds, frame)
}

func (s *Service) rendererSession(id string) (subtitleRenderer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	renderer, ok := s.sessions[id]
	return renderer, ok
}

func (s *Service) CloseRenderer(id string) error {
	s.mu.Lock()
	renderer, ok := s.sessions[id]
	if ok {
		delete(s.sessions, id)
		s.closing.Add(1)
	}
	s.mu.Unlock()
	if !ok {
		return nil
	}
	defer s.closing.Done()
	return renderer.Close()
}

// CloseService releases every remaining CSRI instance before the desktop exits.
func CloseService(service *Service) error {
	if service == nil {
		return nil
	}
	service.openMu.Lock()
	defer service.openMu.Unlock()
	service.closed = true
	service.mu.Lock()
	sessions := service.sessions
	service.sessions = map[string]subtitleRenderer{}
	service.mu.Unlock()
	var failures []error
	for _, renderer := range sessions {
		if err := renderer.Close(); err != nil {
			failures = append(failures, err)
		}
	}
	// A concurrent CloseRenderer can have removed its session before releasing
	// the DLL. Keep the native thread alive until those releases finish too.
	service.closing.Wait()
	service.host.close()
	return errors.Join(failures...)
}

func prepareASS(ass string) ([]byte, error) {
	if strings.TrimSpace(ass) == "" {
		return nil, errors.New("ASS 字幕内容为空")
	}
	if !utf8.ValidString(ass) {
		return nil, errors.New("ASS 字幕不是有效的 UTF-8")
	}
	contents := []byte(ass)
	if !strings.HasPrefix(ass, "\uFEFF") {
		contents = append([]byte{0xEF, 0xBB, 0xBF}, contents...)
	}
	return contents, nil
}

func validateRendererFrame(width, height int) (int, error) {
	if width < 1 || height < 1 || width > 32768 || height > 32768 {
		return 0, fmt.Errorf("字幕渲染画面尺寸无效：%d×%d", width, height)
	}
	pixels := int64(width) * int64(height)
	bytes := pixels * 4
	if bytes > maxRendererFrameBytes {
		return 0, fmt.Errorf("字幕渲染画面超过支持的大小：%d×%d", width, height)
	}
	return int(bytes), nil
}

func newSessionID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return "aeg_" + hex.EncodeToString(id[:]), nil
}
