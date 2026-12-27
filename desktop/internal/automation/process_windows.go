//go:build windows

package automation

import (
	"crypto/rand"
	"fmt"
	"io"
	"os/exec"
	"syscall"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func prepareWorkerChannel(command *exec.Cmd) (workerChannel, error) {
	path := `\\.\pipe\nonoka-automation-` + rand.Text()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return workerChannel{}, fmt.Errorf("identify Automation pipe owner: %w", err)
	}
	listener, err := winio.ListenPipe(path, &winio.PipeConfig{
		SecurityDescriptor: "D:P(A;;GA;;;" + user.User.Sid.String() + ")",
	})
	if err != nil {
		return workerChannel{}, fmt.Errorf("open Automation worker channel: %w", err)
	}
	command.Args = append(command.Args, path)
	return workerChannel{
		connect: func(processDone <-chan struct{}) (io.ReadCloser, error) {
			accepted := make(chan struct{})
			defer close(accepted)
			go func() {
				select {
				case <-processDone:
					_ = listener.Close()
				case <-accepted:
				}
			}()
			return listener.Accept()
		},
		close: func() { _ = listener.Close() },
	}, nil
}

const (
	automationCreateNewProcessGroup = 0x00000200
	automationCreateNoWindow        = 0x08000000
)

func configureAutomationProcess(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: automationCreateNewProcessGroup | automationCreateNoWindow,
		HideWindow:    true,
	}
}

func automationProcessTree(command *exec.Cmd) (func(), error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create Automation job: %w", err)
	}
	stop := func() { _ = windows.CloseHandle(job) }
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		stop()
		return nil, fmt.Errorf("configure Automation job: %w", err)
	}
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(command.Process.Pid))
	if err != nil {
		stop()
		return nil, fmt.Errorf("open Automation process: %w", err)
	}
	defer windows.CloseHandle(process)
	if err := windows.AssignProcessToJobObject(job, process); err != nil {
		stop()
		return nil, fmt.Errorf("assign Automation process to job: %w", err)
	}
	return stop, nil
}
