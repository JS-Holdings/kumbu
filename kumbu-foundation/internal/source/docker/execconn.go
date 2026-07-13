package docker

import (
	"context"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strings"
	"time"
)

// execConn adapts a subprocess's stdio into a net.Conn — the connhelper
// trick: `ssh <host> docker system dial-stdio` proxies the remote Docker
// socket over the ssh channel, so remote collection needs no open port and
// no TLS material, just the operator's existing ssh access. One subprocess
// per connection (events, each log follow, stats), exactly like Docker's own
// ssh:// support.
type execConn struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
}

func startExecConn(ctx context.Context, name string, args ...string) (net.Conn, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	c := &execConn{cmd: cmd, stdin: stdin, stdout: stdout}
	go func() {
		if err := cmd.Wait(); err != nil && stderr.Len() > 0 {
			// The error surfaces through the broken pipe; stderr is the
			// useful part (auth failures, unknown host keys).
			_ = err
		}
	}()
	return c, nil
}

func (c *execConn) Read(p []byte) (int, error)  { return c.stdout.Read(p) }
func (c *execConn) Write(p []byte) (int, error) { return c.stdin.Write(p) }

func (c *execConn) Close() error {
	c.stdin.Close()
	c.stdout.Close()
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	return nil
}

type execAddr struct{ s string }

func (a execAddr) Network() string { return "exec" }
func (a execAddr) String() string  { return a.s }

func (c *execConn) LocalAddr() net.Addr  { return execAddr{"local"} }
func (c *execConn) RemoteAddr() net.Addr { return execAddr{c.cmd.Path} }

// Deadlines are unsupported on pipes; the HTTP transport's own timeouts
// (response header, context cancellation) bound the calls instead.
func (c *execConn) SetDeadline(time.Time) error      { return nil }
func (c *execConn) SetReadDeadline(time.Time) error  { return nil }
func (c *execConn) SetWriteDeadline(time.Time) error { return nil }

// sshArgs builds the ssh invocation for an ssh://user@host[:port] address.
func sshArgs(target string) ([]string, error) {
	rest := strings.TrimPrefix(target, "ssh://")
	if rest == "" {
		return nil, fmt.Errorf("docker: empty ssh address")
	}
	host := rest
	port := ""
	if i := strings.LastIndexByte(rest, ':'); i >= 0 && !strings.Contains(rest[i+1:], "@") {
		host, port = rest[:i], rest[i+1:]
	}
	args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10"}
	if port != "" {
		args = append(args, "-p", port)
	}
	args = append(args, "--", host, "docker", "system", "dial-stdio")
	return args, nil
}
