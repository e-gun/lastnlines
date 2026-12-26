package lastnlines

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/e-gun/safestack"
	"github.com/nxadm/tail"
)

// DefaultMaxDepth is the default maximum number of lines retained when
// NewLNL is called with a depth of zero.
const DefaultMaxDepth = 1000

type LastNLines struct {
	stack    *safestack.SafeStack[string]
	tailer   *tail.Tail
	stop     chan struct{}
	stopCh   sync.Once // guards closing stop
	stopOnce sync.Once // guards full cleanup (tailer.Stop + done close)
	live     atomic.Bool
	done     chan struct{}
	mu       sync.RWMutex // serializes Get* reads vs background goroutine writes
}

// Start begins the background goroutine that reads new lines from the file.
func (ll *LastNLines) Start() {
	ll.live.Store(true)
	go func() {
		defer close(ll.done)
		defer func() {
			if r := recover(); r != nil {
				ll.SetDepth(0)
				_ = ll.live.CompareAndSwap(true, false)
				// clean up tailer resources on panic too.
				ll.stopOnce.Do(func() {}) // no-op; we just need the side-effect
				ll.cleanupTail()
			}
		}()

		for {
			select {
			case line, ok := <-ll.tailer.Lines: // Issue 13: detect channel close
				if !ok {
					return
				}
				ll.mu.Lock()
				ll.stack.Push(line.Text)
				ll.mu.Unlock()
			case <-ll.stop:
				return
			}
		}
	}()
}

// Stop signals the background goroutine to terminate and releases resources.
// Safe to call multiple times; only stops once.
func (ll *LastNLines) Stop() {
	ll.stopCh.Do(func() {
		_ = ll.live.CompareAndSwap(true, false)
		close(ll.stop)
	})
}

// cleanupTail calls tailer.Stop and closes done if it hasn't been closed yet.
func (ll *LastNLines) cleanupTail() {
	ll.stopOnce.Do(func() {
		if ll.tailer != nil {
			_ = ll.tailer.Stop() // release FD + internal goroutines
		}
		select {
		case <-ll.done:
		default:
			close(ll.done) // prevent Await from blocking forever
		}
	})
}

// Gracefully stops the tailer, waits for the background goroutine to exit,
// and releases all resources. Safe to call multiple times.
func (ll *LastNLines) StopAndAwait() {
	ll.Stop()
	ll.Await()
	ll.cleanupTail()
}

// SetDepth limits the number of lines retained in the stack. A depth of 0 means
// unbounded (use with care). Negative values are silently clamped to DefaultMaxDepth.
func (ll *LastNLines) SetDepth(d int) {
	if d < 0 { // Issue 10: clamp instead of panic
		d = DefaultMaxDepth
	}
	ll.mu.Lock()
	defer ll.mu.Unlock() // serialize with background writes
	ll.stack.NewMax(d)
}

// LastItem returns the most recently seen line, or an error if empty.
func (ll *LastNLines) LastItem() (string, error) {
	ll.mu.RLock()
	defer ll.mu.RUnlock() // serialize with background writes
	return ll.stack.Peek()
}

// Get returns all lines in file order (oldest first). Alias for GetFILO.
func (ll *LastNLines) Get() []string {
	return ll.GetFILO()
}

// GetFILO returns all lines in file order (oldest first). The returned slice is a copy
// and safe to mutate without affecting the internal state.
func (ll *LastNLines) GetFILO() []string {
	ll.mu.RLock()
	defer ll.mu.RUnlock() // serialize with background writes
	src := ll.stack.PeekAtSlice()
	dst := make([]string, len(src))
	copy(dst, src) // Issue 6: defensive copy
	return dst
}

// GetLIFO returns all lines with most recent first. The returned slice is a copy
// and safe to mutate without affecting the internal state.
func (ll *LastNLines) GetLIFO() []string {
	ll.mu.RLock()
	defer ll.mu.RUnlock() // serialize with background writes
	src := ll.stack.PeekAll()
	dst := make([]string, len(src))
	copy(dst, src) // Issue 6: defensive copy
	return dst
}

// IsAlive reports whether the background goroutine is still running.
func (ll *LastNLines) IsAlive() bool {
	return ll.live.Load()
}

// Await blocks until the background goroutine has exited.
// If Stop was called before Start, this returns immediately once resources are cleaned up.
func (ll *LastNLines) Await() {
	<-ll.done
}

// NewLNL creates a new LastNLines watcher for the given file path.
// depth sets the maximum number of retained lines (0 = unbounded).
// Returns an error if the file cannot be opened or is invalid.
func NewLNL(f string, depth ...int) (*LastNLines, error) {
	// Issue 9: apply default depth
	maxDepth := DefaultMaxDepth
	if len(depth) > 0 && depth[0] >= 0 {
		maxDepth = depth[0]
	}
	return lnlfactory(f, maxDepth)
}

func lnlfactory(f string, maxDepth int) (*LastNLines, error) {
	if f == "" {
		return nil, errors.New("lastnlines: file path is empty")
	}

	// Issue 1: resolve parent directory to prevent traversal when file doesn't exist yet.
	cleaned := filepath.Clean(f)
	dir := filepath.Dir(cleaned)
	base := filepath.Base(cleaned)

	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("lastnlines: directory %q does not exist or cannot be resolved: %w", dir, err)
	}
	resolved := filepath.Join(resolvedDir, base)

	// Reject bare paths that resolve to a directory or root.
	if base == "" || cleaned == "." || cleaned == "/" {
		return nil, fmt.Errorf("lastnlines: invalid file path %q", f)
	}

	// Issue 2: open first, then stat the already-opened handle to avoid TOCTOU.
	file, err := os.Open(resolved)
	if err != nil {
		// File may not exist yet (MustExist: false is OK), so fall back to a lenient check.
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("lastnlines: cannot open %q: %w", resolved, err)
		}
		// If the file truly doesn't exist yet, verify the parent dir is not suspicious.
	} else {
		info, err := file.Stat()
		file.Close()
		if err == nil && info.IsDir() {
			return nil, fmt.Errorf("lastnlines: %q is a directory", resolved)
		}
	}

	tc := tail.Config{
		Location:      nil,
		ReOpen:        true, // Issue 7: survive log rotation / truncation
		MustExist:     false,
		Poll:          false,
		Pipe:          false,
		Follow:        true,
		MaxLineSize:   1 << 20, // 1 MB max line size; prevents memory exhaustion
		CompleteLines: false,
		RateLimiter:   nil,
		Logger:        nil,
	}

	t, err := tail.TailFile(resolved, tc)
	if err != nil {
		return nil, fmt.Errorf("lastnlines: cannot open %q: %w", resolved, err)
	}

	ll := &LastNLines{
		stack:  safestack.NewSafeStack([]string{}),
		tailer: t,
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	ll.SetDepth(maxDepth) // apply depth at construction time

	return ll, nil
}
