//go:build !windows

package automation

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
)

func prepareWorkerChannel(command *exec.Cmd) (workerChannel, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return workerChannel{}, fmt.Errorf("open Automation worker channel: %w", err)
	}
	command.Args = append(command.Args, fmt.Sprintf("/dev/fd/%d", 3+len(command.ExtraFiles)))
	command.ExtraFiles = append(command.ExtraFiles, writer)
	return workerChannel{
		connect: func(<-chan struct{}) (io.ReadCloser, error) {
			_ = writer.Close()
			return reader, nil
		},
		close: func() {
			_ = writer.Close()
			_ = reader.Close()
		},
	}, nil
}

func configureAutomationProcess(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func automationProcessTree(command *exec.Cmd) (func(), error) {
	return func() {
		if err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL); err != nil {
			_ = command.Process.Kill()
		}
	}, nil
}
