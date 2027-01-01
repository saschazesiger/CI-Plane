package cache

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"
)

const (
	// A single connection to GitHub's storage is slow from far away, so an
	// entry is downloaded in parts, some of them at the same time, as the
	// actions themselves do.
	partSize    = 4 << 20
	parallel    = 8
	partTries   = 4
	copyBuffer  = 256 << 10
	flightLimit = 30 * time.Minute
)

var errClient = errors.New("the client is gone")

// flight is an entry on its way from GitHub to the disk. Every job that
// wants it meanwhile reads from the same file as it grows.
type flight struct {
	e     entry
	file  *os.File
	parts int

	mu     sync.Mutex
	change *sync.Cond
	done   []int64 // bytes of each part that are in the file
	first  int     // the first part that is not complete
	err    error
	refs   int
}

// flight returns the download of e, starting it if nobody did. nil means
// that it is not to be stored: the disk is full, or the entry too large.
func (s *Server) flight(e entry) *flight {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := e.name()
	if f := s.flights[name]; f != nil {
		f.hold()
		// It is downloaded once, for whoever came first.
		s.disk.count(s.now(), e.size, true)
		return f
	}
	file, err := s.disk.create(name, e.size)
	if err != nil {
		if !errors.Is(err, errNoRoom) {
			s.logf("nothing can be stored: %v", err)
		}
		return nil
	}
	s.disk.count(s.now(), e.size, false)
	f := &flight{e: e, file: file, parts: int((e.size + partSize - 1) / partSize), refs: 2}
	f.done = make([]int64, f.parts)
	f.change = sync.NewCond(&f.mu)
	s.flights[name] = f
	go func() {
		// Not with the context of the job that came first: the others, and
		// those after them, want the entry also when that one is cancelled.
		ctx, cancel := context.WithTimeout(context.Background(), flightLimit)
		err := f.fetch(ctx, s)
		cancel()
		if err == nil {
			err = s.disk.finish(name, file)
		}
		if err != nil {
			s.disk.drop(name)
			f.fail(err)
		}
		s.mu.Lock()
		delete(s.flights, name)
		s.mu.Unlock()
		f.release()
	}()
	return f
}

func (f *flight) hold() {
	f.mu.Lock()
	f.refs++
	f.mu.Unlock()
}

func (f *flight) release() {
	f.mu.Lock()
	f.refs--
	last := f.refs == 0
	f.mu.Unlock()
	if last {
		_ = f.file.Close()
	}
}

func (f *flight) fail(err error) {
	f.mu.Lock()
	if f.err == nil {
		f.err = err
	}
	f.mu.Unlock()
	f.change.Broadcast()
}

// fetch downloads all parts, in order, some at a time.
func (f *flight) fetch(ctx context.Context, s *Server) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	next := make(chan int)
	errs := make(chan error, parallel)
	for i := 0; i < parallel; i++ {
		go func() {
			for n := range next {
				if err := f.part(ctx, s, n); err != nil {
					cancel()
					errs <- err
					return
				}
			}
			errs <- nil
		}()
	}
feed:
	for n := 0; n < f.parts; n++ {
		select {
		case next <- n:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	var first error
	for i := 0; i < parallel; i++ {
		// The one that failed says why; the others were only stopped.
		if err := <-errs; err != nil && (first == nil || errors.Is(first, context.Canceled)) {
			first = err
		}
	}
	if first == nil {
		first = ctx.Err()
	}
	return first
}

func (f *flight) part(ctx context.Context, s *Server, n int) error {
	start := int64(n) * partSize
	end := min(start+partSize, f.e.size)
	var err error
	for try := 0; try < partTries; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(try) * 300 * time.Millisecond):
			}
		}
		f.mu.Lock()
		at := start + f.done[n]
		f.mu.Unlock()
		if at == end {
			return nil
		}
		var fatal bool
		if fatal, err = f.read(ctx, s, n, at, end); err == nil {
			return nil
		}
		if fatal || ctx.Err() != nil {
			return err
		}
	}
	return err
}

func (f *flight) read(ctx context.Context, s *Server, n int, at, end int64) (fatal bool, err error) {
	resp, err := s.get(ctx, f.e, at, end-1)
	if err != nil {
		var st statusError
		return errors.As(err, &st) && st < 500 && st != 408 && st != 429, err
	}
	defer resp.Body.Close()
	body := io.LimitReader(resp.Body, end-at)
	buf := make([]byte, copyBuffer)
	for at < end {
		m, rerr := body.Read(buf)
		if m > 0 {
			if _, err := f.file.WriteAt(buf[:m], at); err != nil {
				return true, err
			}
			at += int64(m)
			f.mu.Lock()
			f.done[n] += int64(m)
			for f.first < f.parts && int64(f.first)*partSize+f.done[f.first] == min(int64(f.first+1)*partSize, f.e.size) {
				f.first++
			}
			f.mu.Unlock()
			f.change.Broadcast()
		}
		if rerr != nil && at < end {
			if rerr == io.EOF {
				rerr = io.ErrUnexpectedEOF
			}
			return false, rerr
		}
	}
	return false, nil
}

// ready is how much of the beginning of the file is there.
func (f *flight) ready() int64 {
	if f.first == f.parts {
		return f.e.size
	}
	return int64(f.first)*partSize + f.done[f.first]
}

// copyTo sends the entry as it arrives and returns how much it sent.
func (f *flight) copyTo(ctx context.Context, w io.Writer) (int64, error) {
	stop := context.AfterFunc(ctx, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.change.Broadcast()
	})
	defer stop()
	var at int64
	buf := make([]byte, copyBuffer)
	for at < f.e.size {
		f.mu.Lock()
		for f.ready() == at && f.err == nil && ctx.Err() == nil {
			f.change.Wait()
		}
		upTo, err := f.ready(), f.err
		f.mu.Unlock()
		if ctx.Err() != nil {
			return at, ctx.Err()
		}
		if upTo == at {
			return at, err
		}
		for at < upTo {
			n, err := f.file.ReadAt(buf[:min(int64(len(buf)), upTo-at)], at)
			if n == 0 {
				return at, err
			}
			m, err := w.Write(buf[:n])
			at += int64(m)
			if err != nil {
				return at, errClient
			}
		}
	}
	return at, nil
}
