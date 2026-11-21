package hud

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"strings"
	"sync"
)

// EachLine visits a file's lines from offset, terminated or not, stopping early
// when visit returns false. It returns false when the file cannot be read.
func EachLine(path string, offset int64, visit func(line []byte) bool) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return false
		}
	}
	r := bufio.NewReaderSize(f, 256*1024)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 && !visit(line) {
			return true
		}
		if err != nil {
			return err == io.EOF
		}
	}
}

// ReadTail returns up to maxBytes from a file's end, dropping the partial first
// line when it started mid-file.
func ReadTail(path string, maxBytes int64) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, false
	}
	size := fi.Size()
	mid := size > maxBytes
	if mid {
		if _, err := f.Seek(size-maxBytes, io.SeekStart); err != nil {
			return nil, false
		}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, false
	}
	if mid {
		if nl := bytes.IndexByte(data, '\n'); nl >= 0 {
			data = data[nl+1:]
		}
	}
	return data, true
}

// ContainsAny reports whether line holds any of the needles. It is the fast
// reject in front of JSON decoding on ledger scans.
func ContainsAny(line []byte, needles ...[]byte) bool {
	for _, n := range needles {
		if bytes.Contains(line, n) {
			return true
		}
	}
	return false
}

// TakeLines is the TUI adapters' output filter: strip trailing whitespace and
// drop empty lines.
func TakeLines(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, " \t\r\v\f")
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// PeriodCache is the in-process TTL used by --watch: the scan it guards is a
// full ledger walk. A one-shot render never gets a hit.
type PeriodCache[T any] struct {
	mu      sync.Mutex
	expires float64
	key     string
	val     T
	set     bool
}

// Get returns the cached value when key matches and now (monotonic-ish seconds)
// has not passed its expiry; otherwise it recomputes.
func (c *PeriodCache[T]) Get(key string, now, ttl float64, compute func() T) T {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.set && c.expires > now && c.key == key {
		return c.val
	}
	c.val, c.key, c.expires, c.set = compute(), key, now+ttl, true
	return c.val
}
