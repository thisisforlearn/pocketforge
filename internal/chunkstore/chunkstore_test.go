package chunkstore

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readAll(t *testing.T, s *Spool) []byte {
	t.Helper()
	rc, err := s.Reader()
	if err != nil {
		t.Fatalf("Reader: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return got
}

func TestSpoolReaderRoundTripChunked(t *testing.T) {
	// Task spec example: threshold 10, part size 4, 23 bytes of input
	// => Chunked true, 6 parts each <= 4 bytes, Reader == input.
	input := []byte("abcdefghijklmnopqrstuvw") // 23 bytes
	if len(input) != 23 {
		t.Fatalf("test input is %d bytes, want 23", len(input))
	}
	parent := t.TempDir()

	spool, err := SpoolReader(bytes.NewReader(input), Options{
		ThresholdBytes: 10,
		PartSize:       4,
		Dir:            parent,
	})
	if err != nil {
		t.Fatalf("SpoolReader: %v", err)
	}
	defer spool.Cleanup()

	if spool.Size != 23 {
		t.Errorf("Size = %d, want 23", spool.Size)
	}
	if !spool.Chunked {
		t.Errorf("Chunked = false, want true (23 > threshold 10)")
	}
	if len(spool.Parts) != 6 {
		t.Fatalf("len(Parts) = %d, want 6", len(spool.Parts))
	}
	if got := PartCount(spool.Size, 4); got != 6 {
		t.Errorf("PartCount(23, 4) = %d, want 6", got)
	}

	// Dir option: spool lives in a "push-*" subdir of the given dir.
	if filepath.Dir(spool.Dir) != parent {
		t.Errorf("Dir = %q, want inside %q", spool.Dir, parent)
	}
	if base := filepath.Base(spool.Dir); !strings.HasPrefix(base, "push-") {
		t.Errorf("Dir base = %q, want prefix %q", base, "push-")
	}

	for i, part := range spool.Parts {
		wantName := filepath.Join(spool.Dir, partName(i+1))
		if part != wantName {
			t.Errorf("Parts[%d] = %q, want %q", i, part, wantName)
		}
		info, err := os.Stat(part)
		if err != nil {
			t.Fatalf("Stat(%q): %v", part, err)
		}
		if info.Size() > 4 {
			t.Errorf("part %d size = %d, want <= 4", i+1, info.Size())
		}
		wantSize := int64(4)
		if i == len(spool.Parts)-1 {
			wantSize = 3 // 23 = 4*5 + 3
		}
		if info.Size() != wantSize {
			t.Errorf("part %d size = %d, want %d", i+1, info.Size(), wantSize)
		}
	}

	if got := readAll(t, spool); !bytes.Equal(got, input) {
		t.Errorf("round-trip = %q, want %q", got, input)
	}
}

func partName(n int) string {
	return fmt.Sprintf("part-%06d", n)
}

func TestSpoolReaderRoundTripBelowThreshold(t *testing.T) {
	input := []byte("hello world") // 11 bytes < threshold 100
	parent := t.TempDir()

	spool, err := SpoolReader(bytes.NewReader(input), Options{
		ThresholdBytes: 100,
		PartSize:       4,
		Dir:            parent,
	})
	if err != nil {
		t.Fatalf("SpoolReader: %v", err)
	}
	defer spool.Cleanup()

	if spool.Chunked {
		t.Errorf("Chunked = true, want false (11 <= threshold 100)")
	}
	if spool.Size != int64(len(input)) {
		t.Errorf("Size = %d, want %d", spool.Size, len(input))
	}
	// Parts are always written, even below the threshold.
	if len(spool.Parts) != 3 { // ceil(11/4)
		t.Errorf("len(Parts) = %d, want 3", len(spool.Parts))
	}
	if got := readAll(t, spool); !bytes.Equal(got, input) {
		t.Errorf("round-trip = %q, want %q", got, input)
	}
}

func TestSpoolReaderDefaultsDir(t *testing.T) {
	// Empty Dir: spool is created in the OS temp dir as "pf-push-*".
	// Default threshold/part size apply, so small input is one part and
	// not chunked.
	input := []byte("tiny")
	spool, err := SpoolReader(bytes.NewReader(input), Options{})
	if err != nil {
		t.Fatalf("SpoolReader: %v", err)
	}
	defer spool.Cleanup()

	if spool.Chunked {
		t.Errorf("Chunked = true, want false for %d bytes with default threshold", len(input))
	}
	if len(spool.Parts) != 1 {
		t.Errorf("len(Parts) = %d, want 1", len(spool.Parts))
	}
	if base := filepath.Base(spool.Dir); !strings.HasPrefix(base, "pf-push-") {
		t.Errorf("Dir base = %q, want prefix %q", base, "pf-push-")
	}
	if got := readAll(t, spool); !bytes.Equal(got, input) {
		t.Errorf("round-trip = %q, want %q", got, input)
	}

	// Defaults must be the documented values.
	if DefaultThreshold != 90<<20 {
		t.Errorf("DefaultThreshold = %d, want %d", DefaultThreshold, int64(90<<20))
	}
	if DefaultPartSize != 40<<20 {
		t.Errorf("DefaultPartSize = %d, want %d", DefaultPartSize, int64(40<<20))
	}
}

func TestSpoolReaderEmpty(t *testing.T) {
	var progress []progressCall
	spool, err := SpoolReader(bytes.NewReader(nil), Options{
		ThresholdBytes: 10,
		PartSize:       4,
		Dir:            t.TempDir(),
		Progress: func(written int64, part int) {
			progress = append(progress, progressCall{written, part})
		},
	})
	if err != nil {
		t.Fatalf("SpoolReader: %v", err)
	}
	defer spool.Cleanup()

	if spool.Size != 0 {
		t.Errorf("Size = %d, want 0", spool.Size)
	}
	if spool.Chunked {
		t.Errorf("Chunked = true, want false for empty input")
	}
	if len(spool.Parts) != 0 {
		t.Errorf("len(Parts) = %d, want 0 for empty input", len(spool.Parts))
	}
	if got := readAll(t, spool); len(got) != 0 {
		t.Errorf("round-trip = %q, want empty", got)
	}
	if len(progress) == 0 {
		t.Errorf("Progress was never called for empty input")
	} else if progress[len(progress)-1] != (progressCall{0, 0}) {
		t.Errorf("final progress call = %+v, want {0 0}", progress[len(progress)-1])
	}
}

type progressCall struct {
	written int64
	part    int
}

func TestSpoolReaderProgress(t *testing.T) {
	input := bytes.Repeat([]byte("x"), 23)
	var calls []progressCall

	spool, err := SpoolReader(bytes.NewReader(input), Options{
		ThresholdBytes: 10,
		PartSize:       4,
		Dir:            t.TempDir(),
		Progress: func(written int64, part int) {
			calls = append(calls, progressCall{written, part})
		},
	})
	if err != nil {
		t.Fatalf("SpoolReader: %v", err)
	}
	defer spool.Cleanup()

	// Progress on every part rollover, plus a final call for the last
	// (partial) part: (4,1) (8,2) (12,3) (16,4) (20,5) (23,6).
	want := []progressCall{{4, 1}, {8, 2}, {12, 3}, {16, 4}, {20, 5}, {23, 6}}
	if len(calls) != len(want) {
		t.Fatalf("progress calls = %v, want %v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("progress call %d = %+v, want %+v", i, calls[i], want[i])
		}
	}

	// A nil Progress must not panic (also exercised by the other tests).
	if _, err := SpoolReader(bytes.NewReader(input), Options{
		Dir: t.TempDir(),
	}); err != nil {
		t.Fatalf("SpoolReader with nil Progress: %v", err)
	}
}

func TestSpoolReaderProgressExactMultiple(t *testing.T) {
	// Input ending exactly on a part boundary: no trailing empty part,
	// and the final part is reported exactly once at the end.
	input := bytes.Repeat([]byte("y"), 8)
	var calls []progressCall
	spool, err := SpoolReader(bytes.NewReader(input), Options{
		PartSize: 4,
		Dir:      t.TempDir(),
		Progress: func(written int64, part int) {
			calls = append(calls, progressCall{written, part})
		},
	})
	if err != nil {
		t.Fatalf("SpoolReader: %v", err)
	}
	defer spool.Cleanup()

	if len(spool.Parts) != 2 {
		t.Fatalf("len(Parts) = %d, want 2 (no trailing empty part)", len(spool.Parts))
	}
	want := []progressCall{{4, 1}, {8, 2}}
	if len(calls) != len(want) {
		t.Fatalf("progress calls = %v, want %v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("progress call %d = %+v, want %+v", i, calls[i], want[i])
		}
	}
	if got := readAll(t, spool); !bytes.Equal(got, input) {
		t.Errorf("round-trip = %q, want %q", got, input)
	}
}

// failingReader yields its data, then fails.
type failingReader struct {
	data []byte
	off  int
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.off < len(r.data) {
		n := copy(p, r.data[r.off:])
		r.off += n
		return n, nil
	}
	return 0, r.err
}

func TestSpoolReaderErrorCleansUpDir(t *testing.T) {
	parent := t.TempDir()
	boom := errors.New("boom")
	src := &failingReader{data: []byte("abcdefghij"), err: boom}

	spool, err := SpoolReader(src, Options{PartSize: 4, Dir: parent})
	if err == nil {
		t.Fatalf("SpoolReader = %+v, want error", spool)
	}
	if spool != nil {
		t.Errorf("Spool = %+v, want nil on error", spool)
	}
	if !errors.Is(err, boom) {
		t.Errorf("error = %v, want it to wrap %v", err, boom)
	}

	// The spool subdir must have been removed.
	matches, globErr := filepath.Glob(filepath.Join(parent, "push-*"))
	if globErr != nil {
		t.Fatalf("Glob: %v", globErr)
	}
	if len(matches) != 0 {
		t.Errorf("leftover spool dirs after error: %v", matches)
	}
}

func TestSpoolCleanup(t *testing.T) {
	spool, err := SpoolReader(strings.NewReader("data to be cleaned"), Options{
		PartSize: 4,
		Dir:      t.TempDir(),
	})
	if err != nil {
		t.Fatalf("SpoolReader: %v", err)
	}

	dir := spool.Dir
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("spool dir should exist before Cleanup: %v", err)
	}
	if err := spool.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("after Cleanup, Stat(%q) err = %v, want IsNotExist", dir, err)
	}
	// Cleanup is safe to call again (RemoveAll on a missing path).
	if err := spool.Cleanup(); err != nil {
		t.Errorf("second Cleanup: %v", err)
	}
}

func TestSpoolReaderMissingPart(t *testing.T) {
	spool, err := SpoolReader(strings.NewReader("abcdefgh"), Options{
		PartSize: 4,
		Dir:      t.TempDir(),
	})
	if err != nil {
		t.Fatalf("SpoolReader: %v", err)
	}
	defer spool.Cleanup()

	if err := os.Remove(spool.Parts[0]); err != nil {
		t.Fatalf("Remove part: %v", err)
	}
	if _, err := spool.Reader(); err == nil {
		t.Errorf("Reader with missing first part = nil error, want error")
	}
}

func TestPartCount(t *testing.T) {
	cases := []struct {
		size, partSize int64
		want           int
	}{
		{0, 4, 0},
		{-1, 4, 0},
		{-100, 4, 0},
		{1, 4, 1},
		{3, 4, 1},
		{4, 4, 1},
		{5, 4, 2},
		{8, 4, 2},
		{23, 4, 6},
		{24, 4, 6},
		{25, 4, 7},
		{100, 100, 1},
		{101, 100, 2},
		// partSize <= 0 falls back to DefaultPartSize (40 MiB).
		{1, 0, 1},
		{23, 0, 1},
		{23, -5, 1},
		{0, 0, 0},
		{int64(40<<20) + 1, 0, 2},
		{int64(90 << 20), int64(40 << 20), 3}, // ceil(90/40)
	}
	for _, c := range cases {
		if got := PartCount(c.size, c.partSize); got != c.want {
			t.Errorf("PartCount(%d, %d) = %d, want %d", c.size, c.partSize, got, c.want)
		}
	}
}

// barInner returns the runes between the brackets of a ProgressBar result.
func barInner(t *testing.T, bar string) []rune {
	t.Helper()
	if strings.ContainsRune(bar, '\x1b') {
		t.Errorf("bar %q contains ANSI escape", bar)
	}
	start := strings.IndexRune(bar, '[')
	end := strings.IndexRune(bar, ']')
	if start < 0 || end < 0 || end < start {
		t.Fatalf("bar %q has no [...] section", bar)
	}
	return []rune(bar[start+1 : end])
}

func TestProgressBar(t *testing.T) {
	cases := []struct {
		name         string
		written, tot int64
		width        int
		wantBar      string // expected inner bar, "" to skip
		wantSubstr   []string
		wantWidth    int
	}{
		{
			name:       "half MB",
			written:    50 << 20,
			tot:        100 << 20,
			width:      10,
			wantBar:    "█████░░░░░",
			wantSubstr: []string{"50%", "50/100 MB"},
			wantWidth:  10,
		},
		{
			name:       "spec example scale",
			written:    123 << 20,
			tot:        200 << 20,
			width:      10,
			wantBar:    "██████░░░░",
			wantSubstr: []string{"123/200 MB"},
			wantWidth:  10,
		},
		{
			name:       "empty progress",
			written:    0,
			tot:        100 << 20,
			width:      10,
			wantBar:    "░░░░░░░░░░",
			wantSubstr: []string{"0%", "0/100 MB"},
			wantWidth:  10,
		},
		{
			name:       "complete",
			written:    100 << 20,
			tot:        100 << 20,
			width:      10,
			wantBar:    "██████████",
			wantSubstr: []string{"100%"},
			wantWidth:  10,
		},
		{
			name:       "over complete clamps",
			written:    250 << 20,
			tot:        100 << 20,
			width:      10,
			wantBar:    "██████████",
			wantSubstr: []string{"100%"},
			wantWidth:  10,
		},
		{
			name:       "quarter with width 20",
			written:    25 << 20,
			tot:        100 << 20,
			width:      20,
			wantBar:    "█████░░░░░░░░░░░░░░░",
			wantSubstr: []string{"25%"},
			wantWidth:  20,
		},
		{
			name:       "zero total",
			written:    10,
			tot:        0,
			width:      10,
			wantBar:    "░░░░░░░░░░",
			wantSubstr: []string{"0%"},
			wantWidth:  10,
		},
		{
			name:       "negative total",
			written:    10,
			tot:        -5,
			width:      10,
			wantBar:    "░░░░░░░░░░",
			wantSubstr: []string{"0%"},
			wantWidth:  10,
		},
		{
			name:       "zero complete small",
			written:    0,
			tot:        0,
			width:      10,
			wantBar:    "░░░░░░░░░░",
			wantSubstr: []string{"0%"},
			wantWidth:  10,
		},
		{
			name:       "default width",
			written:    5 << 20,
			tot:        10 << 20,
			width:      0,
			wantSubstr: []string{"50%"},
			wantWidth:  20,
		},
		{
			name:       "negative width uses default",
			written:    5 << 20,
			tot:        10 << 20,
			width:      -3,
			wantSubstr: []string{"50%"},
			wantWidth:  20,
		},
		{
			name:       "small byte counts",
			written:    60,
			tot:        100,
			width:      10,
			wantBar:    "██████░░░░",
			wantSubstr: []string{"60%", "60/100 B"},
			wantWidth:  10,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bar := ProgressBar(c.written, c.tot, c.width)
			inner := barInner(t, bar)
			if len(inner) != c.wantWidth {
				t.Errorf("bar inner width = %d (%q), want %d (full %q)", len(inner), string(inner), c.wantWidth, bar)
			}
			if c.wantBar != "" && string(inner) != c.wantBar {
				t.Errorf("bar inner = %q, want %q (full %q)", string(inner), c.wantBar, bar)
			}
			for _, sub := range c.wantSubstr {
				if !strings.Contains(bar, sub) {
					t.Errorf("bar %q does not contain %q", bar, sub)
				}
			}
		})
	}
}

func TestSpoolMaxBytes(t *testing.T) {

	spool, err := SpoolReader(strings.NewReader(strings.Repeat("x", 1000)), Options{ThresholdBytes: 10, PartSize: 100, MaxBytes: 100})

	if err == nil {

		if spool != nil {
			_ = spool.Cleanup()
		}

		t.Fatalf("expected MaxBytes error, got spool=%+v", spool)

	}
}
