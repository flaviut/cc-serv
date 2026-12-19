package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"syscall"
)

const maxDiagnostic = 8 << 20

func listenUnix(path string) (net.Listener, func(), error) {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, nil, errors.New("another daemon owns the launcher socket")
	}
	// The lock makes it safe to remove a socket left by a crashed daemon.
	info, err := os.Lstat(path)
	if err == nil && info.Mode()&os.ModeSocket == 0 {
		err = errors.New("launcher socket path exists and is not a socket")
	} else if err == nil {
		err = os.Remove(path)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		lock.Close()
		return nil, nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		lock.Close()
		return nil, nil, err
	}
	closeSocket := func() { ln.Close(); lock.Close() }
	if err := os.Chmod(path, 0600); err != nil {
		closeSocket()
		return nil, nil, err
	}
	return ln, closeSocket, nil
}

type diagnostics struct {
	bytes.Buffer
	truncated bool
}

func (b *diagnostics) Write(p []byte) (int, error) {
	n := len(p)
	remaining := maxDiagnostic - b.Len()
	if len(p) > remaining {
		p = p[:remaining]
		b.truncated = true
	}
	b.Buffer.Write(p)
	return n, nil
}

func runCompiler(ctx context.Context, cmd *exec.Cmd) (result, error) {
	var stdout, stderr diagnostics
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	out := result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if stdout.truncated || stderr.truncated {
		out.Stderr = append(out.Stderr, []byte("\ncc-serv: compiler diagnostics truncated\n")...)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return out, ctxErr
	}
	if err == nil {
		return out, nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return out, err
	}
	out.Code = max(1, exit.ExitCode())
	return out, nil
}
