//go:build windows

package door

// Added in this fork of Gopeed (27 December 2026): the named pipe itself.
//
// All its instances are made at the start and there can never be more. So no other program can
// add one of its own and answer in our place, and if any cannot be made the name is not ours.

import (
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	pipePrefix = `\\.\pipe\gopeed_custom_tether_`
	callers    = 8 // at the same time
	pipeBuffer = 64 << 10
)

// PipeName is the name for the user this program runs as.
func PipeName() (string, error) {
	sid, err := userSID()
	return pipePrefix + sid, err
}

func userSID() (string, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	return user.User.Sid.String(), nil
}

// pipe is one place for a caller. Windows writes into over, moved and in while a call is
// under way, so they are part of it and stay where they are.
type pipe struct {
	handle windows.Handle
	stop   windows.Handle // the door closes; shared by all
	kick   windows.Handle // this caller has to make room
	over   windows.Overlapped
	moved  uint32
	in     []byte
	out    []byte

	server *server
	// Guarded by the lock of the server.
	taken   bool
	working bool
	heard   time.Time
}

type server struct {
	stop    windows.Handle
	closing chan struct{}
	all     sync.WaitGroup
	lock    sync.Mutex
	pipes   []*pipe
}

// listen opens the pipe for this user only, on this computer only.
func (door *Door) listen(name string, limits patience) (closer, error) {
	sid, err := userSID()
	if err != nil {
		return nil, err
	}
	// Protected; nobody over the network, and everything for this user. Others: nothing.
	rights, err := windows.SecurityDescriptorFromString("D:P(D;;GA;;;NU)(A;;GA;;;" + sid + ")")
	if err != nil {
		return nil, err
	}
	security := &windows.SecurityAttributes{SecurityDescriptor: rights}
	security.Length = uint32(unsafe.Sizeof(*security))
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	s := &server{closing: make(chan struct{})}
	if s.stop, err = newEvent(); err != nil {
		return nil, err
	}
	for i := 0; i < callers; i++ {
		p, err := s.add(path, security, i == 0)
		if err != nil {
			for _, made := range s.pipes {
				made.release()
			}
			windows.CloseHandle(s.stop)
			return nil, err
		}
		s.pipes = append(s.pipes, p)
	}
	for _, p := range s.pipes {
		s.all.Add(1)
		go door.serve(s, p, limits)
	}
	return s, nil
}

func newEvent() (windows.Handle, error) {
	return windows.CreateEvent(nil, 1, 0, nil) // reset by hand, off at first
}

func (s *server) add(path *uint16, security *windows.SecurityAttributes, first bool) (*pipe, error) {
	p := &pipe{server: s, stop: s.stop, in: make([]byte, pipeBuffer)}
	var err error
	if p.over.HEvent, err = newEvent(); err != nil {
		return nil, err
	}
	if p.kick, err = newEvent(); err != nil {
		windows.CloseHandle(p.over.HEvent)
		return nil, err
	}
	flags := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		flags |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE // fails if the name is taken
	}
	p.handle, err = windows.CreateNamedPipe(path, flags,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		callers, pipeBuffer, pipeBuffer, 0, security)
	runtime.KeepAlive(security)
	if err != nil {
		windows.CloseHandle(p.over.HEvent)
		windows.CloseHandle(p.kick)
		return nil, err
	}
	return p, nil
}

// release closes without disconnecting, so that a caller can still read what was written.
func (p *pipe) release() {
	windows.CloseHandle(p.handle)
	windows.CloseHandle(p.over.HEvent)
	windows.CloseHandle(p.kick)
}

// close ends all talks. An action that is still going on is not waited for.
func (s *server) close() {
	close(s.closing)
	windows.SetEvent(s.stop)
	s.all.Wait()
	windows.CloseHandle(s.stop)
}

func (s *server) stopped() bool {
	select {
	case <-s.closing:
		return true
	default:
		return false
	}
}

func (door *Door) serve(s *server, p *pipe, limits patience) {
	defer s.all.Done()
	defer p.release()
	for !s.stopped() {
		if err := p.connect(); err != nil {
			windows.DisconnectNamedPipe(p.handle)
			// Usually the caller was gone again at once. If not, do not spin.
			windows.WaitForSingleObject(s.stop, 50)
			continue
		}
		s.arrived(p)
		door.talk(p, limits, s.closing)
		s.left(p)
		if s.stopped() {
			return
		}
		windows.DisconnectNamedPipe(p.handle)
	}
}

// arrived takes note of a caller. If that was the last free place, the caller who has been
// silent the longest is cut off, so that there is always room for another.
func (s *server) arrived(p *pipe) {
	s.lock.Lock()
	defer s.lock.Unlock()
	windows.ResetEvent(p.kick)
	p.taken, p.working, p.heard = true, false, time.Now()
	var silent *pipe
	for _, other := range s.pipes {
		if !other.taken {
			return
		}
		if other != p && !other.working && (silent == nil || other.heard.Before(silent.heard)) {
			silent = other
		}
	}
	if silent != nil {
		windows.SetEvent(silent.kick)
	}
}

func (s *server) left(p *pipe) {
	s.lock.Lock()
	defer s.lock.Unlock()
	p.taken = false
}

func (p *pipe) busy(working bool) {
	p.server.lock.Lock()
	defer p.server.lock.Unlock()
	p.working, p.heard = working, time.Now()
}

func (p *pipe) connect() error {
	err := windows.ConnectNamedPipe(p.handle, &p.over)
	if err == windows.ERROR_PIPE_CONNECTED {
		return nil // it was faster than we were
	}
	return p.finish(err, 0, false)
}

func (p *pipe) read(limit time.Duration) ([]byte, error) {
	err := windows.ReadFile(p.handle, p.in, &p.moved, &p.over)
	if err := p.finish(err, limit, true); err != nil {
		return nil, err
	}
	return p.in[:p.moved], nil
}

func (p *pipe) write(data []byte, limit time.Duration) error {
	p.out = data
	defer func() { p.out = nil }()
	end := time.Now().Add(limit)
	for len(p.out) > 0 {
		// In pieces: one that fits is taken at once, also from a caller who reads late.
		piece := p.out[:min(len(p.out), pipeBuffer/2)]
		err := windows.WriteFile(p.handle, piece, &p.moved, &p.over)
		if err := p.finish(err, max(time.Millisecond, time.Until(end)), false); err != nil {
			return err
		}
		p.out = p.out[p.moved:]
	}
	return nil
}

// finish waits until a call that was begun is over: at most limit (0 is for ever), and not
// any longer once the door closes or this caller has to make room. After it returns Windows
// does not touch the memory of the call any more. p.moved holds how many bytes were moved.
func (p *pipe) finish(begun error, limit time.Duration, canKick bool) error {
	if begun != nil && begun != windows.ERROR_IO_PENDING {
		return begun
	}
	if begun == windows.ERROR_IO_PENDING {
		wait := uint32(windows.INFINITE)
		if limit > 0 {
			wait = uint32(max(1, limit.Milliseconds()))
		}
		events := []windows.Handle{p.over.HEvent, p.stop}
		if canKick {
			events = append(events, p.kick)
		}
		which, err := windows.WaitForMultipleObjects(events, false, wait)
		if err != nil || which != windows.WAIT_OBJECT_0 {
			windows.CancelIoEx(p.handle, &p.over)
			windows.GetOverlappedResult(p.handle, &p.over, &p.moved, true)
			return errOver
		}
	}
	return windows.GetOverlappedResult(p.handle, &p.over, &p.moved, true)
}
