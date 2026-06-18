# guno

A Go API for document conversion using LibreOffice.

`guno` manages a **persistent** headless LibreOffice process and talks to it
through a thin Python UNO bridge. This gives you fast document conversion
without re-launching LibreOffice for every job.

## How it works

```
your Go code  ──▶  guno.Server  ──▶  Python UNO bridge (bridge.py)  ──▶  LibreOffice (soffice)
                       │                    (JSON over stdin/stdout)         (UNO socket, port 2002)
```

- `Start()` launches LibreOffice in headless mode and connects the bridge.
- The LibreOffice and bridge processes **stay alive** between conversions.
- `Convert()` sends a job to the running bridge and returns the result.
- `Shutdown()` stops everything and cleans up temporary files.

## Requirements

- LibreOffice (`soffice`) available on the host.
- A Python interpreter with the `uno` module (typically the one bundled with
  LibreOffice, or the distro's `python3-uno` package).

See the [`Dockerfile`](./Dockerfile) for a known-good Debian setup.

## Installation

```bash
go get guno
```

## Usage

```go
package main

import (
	"context"
	"os"

	"guno"
)

func main() {
	ctx := context.Background()

	srv := guno.NewServer()
	if err := srv.Start(ctx); err != nil {
		panic(err)
	}
	defer srv.Shutdown(ctx)

	// Format mode: result bytes are returned in res.Data.
	res, err := srv.Convert(ctx, &guno.ConvertRequest{
		InputPath: "/tmp/report.rtf",
		ConvertTo: "pdf",
	})
	if err != nil {
		panic(err)
	}
	os.WriteFile("/tmp/report.pdf", res.Data, 0644)

	// Path mode: result is written to OutputPath and res.Data is nil.
	_, err = srv.Convert(ctx, &guno.ConvertRequest{
		InputPath:  "/tmp/report.rtf",
		OutputPath: "/tmp/report.png",
	})
	if err != nil {
		panic(err)
	}
}
```

### Input / output modes

A `ConvertRequest` takes exactly one input and one output:

| Field        | Meaning                                                        |
| ------------ | ------------------------------------------------------------- |
| `InputPath`  | Read input from a file on disk (mutually exclusive with `InputData`). |
| `InputData`  | Raw input bytes (mutually exclusive with `InputPath`).        |
| `OutputPath` | Write the result to a file; `ConvertResult.Data` will be `nil`. |
| `ConvertTo`  | Target format (e.g. `"pdf"`, `"png"`); result bytes are in `ConvertResult.Data`. |

`OutputPath` and `ConvertTo` are mutually exclusive.

### Server options

Configure the server with options passed to `NewServer`:

```go
srv := guno.NewServer(
	guno.WithUNOPort(2002),
	guno.WithPythonExecutable("/usr/bin/python3"),
	guno.WithStartupTimeout(90*time.Second),
	guno.WithConversionTimeout(60*time.Second),
)
```

See the option functions (`WithUNOInterface`, `WithUNOPort`, `WithExecutable`,
`WithPythonExecutable`, `WithUserInstallation`, `WithConversionTimeout`,
`WithStartupTimeout`, `WithTempDir`, `WithLogger`) in [`guno.go`](./guno.go).

## Restart handling

The server is **not** automatically restarted after a fatal error. Recovery is
an explicit decision left to the caller, via `Restart`.

### Process lifecycle

- **Between `Convert` calls:** LibreOffice and the bridge persist. Multiple
  conversions reuse the same processes — there is no per-job relaunch.
- **On `Shutdown`:** the bridge is closed and the LibreOffice process group is
  terminated gracefully (`SIGINT`, then `SIGKILL` after 10s), and temporary
  files are removed.
- **On a conversion timeout or context cancellation:** the bridge is left in an
  unknown state (a partial request may have been written), so `guno`
  **kills everything and marks the server dead** to avoid corrupting the
  protocol. It does **not** restart automatically.

### `ErrServerDead`

Once the server is dead, every subsequent `Convert` and `Info` call returns
`guno.ErrServerDead` until you call `Restart`:

```go
res, err := srv.Convert(ctx, req)
if errors.Is(err, guno.ErrServerDead) {
	// The previous job timed out / was cancelled and the server was killed.
	if err := srv.Restart(ctx); err != nil {
		// LibreOffice failed to come back up.
		return err
	}
	res, err = srv.Convert(ctx, req) // retry on a fresh instance
}
```

`Restart` shuts down any leftover processes, clears the dead flag, and starts a
fresh LibreOffice + bridge.

### Important nuances

- The kill-and-mark-dead behavior triggers **only** when the failure comes from
  the context (`ctx.Err() != nil`): a per-conversion timeout
  (`WithConversionTimeout`) or a cancelled caller context.
- A `Convert` that fails for an ordinary reason (e.g. an unknown filter or an
  unreadable document) returns a normal error and leaves the server **alive and
  usable** — no restart needed.
- Because the kill targets LibreOffice's **process group**, both the `soffice`
  launcher and the underlying `soffice.bin` are reaped together — no orphaned
  processes are left behind.

## Testing

Unit tests run anywhere and skip the integration tests when LibreOffice is not
installed:

```bash
go test ./...
```

Integration tests require LibreOffice + the Python UNO bridge. Run them in the
provided container:

```bash
docker compose run --rm test go test -v ./...
```

To confirm no LibreOffice/bridge processes are left running after a test run:

```bash
ps -e -o pid,args | grep -E 'soffice|bridge.py' | grep -v grep || echo "clean: no leftovers"
```

## License

MIT

