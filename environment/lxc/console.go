// SPDX-License-Identifier: AGPL-3.0-or-later

package lxc

// The server console, over PVE's terminal proxy. termproxy starts a proxy for
// the container console on the node and returns a one-time ticket, and
// vncwebsocket joins it. The protocol is the one PVE's own xterm.js client
// speaks:
//
//   - first message "<user>:<ticket>\n", which the proxy answers with "OK";
//   - input  "0:<UTF-8 byte length>:<data>";
//   - resize "1:<cols>:<rows>:";
//   - ping   "2".
//
// Output arrives as raw terminal bytes. Unproven against a live node: which
// console the proxy attaches to (and so whether the game's output shows on it)
// depends on the container's console mode.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apex/log"
	"github.com/gorilla/websocket"

	"github.com/pelican/wings/environment"
	"github.com/pelican/wings/system"
)

const (
	consoleWriteTimeout = 10 * time.Second
	consolePingInterval = 30 * time.Second
	// consoleReattachLimit is how many times in a row a console that drops while
	// the container keeps running is reattached before giving up.
	consoleReattachLimit = 3
	consoleReattachDelay = 2 * time.Second
	// consoleStableAfter is how long a console must stay up for a later drop to
	// count as a fresh one rather than another failure in a row.
	consoleStableAfter = time.Minute
)

var (
	// ErrConsoleNotAttached is returned when a command is sent to a server whose
	// console is not attached.
	ErrConsoleNotAttached = errors.New("lxc: console is not attached")
	// ErrCommandControlCharacters is returned when a command contains control
	// characters, which the console's terminal would act on (^C signals the
	// process) instead of passing them through. Mirrors the Docker environment.
	ErrCommandControlCharacters = errors.New("lxc: command contains control characters")
)

// termproxyTicket is the termproxy response: the proxy's port on the node and
// the one-time ticket for joining it.
type termproxyTicket struct {
	Port   json.Number `json:"port"`
	Ticket string      `json:"ticket"`
	User   string      `json:"user"`
}

// Termproxy starts a terminal proxy for the container's console.
func (c *PVEClient) Termproxy(ctx context.Context, node string, vmid int) (termproxyTicket, error) {
	data, err := c.do(ctx, http.MethodPost, fmt.Sprintf("/nodes/%s/lxc/%d/termproxy", node, vmid), url.Values{})
	if err != nil {
		return termproxyTicket{}, err
	}
	var wrap struct {
		Data termproxyTicket `json:"data"`
	}
	if err := json.Unmarshal(data, &wrap); err != nil {
		return termproxyTicket{}, fmt.Errorf("decode termproxy response: %w", err)
	}
	if wrap.Data.Port == "" || wrap.Data.Ticket == "" || wrap.Data.User == "" {
		return termproxyTicket{}, errors.New("termproxy response is missing port, ticket or user")
	}
	return wrap.Data, nil
}

// consoleURL is the vncwebsocket URL for a termproxy ticket.
func (c *PVEClient) consoleURL(node string, vmid int, t termproxyTicket) (string, error) {
	u, err := url.Parse(c.endpoint + apiBasePath + fmt.Sprintf("/nodes/%s/lxc/%d/vncwebsocket", node, vmid))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	u.RawQuery = url.Values{"port": {t.Port.String()}, "vncticket": {t.Ticket}}.Encode()
	return u.String(), nil
}

// dialConsole joins the terminal proxy for t and completes its login.
func (c *PVEClient) dialConsole(ctx context.Context, node string, vmid int, t termproxyTicket) (*websocket.Conn, error) {
	target, err := c.consoleURL(node, vmid, t)
	if err != nil {
		return nil, err
	}
	d := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		TLSClientConfig:  c.tlsConfig,
		HandshakeTimeout: defaultPVETimeout,
	}
	conn, resp, err := d.DialContext(ctx, target, http.Header{"Authorization": {"PVEAPIToken=" + c.token}})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		// The URL carries the ticket: a refused handshake reports only its
		// status, and gorilla's dial errors do not include the URL.
		if resp != nil {
			return nil, fmt.Errorf("join console proxy: %s", resp.Status)
		}
		return nil, fmt.Errorf("join console proxy: %w", err)
	}
	if err := consoleLogin(conn, t); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// consoleLogin sends the ticket and waits for the proxy's "OK".
func consoleLogin(conn *websocket.Conn, t termproxyTicket) error {
	_ = conn.SetWriteDeadline(time.Now().Add(consoleWriteTimeout))
	if err := conn.WriteMessage(websocket.TextMessage, []byte(t.User+":"+t.Ticket+"\n")); err != nil {
		return fmt.Errorf("console login: %w", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(consoleWriteTimeout))
	_, msg, err := conn.ReadMessage()
	if err != nil {
		return fmt.Errorf("console login: %w", err)
	}
	if !strings.HasPrefix(string(msg), "OK") {
		return errors.New("console login refused by the terminal proxy")
	}
	_ = conn.SetWriteDeadline(time.Time{})
	_ = conn.SetReadDeadline(time.Time{})
	return nil
}

// consoleInput frames data as terminal input.
func consoleInput(data string) string {
	return "0:" + strconv.Itoa(len(data)) + ":" + data
}

// console is an attached terminal proxy connection.
type console struct {
	conn *websocket.Conn
	wmu  sync.Mutex
}

func (c *console) write(msg string) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(consoleWriteTimeout))
	return c.conn.WriteMessage(websocket.TextMessage, []byte(msg))
}

// Attach joins the container console and streams its output to the log
// callback until the console closes. It returns once the console is joined.
func (e *Environment) Attach(ctx context.Context) error {
	e.consoleMu.Lock()
	defer e.consoleMu.Unlock()
	if e.console != nil {
		return nil
	}
	t, err := e.power.Termproxy(ctx, e.node, e.vmid)
	if err != nil {
		return fmt.Errorf("lxc: start console proxy: %w", err)
	}
	conn, err := e.power.dialConsole(ctx, e.node, e.vmid, t)
	if err != nil {
		return fmt.Errorf("lxc: %w", err)
	}
	c := &console{conn: conn}
	e.console = c
	go e.streamConsole(c)
	return nil
}

// IsAttached reports whether the console is attached.
func (e *Environment) IsAttached() bool {
	e.consoleMu.Lock()
	defer e.consoleMu.Unlock()
	return e.console != nil
}

// streamConsole feeds console output to the log callback until the console
// closes, then reattaches or marks the server offline.
func (e *Environment) streamConsole(c *console) {
	started := time.Now()
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(consolePingInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if err := c.write("2"); err != nil {
					_ = c.conn.Close()
					return
				}
			}
		}
	}()

	pr, pw := io.Pipe()
	go func() {
		for {
			_, data, err := c.conn.ReadMessage()
			if err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			if _, err := pw.Write(data); err != nil {
				return
			}
		}
	}()
	err := system.ScanReader(pr, func(line []byte) {
		e.logCallbackMx.Lock()
		defer e.logCallbackMx.Unlock()
		if e.logCallback != nil {
			e.logCallback(line)
		}
	})
	close(stop)
	_ = pr.Close()
	_ = c.conn.Close()
	if err != nil && !errors.Is(err, io.EOF) && !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
		e.log().WithField("error", err).Debug("console stream ended")
	}

	e.consoleMu.Lock()
	if e.console == c {
		e.console = nil
	}
	e.consoleMu.Unlock()
	e.consoleClosed(time.Since(started))
}

// consoleClosed handles a console that has closed. A stopped container marks
// the server offline, which is how a crash is noticed. A container that is still
// running gets its console back, up to consoleReattachLimit times in a row;
// past that the server keeps running without a console rather than being
// stopped.
func (e *Environment) consoleClosed(lasted time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultPVETimeout)
	defer cancel()
	st, err := e.power.Status(ctx, e.node, e.vmid)
	switch {
	case IsContainerNotFound(err) || (err == nil && !st.Running()):
		e.consoleMu.Lock()
		e.consoleFailures = 0
		e.consoleMu.Unlock()
		e.SetState(environment.ProcessOfflineState)
		return
	case err != nil:
		e.log().WithField("error", err).Warn("console closed and the container status is unknown")
		return
	}

	e.consoleMu.Lock()
	if lasted >= consoleStableAfter {
		e.consoleFailures = 0
	}
	e.consoleFailures++
	n := e.consoleFailures
	e.consoleMu.Unlock()
	if n > consoleReattachLimit {
		e.log().Error("console keeps closing while the container runs; leaving it detached")
		return
	}
	time.Sleep(consoleReattachDelay)
	e.log().Warn("console closed while the container runs, attaching again")
	if err := e.Attach(ctx); err != nil {
		e.log().WithField("error", err).Error("failed to attach to the console of a running container")
	}
}

// SendCommand types a command into the container console.
func (e *Environment) SendCommand(cmd string) error {
	if strings.ContainsFunc(cmd, func(r rune) bool {
		return (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0x7f
	}) {
		return ErrCommandControlCharacters
	}
	e.consoleMu.Lock()
	c := e.console
	e.consoleMu.Unlock()
	if c == nil {
		return ErrConsoleNotAttached
	}
	// The console is a terminal: Enter is a carriage return.
	return c.write(consoleInput(strings.TrimRight(cmd, "\r\n") + "\r"))
}

func (e *Environment) log() *log.Entry {
	return log.WithField("environment", EnvironmentType).WithField("server", e.id)
}
