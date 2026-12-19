package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// execCmd 包装 exec.Cmd，提供统一接口供 muxd.go 使用。
// 目的：让 muxd.go 不直接 import os/exec，便于测试通过 cmdRunner 注入替换。
type execCmd struct {
	cmd         *exec.Cmd
	done        chan struct{}
	doneOnce    sync.Once
	forceKilled atomic.Bool
}

// newExecCmd 创建新的 execCmd（带 context）。
func newExecCmd(ctx context.Context, name string, args ...string) *execCmd {
	cmd := exec.CommandContext(ctx, name, args...)
	if writer := historyWorkWriter(ctx); writer != nil {
		cmd.ExtraFiles = []*os.File{writer}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return &execCmd{cmd: cmd, done: make(chan struct{})}
}

func (e *execCmd) Output() ([]byte, error) {
	return e.cmd.Output()
}

func (e *execCmd) Run() error {
	return e.runWithCompletion(nil)
}

// runWithCompletion 在发布命令已结束前固定结果；输出消费者可能仍在收尾。
func (e *execCmd) runWithCompletion(completed func(error)) error {
	defer e.markDone()
	err := e.cmd.Run()
	if completed != nil {
		completed(err)
	}
	return err
}

func (e *execCmd) Start() error {
	return e.cmd.Start()
}

func (e *execCmd) Wait() error {
	defer e.markDone()
	return e.cmd.Wait()
}

func (e *execCmd) markDone() { e.doneOnce.Do(func() { close(e.done) }) }

func (e *execCmd) PID() int {
	if e.cmd != nil && e.cmd.Process != nil {
		return e.cmd.Process.Pid
	}
	return 0
}

func (e *execCmd) ForceKilled() bool {
	return e.forceKilled.Load()
}

func (e *execCmd) ProcessState() *os.ProcessState {
	if e.cmd != nil {
		return e.cmd.ProcessState
	}
	return nil
}

func (e *execCmd) SetEnv(env []string) {
	e.cmd.Env = env
}

func (e *execCmd) SetStdout(w io.Writer) {
	e.cmd.Stdout = w
}

func (e *execCmd) SetStderr(w io.Writer) {
	e.cmd.Stderr = w
}

// SetGracefulCancel 让 context 取消时先发 SIGINT 优雅退出，grace 后仍未退出再强制 kill。
// 替代手动 time.Sleep 等待进程退出（不持锁 sleep）。
func (e *execCmd) SetGracefulCancel(grace time.Duration) {
	e.cmd.Cancel = func() error {
		if e.cmd.Process == nil {
			return nil
		}
		// 终止整个进程组，避免 idevicebackup2 的 helper 变成孤儿进程。
		pid := e.cmd.Process.Pid
		go func() {
			timer := time.NewTimer(grace)
			defer timer.Stop()
			select {
			case <-e.done:
			case <-timer.C:
				e.forceKilled.Store(true)
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}()
		return syscall.Kill(-pid, syscall.SIGINT)
	}
	e.cmd.WaitDelay = grace
}

// classifyMuxExit 根据等待结果与进程状态区分优雅退出、超时强杀、信号退出及非零退出码。
// 注意：Go exec.CommandContext 在主动取消且子进程以 0 退出时，Wait() 仍会返回 context.Canceled，
// 因此必须优先检查真实 ProcessState，才能把 SIGINT 优雅退出准确归类为 graceful。
func classifyMuxExit(waitErr error, proc muxProcess) string {
	if fk, ok := proc.(interface{ ForceKilled() bool }); ok && fk.ForceKilled() {
		return "forced_kill"
	}
	if errors.Is(waitErr, exec.ErrWaitDelay) {
		return "forced_kill"
	}
	var ps *os.ProcessState
	if withState, ok := proc.(interface{ ProcessState() *os.ProcessState }); ok {
		ps = withState.ProcessState()
	}
	if ps == nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			ps = exitErr.ProcessState
		}
	}
	if ps != nil {
		if ws, ok := ps.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				if ws.Signal() == syscall.SIGKILL {
					return "forced_kill"
				}
				return fmt.Sprintf("signal_%d", ws.Signal())
			}
			if ws.Exited() {
				if ws.ExitStatus() == 0 {
					return "graceful"
				}
				return fmt.Sprintf("exit_code_%d", ws.ExitStatus())
			}
		}
	}
	if waitErr == nil || errors.Is(waitErr, context.Canceled) {
		return "graceful"
	}
	return "error"
}
