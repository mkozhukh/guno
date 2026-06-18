// Package guno provides a Go API for document conversion using LibreOffice.
//
// It manages a persistent headless LibreOffice process and communicates with it
// through a thin Python UNO bridge, giving you fast document conversion without
// re-launching LibreOffice for every job.
//
// Basic usage:
//
//	srv := guno.NewServer()
//	if err := srv.Start(ctx); err != nil { ... }
//	defer srv.Shutdown(ctx)
//
//	res, err := srv.Convert(ctx, &guno.ConvertRequest{
//	    InputPath: "/tmp/report.docx",
//	    ConvertTo: "pdf",
//	})
//	// res.Data contains the PDF bytes
package guno

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// ErrServerDead is returned when the server has been killed due to a timeout
// or crash and needs to be restarted via [Server.Restart].
var ErrServerDead = errors.New("guno: server is dead (call Restart)")

//go:embed bridge.py
var bridgeScript []byte

// Server manages a LibreOffice instance and a Python UNO bridge process.
// Create one with [NewServer], call [Server.Start] to launch LibreOffice,
// then use [Server.Convert] for document conversion jobs.
// Call [Server.Shutdown] when done.
type Server struct {
	cfg serverConfig

	lo     *exec.Cmd // LibreOffice process
	bridge *bridge   // Python UNO bridge
	mu     sync.Mutex
	dead   bool // true after a timeout kill; requires Restart()

	tmpDir     string // managed temp directory (cleaned up on Shutdown)
	scriptPath string // path to the extracted bridge.py
}

type serverConfig struct {
	unoInterface     string
	unoPort          int
	executable       string
	pythonExecutable string
	userInstallation string
	convTimeout      time.Duration
	tempDir          string
	startupTimeout   time.Duration
	logger           *slog.Logger
}

// ServerOption configures a [Server].
type ServerOption func(*serverConfig)

// WithUNOInterface sets the network interface LibreOffice listens on (default "127.0.0.1").
func WithUNOInterface(iface string) ServerOption {
	return func(c *serverConfig) { c.unoInterface = iface }
}

// WithUNOPort sets the TCP port for the LibreOffice UNO socket (default 2002).
func WithUNOPort(port int) ServerOption {
	return func(c *serverConfig) { c.unoPort = port }
}

// WithExecutable sets the path to the LibreOffice executable (default: auto-detected from PATH).
func WithExecutable(path string) ServerOption {
	return func(c *serverConfig) { c.executable = path }
}

// WithPythonExecutable sets the Python interpreter to use for the UNO bridge.
// This must be a Python installation that has the "uno" module available,
// typically the one bundled with LibreOffice (default "python3").
func WithPythonExecutable(path string) ServerOption {
	return func(c *serverConfig) { c.pythonExecutable = path }
}

// WithUserInstallation sets a custom LibreOffice user profile directory.
// If empty, a temporary directory is created and cleaned up on Shutdown.
func WithUserInstallation(path string) ServerOption {
	return func(c *serverConfig) { c.userInstallation = path }
}

// WithConversionTimeout sets the maximum duration for a single conversion.
// Zero means no timeout (default).
func WithConversionTimeout(d time.Duration) ServerOption {
	return func(c *serverConfig) { c.convTimeout = d }
}

// WithStartupTimeout sets the maximum time to wait for LibreOffice and the
// UNO bridge to become ready (default 60s).
func WithStartupTimeout(d time.Duration) ServerOption {
	return func(c *serverConfig) { c.startupTimeout = d }
}

// WithTempDir sets the base directory for temporary files.
// If empty, the OS default is used.
func WithTempDir(dir string) ServerOption {
	return func(c *serverConfig) { c.tempDir = dir }
}

// WithLogger sets a structured logger (default slog.Default()).
func WithLogger(l *slog.Logger) ServerOption {
	return func(c *serverConfig) { c.logger = l }
}

// NewServer creates a new Server. Call [Server.Start] to launch LibreOffice.
func NewServer(opts ...ServerOption) *Server {
	cfg := serverConfig{
		unoInterface:     "127.0.0.1",
		unoPort:          2002,
		pythonExecutable: "python3",
		startupTimeout:   60 * time.Second,
		logger:           slog.Default(),
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	return &Server{cfg: cfg}
}

// Start launches LibreOffice in headless mode and connects the UNO bridge.
// It blocks until the bridge reports ready or the context / startup timeout expires.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startLocked(ctx)
}

// Restart kills any existing processes and starts fresh.
// Use this to recover after [ErrServerDead].
func (s *Server) Restart(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.cfg.logger.Info("restarting server")
	s.shutdownLocked()
	s.dead = false
	return s.startLocked(ctx)
}

func (s *Server) startLocked(ctx context.Context) error {
	if s.bridge != nil {
		return fmt.Errorf("guno: server already started")
	}

	// Create a temp dir we control for the bridge script and user profile.
	if s.tmpDir == "" {
		tmpDir, err := os.MkdirTemp(s.cfg.tempDir, "guno-*")
		if err != nil {
			return fmt.Errorf("guno: create temp dir: %w", err)
		}
		s.tmpDir = tmpDir
	}

	// Write embedded bridge.py to disk.
	s.scriptPath = filepath.Join(s.tmpDir, "bridge.py")
	if err := os.WriteFile(s.scriptPath, bridgeScript, 0644); err != nil {
		return fmt.Errorf("guno: write bridge script: %w", err)
	}

	// Resolve LibreOffice executable.
	exe := s.cfg.executable
	if exe == "" {
		for _, name := range []string{"soffice", "libreoffice", "ooffice"} {
			if p, err := exec.LookPath(name); err == nil {
				exe = p
				break
			}
		}
		if exe == "" {
			return fmt.Errorf("guno: could not find LibreOffice executable in PATH")
		}
	}

	// User installation directory.
	userInstall := s.cfg.userInstallation
	if userInstall == "" {
		userInstall = filepath.Join(s.tmpDir, "user")
		if err := os.MkdirAll(userInstall, 0755); err != nil {
			return fmt.Errorf("guno: create user installation dir: %w", err)
		}
	}
	userInstallURI := "file://" + filepath.ToSlash(userInstall)

	// Start LibreOffice.
	connection := fmt.Sprintf(
		"socket,host=%s,port=%d,tcpNoDelay=1;urp;StarOffice.ComponentContext",
		s.cfg.unoInterface, s.cfg.unoPort,
	)
	s.lo = exec.Command(exe,
		"--headless",
		"--invisible",
		"--nocrashreport",
		"--nodefault",
		"--nologo",
		"--nofirststartwizard",
		"--norestore",
		fmt.Sprintf("-env:UserInstallation=%s", userInstallURI),
		fmt.Sprintf("--accept=%s", connection),
	)
	s.lo.Stderr = os.Stderr
	// Run LibreOffice in its own process group so we can reap the whole tree
	// (the "soffice" launcher forks "soffice.bin" as a child).
	setProcessGroup(s.lo)
	s.cfg.logger.Info("starting LibreOffice", "cmd", s.lo.Args)
	if err := s.lo.Start(); err != nil {
		return fmt.Errorf("guno: start LibreOffice: %w", err)
	}

	// Start the Python bridge.
	startCtx := ctx
	if s.cfg.startupTimeout > 0 {
		var cancel context.CancelFunc
		startCtx, cancel = context.WithTimeout(ctx, s.cfg.startupTimeout)
		defer cancel()
	}

	b, err := newBridge(
		startCtx,
		s.cfg.pythonExecutable,
		s.scriptPath,
		s.cfg.unoInterface,
		s.cfg.unoPort,
		s.cfg.logger,
	)
	if err != nil {
		// Clean up LibreOffice if bridge fails.
		s.lo.Process.Kill()
		s.lo.Wait()
		return fmt.Errorf("guno: start bridge: %w", err)
	}
	s.bridge = b

	s.cfg.logger.Info("server ready",
		"lo_pid", s.lo.Process.Pid,
		"bridge_pid", b.cmd.Process.Pid,
	)
	return nil
}

// Convert converts a document. The request must specify either InputPath or
// InputData, and either OutputPath or ConvertTo.
//
// If the context expires (timeout or cancellation) while LibreOffice is
// processing, the bridge and LibreOffice are killed and the server is
// marked dead. Subsequent calls return [ErrServerDead] until [Server.Restart]
// is called.
func (s *Server) Convert(ctx context.Context, req *ConvertRequest) (*ConvertResult, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.dead {
		return nil, ErrServerDead
	}
	if s.bridge == nil {
		return nil, fmt.Errorf("guno: server not started")
	}

	if s.cfg.convTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.cfg.convTimeout)
		defer cancel()
	}

	breq := &bridgeRequest{
		Action:        "convert",
		InPath:        req.InputPath,
		OutPath:       req.OutputPath,
		ConvertTo:     req.ConvertTo,
		FilterName:    req.FilterName,
		FilterOptions: req.FilterOptions,
		InFilterName:  req.InFilterName,
		Password:      req.Password,
	}
	if req.InputData != nil {
		breq.InData = encodeBase64(req.InputData)
	}
	if req.UpdateIndex {
		t := true
		breq.UpdateIndex = &t
	}

	resp, err := s.bridge.send(ctx, breq)
	if err != nil {
		// If the context timed out or was cancelled, the bridge is in an
		// unknown state — kill everything so we don't corrupt the protocol.
		if ctx.Err() != nil {
			s.cfg.logger.Error("conversion timed out, killing server",
				"err", err)
			s.killLocked()
		}
		return nil, fmt.Errorf("guno: convert: %w", err)
	}

	result := &ConvertResult{}
	if resp.Data != "" {
		data, err := decodeBase64(resp.Data)
		if err != nil {
			return nil, fmt.Errorf("guno: decode result: %w", err)
		}
		result.Data = data
	}
	return result, nil
}

// Info returns LibreOffice version and available filters.
func (s *Server) Info(ctx context.Context) (*ServerInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.dead {
		return nil, ErrServerDead
	}
	if s.bridge == nil {
		return nil, fmt.Errorf("guno: server not started")
	}

	resp, err := s.bridge.send(ctx, &bridgeRequest{Action: "info"})
	if err != nil {
		if ctx.Err() != nil {
			s.killLocked()
		}
		return nil, fmt.Errorf("guno: info: %w", err)
	}

	return &ServerInfo{
		LibreOfficeVersion: resp.LibreOfficeVersion,
		ImportFilters:      resp.ImportFilters,
		ExportFilters:      resp.ExportFilters,
	}, nil
}

// MemoryUsage returns the resident set size (RSS), in bytes, of the LibreOffice
// process tree managed by this server. It sums the RSS of every process in
// LibreOffice's process group (the "soffice" launcher and the underlying
// "soffice.bin"), which is the figure to watch for a memory-based restart policy.
//
// This is Linux-only (it reads /proc) and returns an error on other platforms.
func (s *Server) MemoryUsage() (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.dead {
		return 0, ErrServerDead
	}
	if s.lo == nil || s.lo.Process == nil {
		return 0, fmt.Errorf("guno: server not started")
	}

	// LibreOffice is started with Setpgid, so its PID is the process group id.
	return processGroupRSS(s.lo.Process.Pid)
}

// Shutdown gracefully stops the UNO bridge and LibreOffice process, then
// cleans up temporary files.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.shutdownLocked()

	var err error
	if s.tmpDir != "" {
		err = os.RemoveAll(s.tmpDir)
		s.tmpDir = ""
	}
	return err
}

// killLocked force-kills the bridge and LibreOffice, marking the server dead.
// Caller must hold s.mu.
func (s *Server) killLocked() {
	s.dead = true
	if s.bridge != nil {
		s.bridge.kill()
		s.bridge = nil
	}
	if s.lo != nil && s.lo.Process != nil {
		killProcessGroup(s.lo.Process)
		s.lo.Wait()
		s.lo = nil
	}
}

// shutdownLocked tries a graceful shutdown, falling back to kill.
// Caller must hold s.mu.
func (s *Server) shutdownLocked() {
	if s.bridge != nil {
		s.bridge.close()
		s.bridge = nil
	}

	if s.lo != nil && s.lo.Process != nil {
		terminateProcessGroup(s.lo.Process)
		done := make(chan error, 1)
		go func() { done <- s.lo.Wait() }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			killProcessGroup(s.lo.Process)
			<-done
		}
		s.lo = nil
	}
}

// ConvertRequest describes a document conversion job.
type ConvertRequest struct {
	// InputPath is the path to the input file on disk.
	// Mutually exclusive with InputData.
	InputPath string

	// InputData is the raw bytes of the input file.
	// Mutually exclusive with InputPath.
	InputData []byte

	// OutputPath is where to write the converted file.
	// Mutually exclusive with ConvertTo; if set, ConvertResult.Data will be nil.
	OutputPath string

	// ConvertTo is the target format extension (e.g. "pdf", "xlsx").
	// Mutually exclusive with OutputPath; the result bytes are in ConvertResult.Data.
	ConvertTo string

	// FilterName is the LibreOffice export filter to use. Auto-detected if empty.
	FilterName string

	// FilterOptions are export filter options in "Key=Value" format.
	FilterOptions []string

	// UpdateIndex updates document indexes (TOC, page numbers) before conversion.
	UpdateIndex bool

	// InFilterName is the LibreOffice import filter to use. Auto-detected if empty.
	InFilterName string

	// Password for opening password-protected input documents.
	Password string
}

func (r *ConvertRequest) validate() error {
	if r.InputPath == "" && r.InputData == nil {
		return fmt.Errorf("guno: must specify InputPath or InputData")
	}
	if r.InputPath != "" && r.InputData != nil {
		return fmt.Errorf("guno: InputPath and InputData are mutually exclusive")
	}
	if r.OutputPath == "" && r.ConvertTo == "" {
		return fmt.Errorf("guno: must specify OutputPath or ConvertTo")
	}
	if r.OutputPath != "" && r.ConvertTo != "" {
		return fmt.Errorf("guno: OutputPath and ConvertTo are mutually exclusive")
	}
	return nil
}

// ConvertResult holds the output of a conversion.
type ConvertResult struct {
	// Data contains the converted document bytes.
	// It is nil when ConvertRequest.OutputPath was used.
	Data []byte
}

// ServerInfo holds metadata about the running LibreOffice instance.
type ServerInfo struct {
	LibreOfficeVersion string
	ImportFilters      map[string]string
	ExportFilters      map[string]string
}
