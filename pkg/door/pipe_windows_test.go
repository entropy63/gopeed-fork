//go:build windows

package door

// Added in this fork of Gopeed (27 December 2026).

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/download"
	"golang.org/x/sys/windows"
)

// The tests have pipes of their own, so they never meet a Gopeed that is running.
func testPipe() string { return pipePrefix + "test_" + randomID() }

func openDoor(t *testing.T, door *Door, limits patience) (string, closer) {
	t.Helper()
	name := testPipe()
	open, err := door.listen(name, limits)
	if err != nil {
		t.Fatal(err)
	}
	return name, open
}

// tryDial connects the way the document tells Tether to.
func tryDial(name string) (*os.File, error) {
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), name), nil
}

func dial(t *testing.T, name string) *os.File {
	t.Helper()
	var err error
	for start := time.Now(); time.Since(start) < 10*time.Second; time.Sleep(10 * time.Millisecond) {
		var file *os.File
		if file, err = tryDial(name); err == nil {
			t.Cleanup(func() { file.Close() })
			return file
		}
	}
	t.Fatalf("no way in: %v", err)
	return nil
}

func say(t *testing.T, to io.Writer, text string) {
	t.Helper()
	if _, err := io.WriteString(to, text); err != nil {
		t.Fatal(err)
	}
}

// hear reads one answer, or fails after ten seconds.
func hear(t *testing.T, from *bufio.Reader) reply {
	t.Helper()
	line, err := within10(t, func() ([]byte, error) { return from.ReadBytes('\n') })
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	return read(t, line)
}

func within10[T any](t *testing.T, run func() (T, error)) (T, error) {
	t.Helper()
	type outcome struct {
		value T
		err   error
	}
	over := make(chan outcome, 1)
	go func() {
		value, err := run()
		over <- outcome{value, err}
	}()
	select {
	case out := <-over:
		return out.value, out.err
	case <-time.After(10 * time.Second):
		t.Fatal("it takes longer than ten seconds")
		panic("not reached")
	}
}

// wantCut waits until the other side ends the talk.
func wantCut(t *testing.T, from io.Reader) {
	t.Helper()
	if _, err := within10(t, func() (int64, error) {
		n, err := io.Copy(io.Discard, from)
		if errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED) {
			err = nil
		}
		return n, err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDoorPipeAnswers(t *testing.T) {
	door, _ := testDoor(t, seed("one", t.TempDir(), "فيلم.mkv", base.DownloadStatusPause, 0))
	name, open := openDoor(t, door, usualPatience)
	defer open.close()

	first, second := dial(t, name), dial(t, name) // two phones at once
	a, b := bufio.NewReader(first), bufio.NewReader(second)
	say(t, first, `{"do":"li`)
	say(t, second, `{"do":"list","n":2}`+"\n")
	if got := hear(t, b); !got.OK || got.N != 2 || got.Rows[0].Name != "فيلم.mkv" {
		t.Fatalf("%+v", got)
	}
	say(t, first, `st","n":1}`+"\r\n"+`{"do":"pause","n":3,"id":"one"}`+"\n"+`nonsense`+"\n")
	if got := hear(t, a); !got.OK || got.N != 1 || len(got.Rows) != 1 {
		t.Fatalf("%+v", got)
	}
	if got := hear(t, a); !got.OK || got.N != 3 {
		t.Fatalf("%+v", got)
	}
	if got := hear(t, a); got.Code != codeBadRequest {
		t.Fatalf("%+v", got)
	}

	var process uint32
	if err := windows.GetNamedPipeServerProcessId(windows.Handle(first.Fd()), &process); err != nil || int(process) != os.Getpid() {
		t.Fatalf("process %d, %v", process, err)
	}
}

func TestDoorPipeIsForThisUserOnly(t *testing.T) {
	door, _ := testDoor(t)
	name, open := openDoor(t, door, usualPatience)
	defer open.close()
	sid, err := userSID()
	if err != nil {
		t.Fatal(err)
	}
	caller := dial(t, name)
	rights, err := windows.GetSecurityInfo(windows.Handle(caller.Fd()), windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	// Windows writes some users in short, so what is expected goes the same way.
	want, err := windows.SecurityDescriptorFromString("D:P(D;;FA;;;NU)(A;;FA;;;" + sid + ")")
	if err != nil {
		t.Fatal(err)
	}
	if rights.String() != want.String() {
		// Without the user: the log is public.
		t.Fatalf("unexpected rights: %s", strings.ReplaceAll(rights.String(), sid, "<user>"))
	}
	if real, err := PipeName(); err != nil || real != pipePrefix+sid {
		t.Fatalf("wrong name, %v", err)
	}
}

func TestDoorPipeRefusesOtherComputers(t *testing.T) {
	door, _ := testDoor(t)
	name, open := openDoor(t, door, usualPatience)
	defer open.close()
	over := strings.Replace(name, `\\.\`, `\\127.0.0.1\`, 1)
	if file, err := within10(t, func() (*os.File, error) { return tryDial(over) }); err == nil {
		file.Close()
		t.Fatal("it came in over the network")
	}
}

func TestDoorPipeNameHasOneOwner(t *testing.T) {
	door, _ := testDoor(t)
	name, open := openDoor(t, door, usualPatience)
	defer open.close()
	if second, err := door.listen(name, usualPatience); err == nil {
		second.close()
		t.Fatal("two owners of one name")
	}
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	for _, instances := range []uint32{1, callers, windows.PIPE_UNLIMITED_INSTANCES} {
		handle, err := windows.CreateNamedPipe(path, windows.PIPE_ACCESS_DUPLEX, windows.PIPE_TYPE_BYTE, instances, 512, 512, 0, nil)
		if err == nil {
			windows.CloseHandle(handle)
			t.Fatal("somebody else could answer in our place")
		}
	}
	// Taken before we came: then there is no door at all.
	taken := testPipe()
	if path, err = windows.UTF16PtrFromString(taken); err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateNamedPipe(path, windows.PIPE_ACCESS_DUPLEX, windows.PIPE_TYPE_BYTE,
		windows.PIPE_UNLIMITED_INSTANCES, 512, 512, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	if ours, err := door.listen(taken, usualPatience); err == nil {
		ours.close()
		t.Fatal("opened beside a stranger's pipe")
	}
}

func TestDoorSilentCallersMakeRoom(t *testing.T) {
	door, _ := testDoor(t)
	name, open := openDoor(t, door, usualPatience)
	defer open.close()
	oldest := dial(t, name)
	time.Sleep(100 * time.Millisecond) // so that it is the oldest for the door as well
	for range callers - 1 {
		dial(t, name)
	}
	wantCut(t, oldest)
	caller := dial(t, name)
	say(t, caller, `{"do":"list","n":9}`+"\n")
	if got := hear(t, bufio.NewReader(caller)); got.N != 9 {
		t.Fatalf("%+v", got)
	}
}

func TestDoorSlowCallersAreCutOff(t *testing.T) {
	dir := t.TempDir()
	var tasks []*download.Task
	for i := range 200 {
		tasks = append(tasks, seed(fmt.Sprint("p", i), dir, strings.Repeat("ب", 400), base.DownloadStatusPause, i))
	}
	door, _ := testDoor(t, tasks...)
	for kind, c := range map[string]struct {
		says string
		cut  func(*testing.T, *os.File)
	}{
		"half a question": {`{"do":`, func(t *testing.T, slow *os.File) { wantCut(t, slow) }},
		"silent":          {"", func(t *testing.T, slow *os.File) { wantCut(t, slow) }},
		// The answer is larger than the pipe holds, and never read.
		"deaf": {`{"do":"list"}` + "\n", func(t *testing.T, slow *os.File) {
			for start := time.Now(); time.Since(start) < 10*time.Second; time.Sleep(50 * time.Millisecond) {
				if _, err := slow.Write([]byte("\n")); err != nil {
					return
				}
			}
			t.Fatal("it is still connected")
		}},
	} {
		t.Run(kind, func(t *testing.T) {
			name, open := openDoor(t, door, patience{
				silent: time.Second, half: 300 * time.Millisecond, write: 300 * time.Millisecond, leave: 300 * time.Millisecond,
			})
			defer open.close()
			slow := dial(t, name)
			if c.says != "" {
				say(t, slow, c.says)
			}
			caller := dial(t, name)
			reader := bufio.NewReader(caller)
			for i := range 10 {
				say(t, caller, fmt.Sprintf(`{"do":"list","n":%d}`+"\n", i))
				if got := hear(t, reader); got.N != int64(i) || len(got.Rows) != 200 {
					t.Fatalf("%d: %d rows", got.N, len(got.Rows))
				}
				time.Sleep(50 * time.Millisecond)
			}
			c.cut(t, slow)
		})
	}
}

// Few places, because each costs a waiting thread: three callers talk side by side, and the
// fourth takes the place of the one who has been silent the longest.
func TestDoorHasFewPlaces(t *testing.T) {
	door, _ := testDoor(t)
	name, open := openDoor(t, door, usualPatience)
	defer open.close()
	if n := len(open.(*server).pipes); n != 4 {
		t.Fatalf("%d places", n)
	}
	var files []*os.File
	var readers []*bufio.Reader
	talk := func(i int) {
		t.Helper()
		say(t, files[i], fmt.Sprintf(`{"do":"list","n":%d}`+"\n", i))
		if got := hear(t, readers[i]); got.N != int64(i) {
			t.Fatalf("%+v", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for i := range 4 {
		if i == 3 { // all three are still there, and the second is now the most silent
			talk(1)
			talk(0)
			talk(2)
		}
		files = append(files, dial(t, name))
		readers = append(readers, bufio.NewReader(files[i]))
		talk(i)
	}
	wantCut(t, readers[1])
	talk(0)
	talk(2)
	talk(3)
}

func TestDoorQuestionThatIsTooLarge(t *testing.T) {
	door, _ := testDoor(t)
	name, open := openDoor(t, door, usualPatience)
	defer open.close()
	caller := dial(t, name)
	// The largest torrent fits.
	say(t, caller, `{"do":"look","n":1,"torrent":"`+strings.Repeat("A", maxTorrent/3*4)+`"}`+"\n")
	reader := bufio.NewReader(caller)
	if got := hear(t, reader); got.N != 1 || got.Code != codeBadTorrent {
		t.Fatalf("%+v", got)
	}
	if _, err := caller.Write(bytes.Repeat([]byte("a"), maxLine+1)); err != nil {
		t.Fatal(err)
	}
	if got := hear(t, reader); got.Code != codeTooLarge || got.N != 0 {
		t.Fatalf("%+v", got)
	}
	wantCut(t, reader)
}

func TestDoorAnswerIsReadAfterThePipeCloses(t *testing.T) {
	door, _ := testDoor(t)
	name, open := openDoor(t, door, usualPatience)
	caller := dial(t, name)
	say(t, caller, `{"do":"list","n":5}`+"\n")
	time.Sleep(500 * time.Millisecond)
	start := time.Now()
	open.close()
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("closing took %v", took)
	}
	reader := bufio.NewReader(caller)
	if got := hear(t, reader); got.N != 5 || !got.OK {
		t.Fatalf("%+v", got)
	}
	wantCut(t, reader)
	if _, err := tryDial(name); err == nil {
		t.Fatal("the pipe is still there")
	}
}

func TestDoorSwitchedOffWhileInUse(t *testing.T) {
	door, _ := testDoor(t)
	name := testPipe()
	stop := door.keep(name, usualPatience)
	set := func(on bool) {
		t.Helper()
		cfg, err := door.engine.GetConfig()
		if err != nil {
			t.Fatal(err)
		}
		cfg.TetherDoor = &on
		if err := door.engine.PutConfig(cfg); err != nil {
			t.Fatal(err)
		}
	}
	gone := func() {
		t.Helper()
		for start := time.Now(); time.Since(start) < 5*time.Second; time.Sleep(20 * time.Millisecond) {
			file, err := tryDial(name)
			if err == nil {
				file.Close()
			} else if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
				return
			}
		}
		t.Fatal("the pipe is still there")
	}

	caller := dial(t, name) // it is on unless switched off
	say(t, caller, `{"do":"look","link":`+quoted(magnet(200))+`}`+"\n")
	reader := bufio.NewReader(caller)
	if got := hear(t, reader); !got.OK {
		t.Fatalf("%+v", got)
	}
	set(false)
	wantCut(t, reader)
	gone()
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		door.looks.lock.Lock()
		left := len(door.looks.open)
		door.looks.lock.Unlock()
		if left == 0 {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("it goes on looking behind a closed door")
		}
	}

	set(true)
	caller = dial(t, name)
	say(t, caller, `{"do":"list","n":2}`+"\n")
	if got := hear(t, bufio.NewReader(caller)); !got.OK || got.N != 2 {
		t.Fatalf("%+v", got)
	}
	stop()
	gone()
}
