package rest

// Added in this fork of Gopeed (26 December 2026).

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/pkg/base"
	"github.com/GopeedLab/gopeed/pkg/rest/model"
)

// Switching remote access off has to shut the door on whoever is already connected.
func TestSwitchingRemoteAccessOffClosesOpenConnections(t *testing.T) {
	if _, err := Start(&model.StartConfig{NativeMode: true, Storage: model.StorageMem}); err != nil {
		t.Fatal(err)
	}
	defer Stop()
	putAPIServerConfig(t, &base.APIServerConfig{Enable: true, Network: "tcp", Address: "127.0.0.1:0", Token: "secret"})
	state, err := StartAPIServer()
	if err != nil {
		t.Fatal(err)
	}
	address := fmt.Sprintf("127.0.0.1:%d", state.RunningPort)

	const start = "GET /api/v1/info HTTP/1.1\r\nHost: localhost\r\n"
	const end = "X-Api-Token: secret\r\n\r\n"
	dial := func() net.Conn {
		conn, err := net.DialTimeout("tcp", address, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetDeadline(time.Now().Add(20 * time.Second))
		return conn
	}
	answer := func(conn net.Conn) (int, error) {
		response, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			return 0, err
		}
		defer response.Body.Close()
		_, err = io.Copy(io.Discard, response.Body)
		return response.StatusCode, err
	}

	// One that was answered and stayed open, one that has said nothing, one half way through asking.
	used, silent, halfway := dial(), dial(), dial()
	io.WriteString(used, start+end)
	if status, err := answer(used); err != nil || status != http.StatusOK {
		t.Fatalf("before switching off: status %d, err %v", status, err)
	}
	io.WriteString(halfway, start)
	time.Sleep(300 * time.Millisecond) // let the server take all three

	putAPIServerConfig(t, &base.APIServerConfig{Enable: false})
	began := time.Now()
	state, err = StopAPIServer()
	// Gopeed waits 3 s, then cuts off what is left and says that it had to.
	if err != nil && !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatal(err)
	}
	t.Logf("switching off took %v, reported: %v", time.Since(began).Round(time.Millisecond), err)
	if state.Running || state.RunningPort != 0 {
		t.Fatalf("still running: %#v", state)
	}

	for name, try := range map[string]struct {
		conn net.Conn
		send string
	}{"answered before": {used, start + end}, "silent": {silent, start + end}, "half way": {halfway, end}} {
		io.WriteString(try.conn, try.send)
		status, err := answer(try.conn)
		var netErr net.Error
		if err == nil {
			t.Errorf("%s: still answered with status %d", name, status)
		} else if errors.As(err, &netErr) && netErr.Timeout() {
			t.Errorf("%s: the connection is still open", name)
		}
	}
	if conn, err := net.DialTimeout("tcp", address, 5*time.Second); err == nil {
		conn.Close()
		t.Error("the port still accepts new connections")
	}
}
