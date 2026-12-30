//go:build windows

package app

import (
	"runtime"
	"slices"
	"testing"
	"time"
	"unsafe"
)

func TestWindowsScreenMouseHookDefersPreviewWithinItsSession(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	const pmRemove = 1
	var message winMessage
	peekMessageW.Call(uintptr(unsafe.Pointer(&message)), 0, wmPickerPreview, wmPickerPreview, pmNoRemove)
	run := &windowsScreenPickerRun{}
	threadID, _, _ := getCurrentThreadID.Call()
	run.threadID.Store(uint32(threadID))
	if !activeWindowsPicker.CompareAndSwap(nil, run) {
		t.Fatal("another picker is active")
	}
	defer activeWindowsPicker.CompareAndSwap(run, nil)

	point := lowLevelMouseInfo{point: winPoint{x: -12, y: 0}}
	// Call the production hook without installing a system hook. There is no
	// capture object on this run: preview reading must happen after it returns.
	onWindowsScreenMouseHook(hcAction, wmMouseMove, unsafe.Pointer(&point))
	if !run.previewPending || run.previewPoint != point.point {
		t.Fatalf("pending preview = %t at %v, want %v", run.previewPending, run.previewPoint, point.point)
	}

	run.finished = true
	run.samplePreview() // No capture even when the cancelled run still has a pending point.
	found, _, _ := peekMessageW.Call(uintptr(unsafe.Pointer(&message)), 0, wmPickerPreview, wmPickerPreview, pmRemove)
	if found == 0 || message.wParam != 0 || message.lParam != 0 {
		t.Fatalf("expected a payload-free wakeup, found = %t, wParam = %d, lParam = %d", found != 0, message.wParam, message.lParam)
	}
	// A leftover wakeup on a reused OS thread cannot sample a new run
	// before it receives a mouse move of its own.
	next := windowsScreenPickerRun{}
	next.samplePreview()

	run.lastSample = time.Time{}
	run.previewPending = false
	onWindowsScreenMouseHook(hcAction, wmMouseMove, unsafe.Pointer(&point))
	found, _, _ = peekMessageW.Call(uintptr(unsafe.Pointer(&message)), 0, wmPickerPreview, wmPickerPreview, pmRemove)
	if found != 0 {
		t.Fatal("finished picker queued another preview")
	}
}

func TestWindowsScreenCaptureKeepsEdgeSampleCentered(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	const screenSize = 32
	source, err := newWindowsScreenCapture(screenSize, screenSize)
	if err != nil {
		t.Fatal(err)
	}
	defer source.close()

	sourcePixels := unsafe.Slice(source.bits, screenSize*screenSize*4)
	for y := range screenSize {
		for x := range screenSize {
			offset := (y*screenSize + x) * 4
			copy(sourcePixels[offset:], []byte{101, byte(y + 1), byte(x + 1), 0})
		}
	}

	capture, err := newWindowsScreenCapture(screenColorSampleSize, screenColorSampleSize)
	if err != nil {
		t.Fatal(err)
	}
	defer capture.close()
	// Use the real sampling DIB and BitBlt with a deterministic screen DC.
	sample := *capture
	sample.screenDC = source.memoryDC
	run := windowsScreenPickerRun{capture: &sample, events: make(chan windowsPickerQueuedEvent, 1)}

	const center = screenColorSampleSize / 2
	for _, point := range [][2]int{{0, 0}, {31, 0}, {0, 31}, {31, 31}} {
		inside, err := sample.read(16, 16)
		if err != nil {
			t.Fatal(err)
		}
		run.previewPoint = winPoint{x: int32(point[0]), y: int32(point[1])}
		run.previewPending = true
		run.samplePreview()
		var event windowsPickerQueuedEvent
		select {
		case event = <-run.events:
		default:
			t.Fatalf("no preview published at %v", point)
		}
		if event.kind != "move" || event.x != point[0] || event.y != point[1] {
			t.Fatalf("preview at %v published %s at (%d, %d): %v", point, event.kind, event.x, event.y, event.err)
		}
		edge := event.pixels
		if len(edge) != screenColorSampleSize*screenColorSampleSize*4 {
			t.Fatalf("preview at %v contains %d bytes", point, len(edge))
		}
		for row := range screenColorSampleSize {
			for col := range screenColorSampleSize {
				x := point[0] + col - center
				y := point[1] + row - center
				want := []byte{0, 0, 0, 255}
				if x >= 0 && y >= 0 && x < screenSize && y < screenSize {
					want = []byte{byte(x + 1), byte(y + 1), 101, 255}
				}
				offset := (row*screenColorSampleSize + col) * 4
				if got := edge[offset : offset+4]; !slices.Equal(got, want) {
					t.Fatalf("sample at %v, cell (%d, %d) = %v, want %v", point, col, row, got, want)
				}
			}
		}
		offset := (center*screenColorSampleSize + center) * 4
		if got := inside[offset : offset+4]; !slices.Equal(got, []byte{17, 17, 101, 255}) {
			t.Fatalf("next capture overwrote previously published frame: %v", got)
		}
	}
}
