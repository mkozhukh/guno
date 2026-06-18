package guno

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Option tests
// ---------------------------------------------------------------------------

func TestNewServerDefaults(t *testing.T) {
	srv := NewServer()
	if srv.cfg.unoInterface != "127.0.0.1" {
		t.Errorf("unoInterface = %q, want %q", srv.cfg.unoInterface, "127.0.0.1")
	}
	if srv.cfg.unoPort != 2002 {
		t.Errorf("unoPort = %d, want %d", srv.cfg.unoPort, 2002)
	}
	if srv.cfg.pythonExecutable != "python3" {
		t.Errorf("pythonExecutable = %q, want %q", srv.cfg.pythonExecutable, "python3")
	}
	if srv.cfg.startupTimeout != 60*time.Second {
		t.Errorf("startupTimeout = %v, want %v", srv.cfg.startupTimeout, 60*time.Second)
	}
}

func TestNewServerOptions(t *testing.T) {
	srv := NewServer(
		WithUNOInterface("0.0.0.0"),
		WithUNOPort(3000),
		WithExecutable("/opt/lo/soffice"),
		WithPythonExecutable("/opt/lo/python"),
		WithUserInstallation("/tmp/myprofile"),
		WithConversionTimeout(30*time.Second),
		WithStartupTimeout(120*time.Second),
		WithTempDir("/tmp/guno"),
	)
	if srv.cfg.unoInterface != "0.0.0.0" {
		t.Errorf("unoInterface = %q", srv.cfg.unoInterface)
	}
	if srv.cfg.unoPort != 3000 {
		t.Errorf("unoPort = %d", srv.cfg.unoPort)
	}
	if srv.cfg.executable != "/opt/lo/soffice" {
		t.Errorf("executable = %q", srv.cfg.executable)
	}
	if srv.cfg.pythonExecutable != "/opt/lo/python" {
		t.Errorf("pythonExecutable = %q", srv.cfg.pythonExecutable)
	}
	if srv.cfg.userInstallation != "/tmp/myprofile" {
		t.Errorf("userInstallation = %q", srv.cfg.userInstallation)
	}
	if srv.cfg.convTimeout != 30*time.Second {
		t.Errorf("convTimeout = %v", srv.cfg.convTimeout)
	}
	if srv.cfg.startupTimeout != 120*time.Second {
		t.Errorf("startupTimeout = %v", srv.cfg.startupTimeout)
	}
	if srv.cfg.tempDir != "/tmp/guno" {
		t.Errorf("tempDir = %q", srv.cfg.tempDir)
	}
}

// ---------------------------------------------------------------------------
// ConvertRequest validation
// ---------------------------------------------------------------------------

func TestConvertRequestValidation(t *testing.T) {
	tests := []struct {
		name    string
		req     ConvertRequest
		wantErr bool
	}{
		{
			name:    "no input",
			req:     ConvertRequest{ConvertTo: "pdf"},
			wantErr: true,
		},
		{
			name:    "both inputs",
			req:     ConvertRequest{InputPath: "/f.docx", InputData: []byte("x"), ConvertTo: "pdf"},
			wantErr: true,
		},
		{
			name:    "no output",
			req:     ConvertRequest{InputPath: "/f.docx"},
			wantErr: true,
		},
		{
			name:    "both outputs",
			req:     ConvertRequest{InputPath: "/f.docx", OutputPath: "/o.pdf", ConvertTo: "pdf"},
			wantErr: true,
		},
		{
			name:    "valid path-to-path",
			req:     ConvertRequest{InputPath: "/f.docx", OutputPath: "/o.pdf"},
			wantErr: false,
		},
		{
			name:    "valid path-to-format",
			req:     ConvertRequest{InputPath: "/f.docx", ConvertTo: "pdf"},
			wantErr: false,
		},
		{
			name:    "valid data-to-format",
			req:     ConvertRequest{InputData: []byte("data"), ConvertTo: "pdf"},
			wantErr: false,
		},
		{
			name:    "valid data-to-path",
			req:     ConvertRequest{InputData: []byte("data"), OutputPath: "/o.pdf"},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.req.validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Bridge protocol serialization
// ---------------------------------------------------------------------------

func TestBridgeRequestJSON(t *testing.T) {
	updateIdx := true
	req := bridgeRequest{
		Action:        "convert",
		InPath:        "/tmp/in.docx",
		ConvertTo:     "pdf",
		FilterOptions: []string{"Quality=90"},
		UpdateIndex:   &updateIdx,
	}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var decoded bridgeRequest
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.Action != "convert" {
		t.Errorf("action = %q", decoded.Action)
	}
	if decoded.InPath != "/tmp/in.docx" {
		t.Errorf("inpath = %q", decoded.InPath)
	}
	if decoded.ConvertTo != "pdf" {
		t.Errorf("convert_to = %q", decoded.ConvertTo)
	}
	if decoded.UpdateIndex == nil || !*decoded.UpdateIndex {
		t.Errorf("update_index = %v", decoded.UpdateIndex)
	}
}

func TestBridgeRequestOmitsEmpty(t *testing.T) {
	req := bridgeRequest{Action: "info"}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	// Should only contain "action", no empty fields.
	var raw map[string]interface{}
	json.Unmarshal(data, &raw)
	if len(raw) != 1 {
		t.Errorf("expected 1 field, got %d: %s", len(raw), string(data))
	}
}

func TestBridgeResponseParsing(t *testing.T) {
	raw := `{"status":"ok","data":"SGVsbG8=","libreoffice_version":"7.6.2"}`
	var resp bridgeResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != "ok" {
		t.Errorf("status = %q", resp.Status)
	}
	if resp.LibreOfficeVersion != "7.6.2" {
		t.Errorf("version = %q", resp.LibreOfficeVersion)
	}
	decoded, err := decodeBase64(resp.Data)
	if err != nil {
		t.Fatal(err)
	}
	if string(decoded) != "Hello" {
		t.Errorf("data = %q", string(decoded))
	}
}

// ---------------------------------------------------------------------------
// Base64 helpers
// ---------------------------------------------------------------------------

func TestBase64RoundTrip(t *testing.T) {
	original := []byte("hello world \x00\xff binary data")
	encoded := encodeBase64(original)
	decoded, err := decodeBase64(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if string(decoded) != string(original) {
		t.Errorf("round-trip failed")
	}
}

// ---------------------------------------------------------------------------
// Server state guards
// ---------------------------------------------------------------------------

func TestConvertBeforeStart(t *testing.T) {
	srv := NewServer()
	_, err := srv.Convert(context.Background(), &ConvertRequest{
		InputPath: "/f.docx",
		ConvertTo: "pdf",
	})
	if err == nil {
		t.Error("expected error calling Convert before Start")
	}
}

func TestInfoBeforeStart(t *testing.T) {
	srv := NewServer()
	_, err := srv.Info(context.Background())
	if err == nil {
		t.Error("expected error calling Info before Start")
	}
}

func TestShutdownBeforeStart(t *testing.T) {
	srv := NewServer()
	// Shutdown on a never-started server should not panic.
	err := srv.Shutdown(context.Background())
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Integration tests (require a working LibreOffice + Python UNO bridge)
// ---------------------------------------------------------------------------

// pdfMagic is the signature at the start of every PDF file.
var pdfMagic = []byte("%PDF-")
var pngMagic = []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}

// hasLibreOffice reports whether a LibreOffice executable is available.
func hasLibreOffice() bool {
	for _, name := range []string{"soffice", "libreoffice", "ooffice"} {
		if _, err := exec.LookPath(name); err == nil {
			return true
		}
	}
	return false
}

// startTestServer launches a real server for integration tests, skipping the
// test when LibreOffice is not installed in the environment.
func startTestServer(t *testing.T) *Server {
	t.Helper()
	if !hasLibreOffice() {
		t.Skip("LibreOffice not found in PATH; skipping integration test")
	}

	srv := NewServer(
		WithStartupTimeout(90*time.Second),
		WithConversionTimeout(60*time.Second),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	return srv
}

// TestServerInfo confirms the UNO bridge actually works end-to-end without
// doing any document conversion: it talks to LibreOffice over UNO to fetch the
// version and filter lists. If this passes but Convert crashes, the problem is
// in document load/store, not UNO connectivity.
func TestServerInfo(t *testing.T) {
	srv := startTestServer(t)

	info, err := srv.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.LibreOfficeVersion == "" {
		t.Error("empty LibreOffice version")
	}
	if len(info.ImportFilters) == 0 {
		t.Error("no import filters reported")
	}
	if len(info.ExportFilters) == 0 {
		t.Error("no export filters reported")
	}
	t.Logf("LibreOffice %s, %d import / %d export filters",
		info.LibreOfficeVersion, len(info.ImportFilters), len(info.ExportFilters))
}

// TestConvertRTFToPDF uses format mode (ConvertTo): the converted bytes are
// returned in ConvertResult.Data.
// TestMemoryUsage checks that the server reports a non-zero RSS for the running
// LibreOffice process group. Memory reporting is Linux-only (reads /proc).
func TestMemoryUsage(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("MemoryUsage is only supported on Linux")
	}
	srv := startTestServer(t)

	rss, err := srv.MemoryUsage()
	if err != nil {
		t.Fatalf("MemoryUsage: %v", err)
	}
	if rss == 0 {
		t.Fatal("MemoryUsage returned 0, want a non-zero RSS")
	}
	t.Logf("LibreOffice process group RSS: %d bytes (%.1f MiB)",
		rss, float64(rss)/(1024*1024))
}

func TestConvertRTFToPDF(t *testing.T) {
	srv := startTestServer(t)

	res, err := srv.Convert(context.Background(), &ConvertRequest{
		InputPath: filepath.Join("testdata", "report.rtf"),
		ConvertTo: "pdf",
	})
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if len(res.Data) == 0 {
		t.Fatal("Convert returned empty data")
	}
	if !bytes.HasPrefix(res.Data, pdfMagic) {
		t.Errorf("output is not a PDF file")
	}
}

// TestConvertRTFToPNG uses path mode (OutputPath): the result is written to the
// given file and ConvertResult.Data is nil, so the test verifies the file on
// disk rather than the returned bytes.
func TestConvertRTFToPNG(t *testing.T) {
	srv := startTestServer(t)

	out := filepath.Join(t.TempDir(), "report.png")
	res, err := srv.Convert(context.Background(), &ConvertRequest{
		InputPath:  filepath.Join("testdata", "report.rtf"),
		OutputPath: out,
	})
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if res.Data != nil {
		t.Errorf("expected nil Data in path mode, got %d bytes", len(res.Data))
	}

	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read output file: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("output file is empty")
	}
	if !bytes.HasPrefix(data, pngMagic) {
		t.Errorf("output is not a PNG file")
	}
}

func TestDeadServerReturnsError(t *testing.T) {
	srv := NewServer()
	// Simulate a dead server.
	srv.dead = true

	_, err := srv.Convert(context.Background(), &ConvertRequest{
		InputPath: "/f.docx",
		ConvertTo: "pdf",
	})
	if err != ErrServerDead {
		t.Errorf("Convert: got %v, want ErrServerDead", err)
	}

	_, err = srv.Info(context.Background())
	if err != ErrServerDead {
		t.Errorf("Info: got %v, want ErrServerDead", err)
	}
}
