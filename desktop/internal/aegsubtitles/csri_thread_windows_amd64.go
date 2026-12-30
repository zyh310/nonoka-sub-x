//go:build windows && amd64

package aegsubtitles

import (
	"errors"
	"runtime"
	"sync"
)

type csriThread struct {
	calls chan func()
	stop  chan struct{}
	done  chan struct{}
}

// The first VSFilterMod instance creates a GDI DC shared by later instances.
// Keep its creating OS thread alive across sessions, including gaps between
// the resource probe, previews and export. All services share that thread.
var sharedCSRI struct {
	sync.Mutex
	thread *csriThread
	users  int
}

func acquireCSRIThread() *csriThread {
	sharedCSRI.Lock()
	defer sharedCSRI.Unlock()
	if sharedCSRI.thread == nil {
		thread := &csriThread{
			calls: make(chan func()),
			stop:  make(chan struct{}),
			done:  make(chan struct{}),
		}
		go thread.run()
		sharedCSRI.thread = thread
	}
	sharedCSRI.users++
	return sharedCSRI.thread
}

func releaseCSRIThread() {
	sharedCSRI.Lock()
	defer sharedCSRI.Unlock()
	sharedCSRI.users--
	if sharedCSRI.users == 0 {
		close(sharedCSRI.thread.stop)
		<-sharedCSRI.thread.done
		sharedCSRI.thread = nil
	}
}

func (t *csriThread) run() {
	// Returning while locked retires the native thread after all DLL releases.
	runtime.LockOSThread()
	defer close(t.done)
	for {
		select {
		case call := <-t.calls:
			call()
		case <-t.stop:
			return
		}
	}
}

func (t *csriThread) call(call func() error) error {
	result := make(chan error, 1)
	select {
	case t.calls <- func() { result <- call() }:
		return <-result
	case <-t.stop:
		// A caller can retain a session from before shutdown began.
		return errors.New("VSFilterMod 字幕渲染会话已关闭")
	}
}
