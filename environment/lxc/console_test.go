// SPDX-License-Identifier: AGPL-3.0-or-later

package lxc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/pelican/wings/environment"
)

func TestTermproxyTicketDecode(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`{"data":{"port":5900,"ticket":"T","user":"u@pam!tok","upid":"x"}}`,
		`{"data":{"port":"5900","ticket":"T","user":"u@pam!tok"}}`,
	} {
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/api2/json/nodes/n1/lxc/1/termproxy" {
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			}
			_, _ = fmt.Fprint(w, body)
		})
		tk, err := c.Termproxy(context.Background(), "n1", 1)
		if err != nil {
			t.Fatalf("Termproxy(%s): %v", body, err)
		}
		if tk.Port.String() != "5900" || tk.Ticket != "T" || tk.User != "u@pam!tok" {
			t.Errorf("ticket = %+v", tk)
		}
	}
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"data":{"port":5900}}`)
	})
	if _, err := c.Termproxy(context.Background(), "n1", 1); err == nil {
		t.Error("want an error for a response without a ticket")
	}
}

func TestConsoleInput(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"say hi\r": "0:7:say hi\r",
		"é":        "0:2:é", // length is in UTF-8 bytes
		"":         "0:0:",
	}
	for in, want := range cases {
		if got := consoleInput(in); got != want {
			t.Errorf("consoleInput(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestConsoleURL(t *testing.T) {
	t.Parallel()
	c, err := NewPVEClient(PVEClientConfig{Endpoint: "https://pve.example:8006", APIToken: testToken})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.consoleURL("n1", 7, termproxyTicket{Port: json.Number("5901"), Ticket: "PVEVNC:a+b/c"})
	if err != nil {
		t.Fatal(err)
	}
	want := "wss://pve.example:8006/api2/json/nodes/n1/lxc/7/vncwebsocket?port=5901&vncticket=PVEVNC%3Aa%2Bb%2Fc"
	if got != want {
		t.Errorf("consoleURL = %q, want %q", got, want)
	}
}

// fakeConsole is a PVE node serving termproxy, vncwebsocket and status/current.
type fakeConsole struct {
	t       *testing.T
	refuse  bool
	input   chan string
	release chan struct{} // closed to make the proxy hang up
	stopped chan struct{} // closed once the proxy has hung up
}

func (f *fakeConsole) handler(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/termproxy"):
		_, _ = fmt.Fprint(w, `{"data":{"port":5900,"ticket":"TICKET","user":"penguin@pam!wings"}}`)
	case strings.HasSuffix(r.URL.Path, "/vncwebsocket"):
		if r.Header.Get("Authorization") != "PVEAPIToken="+testToken {
			f.t.Errorf("vncwebsocket Authorization = %q", r.Header.Get("Authorization"))
		}
		if r.URL.Query().Get("port") != "5900" || r.URL.Query().Get("vncticket") != "TICKET" {
			f.t.Errorf("vncwebsocket query = %q", r.URL.RawQuery)
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			f.t.Errorf("upgrade: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, login, err := conn.ReadMessage()
		if err != nil || string(login) != "penguin@pam!wings:TICKET\n" {
			f.t.Errorf("login = %q, %v", login, err)
			return
		}
		if f.refuse {
			_ = conn.WriteMessage(websocket.TextMessage, []byte("NO"))
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte("OK"))
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte("hello\nwor"))
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte("ld\n"))
		go func() {
			for {
				_, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				f.input <- string(msg)
			}
		}()
		<-f.release
		close(f.stopped)
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	default: // status/current: running until the proxy has hung up
		status := StatusRunning
		select {
		case <-f.stopped:
			status = StatusStopped
		default:
		}
		_, _ = fmt.Fprintf(w, `{"data":{"status":%q,"vmid":1}}`, status)
	}
}

func TestConsoleAttachStreamsAndSends(t *testing.T) {
	t.Parallel()
	f := &fakeConsole{t: t, input: make(chan string, 4), release: make(chan struct{}), stopped: make(chan struct{})}
	e := testEnv(t, newTestClient(t, f.handler))
	e.SetState(environment.ProcessRunningState)
	lines := make(chan string, 4)
	e.SetLogCallback(func(b []byte) { lines <- string(b) })

	if err := e.Attach(context.Background()); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if !e.IsAttached() {
		t.Fatal("IsAttached = false after Attach")
	}
	if err := e.Attach(context.Background()); err != nil {
		t.Fatalf("second Attach: %v", err)
	}
	for _, want := range []string{"hello", "world"} {
		select {
		case got := <-lines:
			if got != want {
				t.Errorf("console line = %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no console line %q", want)
		}
	}

	if err := e.SendCommand("say hi\n"); err != nil {
		t.Fatalf("SendCommand: %v", err)
	}
	select {
	case got := <-f.input:
		if got != "0:7:say hi\r" {
			t.Errorf("console input = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no console input")
	}

	// The container stops: the proxy hangs up and the server goes offline.
	close(f.release)
	deadline := time.Now().Add(5 * time.Second)
	for e.State() != environment.ProcessOfflineState {
		if time.Now().After(deadline) {
			t.Fatalf("state after the console closed = %q, want offline", e.State())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if e.IsAttached() {
		t.Error("IsAttached = true after the console closed")
	}
	if err := e.SendCommand("say bye"); !errors.Is(err, ErrConsoleNotAttached) {
		t.Errorf("SendCommand after close = %v, want ErrConsoleNotAttached", err)
	}
}

func TestConsoleLoginRefused(t *testing.T) {
	t.Parallel()
	f := &fakeConsole{t: t, refuse: true}
	e := testEnv(t, newTestClient(t, f.handler))
	if err := e.Attach(context.Background()); err == nil {
		t.Fatal("Attach succeeded against a proxy that refused the login")
	}
	if e.IsAttached() {
		t.Error("IsAttached = true after a refused login")
	}
}

func TestSendCommandControlCharacters(t *testing.T) {
	t.Parallel()
	e := testEnv(t, &PVEClient{})
	for _, cmd := range []string{"stop\x03", "\x1b[A", "x\x7f"} {
		if err := e.SendCommand(cmd); !errors.Is(err, ErrCommandControlCharacters) {
			t.Errorf("SendCommand(%q) = %v, want ErrCommandControlCharacters", cmd, err)
		}
	}
}
