package streaming

import (
	"io"
	"sync"
)

// drainSource is a stream read by one draining goroutine that other
// goroutines may close. Stream converters are not safe for a Close that
// overlaps a Read: Close hands their buffers back to a pool shared by every
// request while Read still writes to them. So Close never overlaps a Read
// here: one that arrives during a Read is carried out by the reading
// goroutine as soon as that Read returns, and every later Read fails without
// touching the source.
//
// Close therefore does not unblock a pending Read. Cancelling the request
// context does, since provider bodies are bound to it.
type drainSource struct {
	src io.ReadCloser

	mu      sync.Mutex
	reading bool
	closing bool

	closeOnce sync.Once
	closeErr  error
}

func (d *drainSource) Read(p []byte) (int, error) {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return 0, ErrStreamClosed
	}
	d.reading = true
	d.mu.Unlock()

	n, err := d.src.Read(p)

	d.mu.Lock()
	d.reading = false
	closing := d.closing
	d.mu.Unlock()
	if closing {
		_ = d.closeSource()
	}
	return n, err
}

// Close closes the source now, or once the Read in flight returns; in that
// case it returns nil and the close error is dropped.
func (d *drainSource) Close() error {
	d.mu.Lock()
	d.closing = true
	reading := d.reading
	d.mu.Unlock()
	if reading {
		return nil
	}
	return d.closeSource()
}

func (d *drainSource) closeSource() error {
	d.closeOnce.Do(func() { d.closeErr = d.src.Close() })
	return d.closeErr
}
