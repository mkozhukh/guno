package guno

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
)

// bridge manages the Python UNO bridge subprocess.
// Communication uses a JSON-line protocol over stdin/stdout.
type bridge struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	mu     sync.Mutex // serializes request/response pairs
	logger *slog.Logger

	stderr   *prefixBuffer // tail of the bridge's stderr (mirrored to os.Stderr)
	waitOnce sync.Once
	waitErr  error
}

// prefixBuffer is a bounded, concurrency-safe buffer that keeps the most recent
// bytes written to it. It is used to capture the tail of the bridge's stderr so
// that crashes (which print nothing observable otherwise) can be diagnosed.
type prefixBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (p *prefixBuffer) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n, err := p.buf.Write(b)
	if over := p.buf.Len() - p.max; over > 0 {
		p.buf.Next(over)
	}
	return n, err
}

func (p *prefixBuffer) String() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buf.String()
}

// reap waits for the process to exit (at most once) and returns a human-readable
// description of how it died, including any captured stderr. Call this only when
// the process is expected to be gone (e.g. after an unexpected read EOF).
func (b *bridge) reap() string {
	b.waitOnce.Do(func() { b.waitErr = b.cmd.Wait() })
	var sb bytes.Buffer
	if b.cmd.ProcessState != nil {
		fmt.Fprintf(&sb, "bridge process exited: %s", b.cmd.ProcessState.String())
	} else if b.waitErr != nil {
		fmt.Fprintf(&sb, "bridge wait: %v", b.waitErr)
	}
	if tail := b.stderr.String(); tail != "" {
		fmt.Fprintf(&sb, "; stderr: %s", tail)
	}
	return sb.String()
}

// bridgeRequest is a JSON command sent to the Python bridge.
type bridgeRequest struct {
	Action        string   `json:"action"`
	InPath        string   `json:"inpath,omitempty"`
	InData        string   `json:"indata,omitempty"`
	OutPath       string   `json:"outpath,omitempty"`
	ConvertTo     string   `json:"convert_to,omitempty"`
	FilterName    string   `json:"filtername,omitempty"`
	FilterOptions []string `json:"filter_options,omitempty"`
	UpdateIndex   *bool    `json:"update_index,omitempty"`
	InFilterName  string   `json:"infiltername,omitempty"`
	Password      string   `json:"password,omitempty"`
}

// bridgeResponse is a JSON response from the Python bridge.
type bridgeResponse struct {
	Status             string            `json:"status"`
	Error              string            `json:"error,omitempty"`
	Traceback          string            `json:"traceback,omitempty"`
	Data               string            `json:"data,omitempty"`
	LibreOfficeVersion string            `json:"libreoffice_version,omitempty"`
	ImportFilters      map[string]string `json:"import_filters,omitempty"`
	ExportFilters      map[string]string `json:"export_filters,omitempty"`
}

// newBridge starts the Python bridge process and waits for the "ready" signal.
//
// ctx bounds only the wait for the bridge to become ready; it must NOT be used
// as the process lifetime via exec.CommandContext. The startup context is
// short-lived (it carries the startup timeout and is cancelled as soon as
// Start returns), so binding the long-running bridge process to it would have
// the process killed (SIGKILL) the instant startup completes. The process
// lifetime is instead managed explicitly via close/kill/Shutdown.
func newBridge(ctx context.Context, pythonExe, scriptPath, unoInterface string, unoPort int, logger *slog.Logger) (*bridge, error) {
	cmd := exec.Command(pythonExe, "-u", scriptPath,
		"--interface", unoInterface,
		"--port", fmt.Sprintf("%d", unoPort),
	)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	// Let Python stderr go to our stderr for diagnostics (tracebacks, UNO
	// errors, hard crashes) while also keeping the tail in a buffer so it can
	// be attached to errors. With cmd.Stderr == nil, Go sends it to /dev/null,
	// which hides the real reason the bridge dies.
	stderrBuf := &prefixBuffer{max: 8192}
	cmd.Stderr = io.MultiWriter(os.Stderr, stderrBuf)

	logger.Info("starting UNO bridge", "python", pythonExe, "script", scriptPath)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start python bridge: %w", err)
	}

	b := &bridge{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReader(stdout),
		logger: logger,
		stderr: stderrBuf,
	}

	// Wait for the "ready" line from the bridge.
	resp, err := b.readResponse(ctx)
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return nil, fmt.Errorf("waiting for bridge ready: %w", err)
	}
	if resp.Status == "error" {
		cmd.Process.Kill()
		cmd.Wait()
		return nil, fmt.Errorf("bridge startup failed: %s", resp.Error)
	}
	if resp.Status != "ready" {
		cmd.Process.Kill()
		cmd.Wait()
		return nil, fmt.Errorf("unexpected bridge status: %s", resp.Status)
	}

	logger.Info("UNO bridge ready")
	return b, nil
}

// send sends a request to the bridge and returns the response.
func (b *bridge) send(ctx context.Context, req *bridgeRequest) (*bridgeResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	data = append(data, '\n')

	b.logger.Debug("bridge request", "action", req.Action)

	// Write request.
	if _, err := b.stdin.Write(data); err != nil {
		return nil, fmt.Errorf("write to bridge: %w", err)
	}

	// Read response with context support.
	resp, err := b.readResponse(ctx)
	if err != nil {
		// If the read failed (not a context cancellation), the bridge process
		// most likely died. Reap it to surface the exit signal and stderr tail,
		// which is the only way to diagnose a hard crash (e.g. a pyuno segfault
		// prints nothing and is not a catchable Python exception).
		if ctx.Err() == nil {
			if info := b.reap(); info != "" {
				return nil, fmt.Errorf("%w (%s)", err, info)
			}
		}
		return nil, err
	}

	if resp.Status == "error" {
		b.logger.Error("bridge error", "error", resp.Error)
		return nil, fmt.Errorf("bridge: %s", resp.Error)
	}

	return resp, nil
}

// readResponse reads a single JSON line from the bridge stdout.
// It respects context cancellation.
func (b *bridge) readResponse(ctx context.Context) (*bridgeResponse, error) {
	type result struct {
		resp *bridgeResponse
		err  error
	}
	ch := make(chan result, 1)

	go func() {
		line, err := b.stdout.ReadBytes('\n')
		if err != nil {
			ch <- result{err: fmt.Errorf("read from bridge: %w", err)}
			return
		}
		var resp bridgeResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			ch <- result{err: fmt.Errorf("unmarshal response: %w (raw: %s)", err, string(line))}
			return
		}
		ch <- result{resp: &resp}
	}()

	select {
	case r := <-ch:
		return r.resp, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// close sends a shutdown command and waits for the process to exit.
func (b *bridge) close() error {
	// Send shutdown; ignore write errors (process may already be dead).
	data, _ := json.Marshal(&bridgeRequest{Action: "shutdown"})
	data = append(data, '\n')
	b.stdin.Write(data)
	b.stdin.Close()
	b.waitOnce.Do(func() { b.waitErr = b.cmd.Wait() })
	return b.waitErr
}

// kill force-kills the bridge process immediately. Use this when the process
// is stuck and graceful shutdown is not possible (e.g. after a timeout).
func (b *bridge) kill() {
	if b.cmd.Process != nil {
		b.stdin.Close()
		b.cmd.Process.Kill()
		b.waitOnce.Do(func() { b.waitErr = b.cmd.Wait() })
	}
}

func encodeBase64(data []byte) string {
	return base64.StdEncoding.EncodeToString(data)
}

func decodeBase64(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}
