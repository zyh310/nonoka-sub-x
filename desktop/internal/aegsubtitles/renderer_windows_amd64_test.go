//go:build windows && amd64

package aegsubtitles

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const representativeAegRendererASS = "" +
	"[Script Info]\nScriptType: v4.00+\nPlayResX: 640\nPlayResY: 360\nWrapStyle: 2\nScaledBorderAndShadow: yes\n" +
	"\n[V4+ Styles]\n" +
	"Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n" +
	"Style: Default,Arial,42,&H00FFFFFF,&H0000FFFF,&H00000000,&H80000000,0,0,0,0,100,100,0,0,1,2,1,2,24,24,20,1\n" +
	"\n[Events]\n" +
	"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
	"Dialogue: 0,0:00:00.00,0:00:04.00,Default,,0,0,0,,Ordinary subtitle\n" +
	"Dialogue: 1,0:00:00.00,0:00:04.00,Default,,0,0,0,,{\\an7\\pos(120,160)\\clip(100,140,520,260)\\c&H00A0FF&}Position and clip\n" +
	"Dialogue: 2,0:00:00.00,0:00:04.00,Default,,0,0,0,,{\\an8\\pos(320,310)\\k40\\k40\\k40\\k40}Karaoke sample\n"

func fixedTestDLL(t *testing.T) string {
	t.Helper()
	dllPath := os.Getenv("AEG_VSFILTERMOD_TEST_DLL")
	if dllPath == "" {
		dllPath = filepath.Join("..", "app", "bundled", "nonoka_x", "subtitle-renderer", "windows-amd64", "VSFilterMod.dll")
		if _, err := os.Stat(dllPath); err != nil {
			dllPath = filepath.Join("..", "..", "build", "resources", "subtitle-renderer", "windows-amd64", "VSFilterMod.dll")
		}
	}
	if _, err := os.Stat(dllPath); err != nil {
		t.Fatalf("fixed VSFilterMod fixture is unavailable: %v", err)
	}
	t.Logf("using fixed renderer DLL: %s", dllPath)
	return dllPath
}

func newTestRendererService(t *testing.T, path string) *Service {
	t.Helper()
	service := NewService()
	SetRendererResource(service, path)
	t.Cleanup(func() {
		if err := CloseService(service); err != nil {
			t.Error(err)
		}
	})
	return service
}

// Match Wails' ownership of the startup thread. Go parks that thread instead
// of terminating it when a locked goroutine exits.
func init() { runtime.LockOSThread() }

func holdCSRIThread(thread *csriThread) func() {
	release := make(chan struct{})
	thread.calls <- func() { <-release }
	return sync.OnceFunc(func() { close(release) })
}

func TestOpenRendererDoesNotBlockSessionLookup(t *testing.T) {
	service := newTestRendererService(t, fixedTestDLL(t))
	if _, err := service.OpenRenderer(representativeAegRendererASS); err != nil {
		t.Fatal(err)
	}
	release := holdCSRIThread(service.host.thread)
	opened := make(chan error, 1)
	go func() {
		_, err := service.OpenRenderer(representativeAegRendererASS)
		opened <- err
	}()
	defer func() {
		release()
		if err := <-opened; err != nil {
			t.Error(err)
		}
		if err := CloseService(service); err != nil {
			t.Error(err)
		}
		if _, err := service.OpenRenderer(representativeAegRendererASS); err == nil {
			t.Error("renderer opened after service shutdown")
		}
	}()

	// Wait for OpenRenderer to hold its coordination lock while native work is paused.
	deadline := time.Now().Add(5 * time.Second)
	for service.openMu.TryLock() {
		service.openMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("renderer open did not start while the CSRI thread was held")
		}
		time.Sleep(time.Millisecond)
	}

	lookup := make(chan error, 1)
	go func() {
		_, err := service.RenderOverlay("closed-preview", 640, 360, 0)
		lookup <- err
	}()
	select {
	case err := <-lookup:
		if err == nil || err.Error() != "字幕渲染会话已关闭" {
			t.Fatalf("preview lookup returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("preview session lookup waited for the pending native open")
	}
}

func TestCloseServiceWaitsForDetachedRenderer(t *testing.T) {
	service := newTestRendererService(t, fixedTestDLL(t))
	id, err := service.OpenRenderer(representativeAegRendererASS)
	if err != nil {
		t.Fatal(err)
	}
	thread := service.host.thread
	release := holdCSRIThread(thread)
	defer release()

	rendererClosed := make(chan error, 1)
	go func() { rendererClosed <- service.CloseRenderer(id) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, present := service.rendererSession(id); !present {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("session remained in the table while its native close was held")
		}
		time.Sleep(time.Millisecond)
	}

	serviceClosed := make(chan error, 1)
	go func() { serviceClosed <- CloseService(service) }()
	deadline = time.Now().Add(5 * time.Second)
	for service.openMu.TryLock() {
		service.openMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("service shutdown did not start")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-thread.stop:
		t.Fatal("native thread was stopped while an already detached renderer still needed it")
	case err := <-serviceClosed:
		t.Fatalf("service closed before the renderer was released: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if err := <-rendererClosed; err != nil {
		t.Fatal(err)
	}
	if err := <-serviceClosed; err != nil {
		t.Fatal(err)
	}
}

func TestVSFilterModSharesNativeThreadThroughShutdown(t *testing.T) {
	path, err := filepath.Abs(fixedTestDLL(t))
	if err != nil {
		t.Fatal(err)
	}
	first := newTestRendererService(t, path)
	second := newTestRendererService(t, path)
	open := func(service *Service) string {
		t.Helper()
		id, err := service.OpenRenderer(representativeAegRendererASS)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	const width, height = 640, 360
	frame := make([]byte, width*height*4)
	draw := func(service *Service, id string) []byte {
		t.Helper()
		pixels, err := service.CompositeBGRX(id, width, height, 2, frame)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(frame, pixels) {
			t.Fatal("fixed DLL drew no subtitle pixels")
		}
		return pixels
	}
	firstID, secondID := open(first), open(second)
	thread := first.host.thread
	if second.host.thread != thread {
		t.Fatal("VSFilterMod hosts did not share their native thread")
	}
	var threadID uint32
	var handle windows.Handle
	if err := thread.call(func() error {
		threadID = windows.GetCurrentThreadId()
		var err error
		handle, err = windows.OpenThread(windows.SYNCHRONIZE, false, threadID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	runtime.LockOSThread()
	callerID := windows.GetCurrentThreadId()
	runtime.UnlockOSThread()
	if threadID == callerID {
		t.Fatal("CSRI thread is also executing callers")
	}

	if !bytes.Equal(draw(first, firstID), draw(second, secondID)) {
		t.Fatal("identical tracks drew different pixels")
	}
	if err := CloseService(first); err != nil {
		t.Fatal(err)
	}
	before := draw(second, secondID)
	replacement := strings.Replace(representativeAegRendererASS, "Ordinary subtitle", "Replaced subtitle", 1)
	if err := second.SetTrack(secondID, replacement); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(before, draw(second, secondID)) {
		t.Fatal("track replacement did not change the rendered frame")
	}
	if err := second.CloseRenderer(secondID); err != nil {
		t.Fatal(err)
	}
	if state, err := windows.WaitForSingleObject(handle, 0); err != nil || state != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("native thread did not survive the gap between sessions: state=%d err=%v", state, err)
	}
	if !bytes.Equal(before, draw(second, open(second))) {
		t.Fatal("reopened renderer did not draw the original track")
	}
	if err := thread.call(func() error {
		if id := windows.GetCurrentThreadId(); id != threadID {
			return fmt.Errorf("CSRI work migrated from thread %d to %d", threadID, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := CloseService(second); err != nil {
		t.Fatal(err)
	}
	if state, err := windows.WaitForSingleObject(handle, 5000); err != nil || state != windows.WAIT_OBJECT_0 {
		t.Fatalf("native thread did not exit after shutdown: state=%d err=%v", state, err)
	}
	moduleName, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	var module windows.Handle
	if err := windows.GetModuleHandleEx(windows.GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT, moduleName, &module); err == nil {
		t.Fatal("fixed DLL is still loaded after both hosts closed")
	}
}

func TestVSFilterModPublicPreviewAndBGRXCompositeUseSameFrame(t *testing.T) {
	service := newTestRendererService(t, fixedTestDLL(t))
	sessionID, err := service.OpenRenderer(representativeAegRendererASS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := service.CloseRenderer(sessionID); closeErr != nil {
			t.Errorf("close fixed VSFilterMod renderer session: %v", closeErr)
		}
	})

	const width, height = 640, 360
	const at = 2.0
	const baseR, baseG, baseB = 37, 101, 211
	earlyOverlayURL, err := service.RenderOverlay(sessionID, width, height, 0.2)
	if err != nil {
		t.Fatal(err)
	}
	earlyOverlayBytes, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(earlyOverlayURL, "data:image/png;base64,"))
	if err != nil {
		t.Fatalf("decode early-time preview PNG URL: %v", err)
	}
	earlyOverlayImage, err := png.Decode(bytes.NewReader(earlyOverlayBytes))
	if err != nil {
		t.Fatalf("decode early-time rendered overlay: %v", err)
	}
	earlyOverlay, ok := earlyOverlayImage.(*image.NRGBA)
	if !ok {
		t.Fatalf("early-time overlay decoded as %T, want *image.NRGBA", earlyOverlayImage)
	}
	overlayURL, err := service.RenderOverlay(sessionID, width, height, at)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("transparent overlay rendered")
	encoded, ok := strings.CutPrefix(overlayURL, "data:image/png;base64,")
	if !ok {
		t.Fatalf("preview did not return a PNG data URL: %q", overlayURL[:min(len(overlayURL), 48)])
	}
	pngBytes, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode preview PNG URL: %v", err)
	}
	overlayImage, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("decode rendered overlay: %v", err)
	}
	overlay, ok := overlayImage.(*image.NRGBA)
	if !ok {
		t.Fatalf("overlay decoded as %T, want *image.NRGBA", overlayImage)
	}
	changedAtTime := 0
	for offset := range overlay.Pix {
		if earlyOverlay.Pix[offset] != overlay.Pix[offset] {
			changedAtTime++
		}
	}
	if changedAtTime == 0 {
		t.Fatal("changing the public render timestamp did not change any overlay pixels")
	}
	t.Logf("changing timestamp from 0.2s to %.1fs changed %d overlay bytes", at, changedAtTime)

	frame := make([]byte, width*height*4)
	for offset := 0; offset < len(frame); offset += 4 {
		frame[offset], frame[offset+1], frame[offset+2] = baseB, baseG, baseR
	}
	composited, err := service.CompositeBGRX(sessionID, width, height, at, frame)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("direct BGRX composite rendered")
	if len(composited) != len(frame) {
		t.Fatalf("composite length = %d, want %d", len(composited), len(frame))
	}
	changedPixels := 0
	maxChannelError := 0
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			index := (y*width + x) * 4
			alpha := int(overlay.Pix[index+3])
			if alpha == 0 {
				continue
			}
			changedPixels++
			expected := [3]int{
				blendChannel(int(overlay.Pix[index+2]), baseB, alpha),
				blendChannel(int(overlay.Pix[index+1]), baseG, alpha),
				blendChannel(int(overlay.Pix[index]), baseR, alpha),
			}
			for channel := range expected {
				actual := int(composited[index+channel])
				difference := int(math.Abs(float64(actual - expected[channel])))
				if difference > maxChannelError {
					maxChannelError = difference
				}
			}
		}
	}
	if changedPixels < 100 {
		t.Fatalf("representative ASS rendered only %d nontransparent pixels", changedPixels)
	}
	if maxChannelError > 5 {
		t.Fatalf("overlay reconstruction differs from direct BGRX composite by %d/255", maxChannelError)
	}
	t.Logf("rendered %d nontransparent pixels; PNG overlay/direct BGRX composite max error %d/255", changedPixels, maxChannelError)
}

func TestOpenRendererReportsMissingFixedDLL(t *testing.T) {
	dllPath := filepath.Join(t.TempDir(), "missing", "VSFilterMod.dll")
	service := NewService()
	SetRendererResource(service, dllPath)
	_, err := service.OpenRenderer(representativeAegRendererASS)
	if err == nil {
		t.Fatal("OpenRenderer unexpectedly accepted a missing fixed DLL")
	}
	if !strings.Contains(err.Error(), dllPath) || !strings.Contains(err.Error(), "不可用") {
		t.Fatalf("OpenRenderer error %q does not identify the unavailable DLL path", err)
	}
	t.Logf("public renderer open reports missing fixed DLL: %v", err)
}

func blendChannel(foreground, background, alpha int) int {
	return (foreground*alpha + background*(255-alpha) + 127) / 255
}
