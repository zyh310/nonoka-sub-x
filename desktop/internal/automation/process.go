package automation

import (
	"context"
	"io"
	"os/exec"
	"time"
)

type automationProcess struct {
	done chan struct{}
	err  error
}

func (p *automationProcess) wait() error {
	<-p.done
	return p.err
}

type workerChannel struct {
	connect func(processDone <-chan struct{}) (io.ReadCloser, error)
	close   func()
}

func runAutomationProcess(ctx context.Context, command *exec.Cmd, workerInput io.WriteCloser) error {
	process, err := startAutomationProcess(ctx, command, workerInput)
	if workerInput != nil {
		_ = workerInput.Close()
	}
	if err != nil {
		return err
	}
	return process.wait()
}

// The Lua worker waits for the start line before evaluating any user code.
// This lets Windows assign it to the job before it can start descendants.
func startAutomationProcess(ctx context.Context, command *exec.Cmd, workerInput io.Writer) (*automationProcess, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	command.WaitDelay = 2 * time.Second
	if err := command.Start(); err != nil {
		return nil, err
	}
	stopTree, err := automationProcessTree(command)
	if err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		stopTree()
		_ = command.Wait()
		return nil, err
	}
	if workerInput != nil {
		if _, err := io.WriteString(workerInput, "start\n"); err != nil {
			stopTree()
			_ = command.Wait()
			return nil, err
		}
	}

	wait := make(chan error, 1)
	go func() { wait <- command.Wait() }()
	process := &automationProcess{done: make(chan struct{})}
	go func() {
		var waitErr error
		select {
		case waitErr = <-wait:
			stopTree()
		case <-ctx.Done():
			stopTree()
			waitErr = <-wait
		}
		if err := ctx.Err(); err != nil {
			waitErr = err
		}
		process.err = waitErr
		close(process.done)
	}()
	return process, nil
}
