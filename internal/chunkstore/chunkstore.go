// Package chunkstore spools a stream to disk in fixed-size part files.
//
// SpoolReader streams its input to part files without loading it into
// memory, so arbitrarily large inputs can be handled. The resulting Spool
// can be read back as one concatenated stream via Spool.Reader and removed
// with Spool.Cleanup.
package chunkstore

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
)

// DefaultThreshold is the default size above which a spool is reported as
// chunked: 90 MiB.
const DefaultThreshold = 90 << 20

// DefaultPartSize is the default maximum size of one part file: 40 MiB.
const DefaultPartSize = 40 << 20

// Options controls SpoolReader.
type Options struct {
	// ThresholdBytes is the size above which Spool.Chunked is true.
	// If <= 0, DefaultThreshold is used.
	ThresholdBytes int64
	// PartSize is the maximum size of each part file.
	// If <= 0, DefaultPartSize is used.
	PartSize int64
	// Dir is the parent directory in which the spool directory is created.
	// If empty, the spool directory is created directly in the OS temp
	// directory ("pf-push-*"). If set, a subdirectory is created inside it
	// ("push-*").
	Dir string
	// Progress, if non-nil, is called on every part rollover and once at
	// the end. written is the total number of bytes written so far and
	// part is the 1-based number of the part just completed (0 when no
	// part was written, e.g. for empty input at the final call).
	Progress func(written int64, part int)
	// MaxBytes, when > 0, aborts spooling (and removes the spool dir) once
	// more than MaxBytes have been read.
	MaxBytes int64
}

// Spool is a stream spooled to disk as a sequence of part files.
type Spool struct {
	// Dir is the spool directory containing Parts.
	Dir string
	// Parts are the part file paths, in order.
	Parts []string
	// Size is the total number of bytes spooled.
	Size int64
	// Chunked reports whether Size exceeds the configured threshold.
	Chunked bool
}

// partWriter writes to a sequence of part files, rolling over to a new
// file whenever the current part reaches partSize.
type partWriter struct {
	dir      string
	partSize int64
	progress func(written int64, part int)

	file          *os.File
	parts         []string
	writtenInPart int64
	total         int64
}

func (w *partWriter) openNext() error {
	path := filepath.Join(w.dir, fmt.Sprintf("part-%06d", len(w.parts)+1))
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w.file = f
	w.writtenInPart = 0
	w.parts = append(w.parts, path)
	return nil
}

// rollover closes the current part (if any) and reports progress for it.
func (w *partWriter) rollover() error {
	if w.file != nil {
		err := w.file.Close()
		w.file = nil
		w.writtenInPart = 0
		if err != nil {
			return err
		}
	}
	if w.progress != nil {
		w.progress(w.total, len(w.parts))
	}
	return nil
}

func (w *partWriter) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		if w.file == nil {
			if err := w.openNext(); err != nil {
				return written, err
			}
		}
		if w.writtenInPart >= w.partSize {
			if err := w.rollover(); err != nil {
				return written, err
			}
			continue
		}
		remaining := w.partSize - w.writtenInPart
		chunk := len(p) - written
		if remaining < int64(chunk) {
			chunk = int(remaining)
		}
		n, err := w.file.Write(p[written : written+chunk])
		if n > 0 {
			w.writtenInPart += int64(n)
			w.total += int64(n)
			written += n
		}
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
		// If the part just filled and more data remains, the next loop
		// iteration rolls over to a fresh part (and reports progress).
	}
	return written, nil
}

// finish closes the current part, if any, and reports final progress.
func (w *partWriter) finish() error {
	if w.file != nil {
		err := w.file.Close()
		w.file = nil
		w.writtenInPart = 0
		if err != nil {
			return err
		}
	}
	if w.progress != nil {
		w.progress(w.total, len(w.parts))
	}
	return nil
}

// abort closes the current part without reporting final progress.
func (w *partWriter) abort() {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
}

// SpoolReader streams r to part files on disk without loading it into
// memory. Part files are named part-000001, part-000002, ... and each is
// at most the effective PartSize. Chunked reports whether the total size
// exceeds the effective threshold.
//
// On any error, the spool directory is removed and a nil Spool is returned
// with the error.
type maxReader struct {
	r      io.Reader
	remain int64
}

func (m *maxReader) Read(p []byte) (int, error) {
	if m.remain <= 0 {
		// one more byte would exceed the cap
		one := make([]byte, 1)
		n, err := m.r.Read(one)
		if n > 0 {
			return 0, errors.New("chunkstore: input exceeds MaxBytes")
		}
		return 0, err
	}
	if int64(len(p)) > m.remain {
		p = p[:m.remain+1] // +1 to detect overflow on the next read past cap
	}
	n, err := m.r.Read(p)
	m.remain -= int64(n)
	return n, err
}

// Options.MaxBytes (when >0) aborts spooling once more than MaxBytes have
// been read; the partial spool directory is removed. Callers should ALSO
// pre-check Content-Length when known — MaxBytes is the safety net, not
// the early reject.
func SpoolReader(r io.Reader, opts Options) (*Spool, error) {
	if r == nil {
		return nil, errors.New("chunkstore: nil reader")
	}

	threshold := opts.ThresholdBytes
	if threshold <= 0 {
		threshold = DefaultThreshold
	}
	partSize := opts.PartSize
	if partSize <= 0 {
		partSize = DefaultPartSize
	}

	var dir string
	var err error
	if opts.Dir == "" {
		dir, err = os.MkdirTemp("", "pf-push-*")
	} else {
		if err := os.MkdirAll(opts.Dir, 0o755); err != nil {
			return nil, err
		}
		dir, err = os.MkdirTemp(opts.Dir, "push-*")
	}
	if err != nil {
		return nil, err
	}

	pw := &partWriter{
		dir:      dir,
		partSize: partSize,
		progress: opts.Progress,
	}

	src := r
	if opts.MaxBytes > 0 {
		src = &maxReader{r: r, remain: opts.MaxBytes}
	}
	buf := make([]byte, 256<<10)
	if _, err := io.CopyBuffer(pw, src, buf); err != nil {
		pw.abort()
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("chunkstore: spooling: %w", err)
	}
	if err := pw.finish(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("chunkstore: spooling: %w", err)
	}

	spool := &Spool{
		Dir:   dir,
		Parts: pw.parts,
		Size:  pw.total,
	}
	spool.Chunked = spool.Size > threshold
	return spool, nil
}

// multiReadCloser reads a sequence of files as one concatenated stream,
// opening the next file on EOF and closing the current file. Close closes
// whichever file is currently open.
type multiReadCloser struct {
	parts   []string
	next    int // index of the next part to open
	current *os.File
	closed  bool
}

func (m *multiReadCloser) openNext() error {
	f, err := os.Open(m.parts[m.next])
	if err != nil {
		return err
	}
	m.next++
	m.current = f
	return nil
}

func (m *multiReadCloser) Read(p []byte) (int, error) {
	if m.closed {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if m.current == nil {
			if m.next >= len(m.parts) {
				return 0, io.EOF
			}
			if err := m.openNext(); err != nil {
				return 0, err
			}
		}
		n, err := m.current.Read(p)
		if n > 0 {
			if err != nil && err != io.EOF {
				return n, err // preserve non-EOF errors instead of dropping them
			}
			return n, nil
		}
		if err == io.EOF {
			_ = m.current.Close()
			m.current = nil
			continue
		}
		return n, err
	}
}

func (m *multiReadCloser) Close() error {
	if m.closed {
		return nil
	}
	m.closed = true
	if m.current != nil {
		err := m.current.Close()
		m.current = nil
		return err
	}
	return nil
}

// Reader returns a reader over the concatenation of Parts, in order. The
// caller must Close it. If there are no parts, it yields EOF immediately.
func (s *Spool) Reader() (io.ReadCloser, error) {
	if s == nil {
		return nil, errors.New("chunkstore: nil spool")
	}
	parts := append([]string(nil), s.Parts...)
	m := &multiReadCloser{parts: parts}
	if len(parts) > 0 {
		if err := m.openNext(); err != nil {
			_ = m.Close()
			return nil, err
		}
	}
	return m, nil
}

// Cleanup removes the spool directory and everything in it.
func (s *Spool) Cleanup() error {
	if s == nil || s.Dir == "" {
		return nil
	}
	return os.RemoveAll(s.Dir)
}

// PartCount returns the number of parts needed to hold size bytes with
// the given part size: ceil(size/partSize), and 0 for size <= 0. If
// partSize <= 0, DefaultPartSize is used.
func PartCount(size, partSize int64) int {
	if partSize <= 0 {
		partSize = DefaultPartSize
	}
	if size <= 0 {
		return 0
	}
	return int((size-1)/partSize + 1)
}

// formatSizeValue formats v in units of divisor (1, KiB, MiB, ...),
// using an integer when v is an exact multiple of divisor and one
// decimal place otherwise.
func formatSizeValue(v, divisor int64) string {
	if divisor <= 1 {
		return fmt.Sprintf("%d", v)
	}
	if v%divisor == 0 {
		return fmt.Sprintf("%d", v/divisor)
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(v)/float64(divisor)), ".0")
}

// formatSizePair formats written/total (both in bytes) with a common unit
// chosen from total (or written when total <= 0), e.g. "123/200 MB".
func formatSizePair(written, total int64) string {
	basis := total
	if basis <= 0 {
		basis = written
	}
	var divisor int64 = 1
	var suffix = "B"
	switch {
	case basis >= 1<<40:
		divisor, suffix = 1<<40, "TB"
	case basis >= 1<<30:
		divisor, suffix = 1<<30, "GB"
	case basis >= 1<<20:
		divisor, suffix = 1<<20, "MB"
	case basis >= 1<<10:
		divisor, suffix = 1<<10, "KB"
	}
	return fmt.Sprintf("%s/%s %s",
		formatSizeValue(written, divisor),
		formatSizeValue(total, divisor),
		suffix)
}

// ProgressBar returns a plain-text progress bar, e.g.
// "[██████░░░░] 60% 123/200 MB", with no ANSI colour codes. written and
// total are byte counts, displayed in a common unit (B, KB, MB, GB, ...)
// chosen from total. width is the number of cells inside the brackets;
// if width <= 0, 20 is used. If total <= 0, the bar is empty and the
// percentage is 0.
func ProgressBar(written, total int64, width int) string {
	if width <= 0 {
		width = 20
	}
	if written < 0 {
		written = 0
	}
	if total < 0 {
		total = 0
	}

	pct := 0.0
	if total > 0 {
		pct = float64(written) / float64(total) * 100
	}
	if pct > 100 {
		pct = 100
	}
	if pct < 0 || math.IsNaN(pct) {
		pct = 0
	}

	filled := int(pct / 100 * float64(width))
	if filled > width {
		filled = width
	}
	if filled < 0 {
		filled = 0
	}

	bar := strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
	return fmt.Sprintf("[%s] %.0f%% %s", bar, pct, formatSizePair(written, total))
}
