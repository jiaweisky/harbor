package agent

import (
	"compress/gzip"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// RawStream writes each task's CLI stdout and stderr under dir for replay and
// debugging. A nil RawStream disables it.
type RawStream struct {
	dir      string
	compress bool
}

// NewRawStream returns nil when dir is empty.
func NewRawStream(dir string, compress bool) *RawStream {
	if dir == "" {
		return nil
	}

	return &RawStream{dir: dir, compress: compress}
}

// Runtime holds the process-wide facilities shared by all runners: orphan
// tracking and raw stream logging. It is created once by the composition root
// and injected into every launcher.
type Runtime struct {
	Procs *ProcRegistry
	Raw   *RawStream
}

// ShutdownGrace bounds how long the CLIs get to exit on their own before the
// remaining process groups are forced.
const ShutdownGrace = 5 * time.Second

// Close stops every CLI process this instance started. Harbor owns those
// processes, so it terminates them itself rather than relying on each CLI to
// notice that Harbor is going away: a server-backed CLI keeps running after its
// parent exits, and an agent's background process outlives its turn. Anything
// still standing is forced after ShutdownGrace.
//
// This is the clean-shutdown path. SweepOrphans covers the other one: a previous
// Harbor that died without getting here.
func (r *Runtime) Close() error {
	if r == nil || r.Procs == nil {
		return nil
	}

	r.Procs.KillAll(ShutdownGrace)

	return nil
}

// NewRuntime builds the runtime facilities. An empty stateDir disables orphan
// tracking; an empty rawStreamDir disables raw stream logging.
//
// It also makes this process the subreaper for its descendants. A background
// process a CLI detaches would otherwise be reparented to init and escape every
// later sweep; as a subreaper Harbor adopts it instead and can still find it.
func NewRuntime(stateDir, rawStreamDir string, rawStreamCompress bool) *Runtime {
	if err := becomeSubreaper(); err != nil {
		slog.Warn("cannot become the subreaper for CLI descendants; a detached background process may outlive Harbor",
			"error", err)
	}

	return &Runtime{Procs: NewProcRegistry(stateDir), Raw: NewRawStream(rawStreamDir, rawStreamCompress)}
}

// open opens the task's raw stdout/stderr logs; both are nil when disabled.
func (r *RawStream) open(taskID string) (io.WriteCloser, io.WriteCloser) {
	if r == nil {
		return nil, nil
	}

	return openRawFile(filepath.Join(r.dir, taskID+".out"), r.compress),
		openRawFile(filepath.Join(r.dir, taskID+".err"), r.compress)
}

func openRawFile(path string, compress bool) io.WriteCloser {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil
	}

	if compress {
		path += ".gz"
	}

	f, err := os.Create(path)
	if err != nil {
		return nil
	}

	if !compress {
		return f
	}

	return &gzipFile{gz: gzip.NewWriter(f), f: f}
}

// closeRaw closes a raw stream writer if set.
func closeRaw(w io.WriteCloser) {
	if w != nil {
		_ = w.Close()
	}
}

// gzipFile gzips writes and closes the underlying file with the gzip writer.
type gzipFile struct {
	gz *gzip.Writer
	f  *os.File
}

func (g *gzipFile) Write(p []byte) (int, error) { return g.gz.Write(p) }

func (g *gzipFile) Close() error {
	err := g.gz.Close()
	if e := g.f.Close(); err == nil {
		err = e
	}

	return err
}
