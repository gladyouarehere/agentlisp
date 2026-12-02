package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"agentlisp/internal/proto"
)

// One real Unix connection. Report server errors in the test goroutine and
// bound even a broken client's run, so regressions never hang the test suite.
func serve(t *testing.T, run func(*net.UnixConn, *bufio.Reader) error) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		c, err := ln.AcceptUnix()
		if err == nil {
			defer c.Close()
			c.SetDeadline(time.Now().Add(5 * time.Second))
			err = run(c, bufio.NewReader(c))
		}
		done <- err
	}()
	t.Cleanup(func() {
		ln.Close()
		if err := <-done; err != nil {
			t.Errorf("mock peer: %v", err)
		}
	})
	return path
}

func dial(t *testing.T, path string) *Conn {
	t.Helper()
	c, err := Dial(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func readReq(r *bufio.Reader) (req proto.Request, err error) {
	line, err := r.ReadBytes('\n')
	if err != nil {
		return req, err
	}
	if err = json.Unmarshal(line, &req); err == nil && (req.V != 1 || req.ID == "" || req.Op == "") {
		err = errors.New("bad request envelope")
	}
	return req, err
}

func reply(c net.Conn, id string) error {
	return json.NewEncoder(c).Encode(proto.Response{V: 1, ID: id, OK: true, Result: json.RawMessage(`{"pong":true}`)})
}

func checkErr(t *testing.T, err error, code string, exit int, cause error) {
	t.Helper()
	var ce *ClientError
	if !errors.As(err, &ce) || ce.Code != code || ce.ExitCode != exit {
		t.Fatalf("got %v, want ClientError{%q,%d}", err, code, exit)
	}
	if cause != nil && !errors.Is(err, cause) {
		t.Fatalf("%v does not wrap %v", err, cause)
	}
}

func TestReuseAfterLocalAndRemoteErrors(t *testing.T) {
	path := serve(t, func(c *net.UnixConn, r *bufio.Reader) error {
		a, err := readReq(r)
		if err != nil {
			return err
		}
		params, ok := a.Params.(map[string]any)
		if a.Op != "eval" || !ok || params["code"] != "(/ 1 0)\n" {
			return fmt.Errorf("unexpected eval: %+v", a)
		}
		err = json.NewEncoder(c).Encode(proto.Response{V: 1, ID: a.ID, Error: &proto.RPCError{Code: proto.ErrEvalError, Message: "oops"}, Result: json.RawMessage(`{"stdout":"partial"}`)})
		if err != nil {
			return err
		}
		b, err := readReq(r)
		if err != nil {
			return err
		}
		if b.ID == a.ID || b.Op != "ping" || b.Params != nil {
			return fmt.Errorf("unexpected ping: %+v", b)
		}
		return reply(c, b.ID)
	})
	c := dial(t, path)
	ctx := context.Background()
	cycle := make(map[string]any)
	cycle["itself"] = cycle
	for _, tc := range []struct {
		p    any
		code string
	}{
		{[]string{"not", "an", "object"}, proto.ErrInvalidParams},
		{json.RawMessage(`{"broken"`), proto.ErrInvalidJSON},
		{json.RawMessage("{\"s\":\"\xff\"}"), proto.ErrInvalidJSON},
		{proto.EvalParams{Code: strings.Repeat("x", proto.MaxLineBytes+1)}, proto.ErrInvalidJSON},
		{cycle, proto.ErrInvalidJSON},
	} {
		_, err := c.Do(ctx, "never_sent", tc.p)
		checkErr(t, err, tc.code, proto.ExitUsage, nil)
	}
	r, err := c.Do(ctx, "eval", proto.EvalParams{Code: "(/ 1 0)\n"})
	if err != nil || r.OK || r.Error == nil || r.Error.Message != "oops" || string(r.Result) != `{"stdout":"partial"}` {
		t.Fatalf("remote failure not preserved: response=%+v err=%v", r, err)
	}
	r, err = c.Do(ctx, "ping", nil)
	if err != nil || !r.OK || r.Error != nil || string(r.Result) != `{"pong":true}` {
		t.Fatalf("ping: %+v, %v", r, err)
	}
}

func TestRequestBoundary(t *testing.T) {
	empty, err := requestFrame("r", "eval", proto.EvalParams{})
	if err != nil {
		t.Fatal(err)
	}
	n := proto.MaxLineBytes + 1 - len(empty) // LF is a delimiter, not payload
	code := strings.Repeat("x", n)
	atLimit, err := requestFrame("r", "eval", proto.EvalParams{Code: code})
	if err != nil || len(atLimit) != proto.MaxLineBytes+1 || atLimit[len(atLimit)-1] != '\n' {
		t.Fatalf("at limit: len=%d, %v", len(atLimit), err)
	}
	_, err = requestFrame("r", "eval", proto.EvalParams{Code: code + "x"})
	checkErr(t, err, proto.ErrInvalidJSON, proto.ExitUsage, errTooLarge)
	_, err = requestFrame("r", "eval", proto.EvalParams{Code: strings.Repeat("\n", n/2+1)}) // 2 bytes per escaped newline
	checkErr(t, err, proto.ErrInvalidJSON, proto.ExitUsage, errTooLarge)
	_, err = requestFrame("r", "x", json.RawMessage(`{"nested":`+strings.Repeat("[", 63)+"0"+strings.Repeat("]", 63)+"}"))
	checkErr(t, err, proto.ErrInvalidJSON, proto.ExitUsage, nil)
}

func TestResponseSize(t *testing.T) {
	for _, over := range []bool{false, true} {
		t.Run(fmt.Sprintf("over=%t", over), func(t *testing.T) {
			path := serve(t, func(c *net.UnixConn, r *bufio.Reader) error {
				req, err := readReq(r)
				if err != nil {
					return err
				}
				prefix := fmt.Sprintf(`{"v":1,"id":%q,"ok":true,"duration_ms":0,"result":{"x":"`, req.ID)
				suffix := `"}}`
				body := prefix + strings.Repeat("x", proto.MaxLineBytes-len(prefix)-len(suffix)) + suffix
				if over {
					// One extra byte, no LF, and leave the socket open. Detection
					// must not require another full read buffer or the deadline.
					_, err = io.WriteString(c, body+" ")
					if err == nil {
						_, err = io.Copy(io.Discard, r)
					}
				} else {
					_, err = io.WriteString(c, body+"\n")
				}
				return err
			})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			rep, err := Call(ctx, path, "ping", nil)
			if over {
				checkErr(t, err, proto.ErrInvalidJSON, proto.ExitTransport, errTooLarge)
			} else if err != nil || !rep.OK {
				t.Fatalf("at limit: %v", err)
			}
		})
	}
}

func TestDisconnectAndFraming(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		cause     error
	}{
		{"eof", "", io.EOF}, {"partial", `{"v":1}`, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := serve(t, func(c *net.UnixConn, r *bufio.Reader) error {
				if _, err := readReq(r); err != nil {
					return err
				}
				_, err := io.WriteString(c, tc.out)
				return err // close without LF
			})
			c := dial(t, path)
			_, err := c.Do(context.Background(), "eval", nil)
			checkErr(t, err, proto.ErrTargetDisconnected, proto.ExitTransport, tc.cause)
			_, err = c.Do(context.Background(), "ping", nil)
			checkErr(t, err, proto.ErrTargetDisconnected, proto.ExitTransport, net.ErrClosed)
		})
	}
	path := serve(t, func(c *net.UnixConn, r *bufio.Reader) error {
		if _, err := readReq(r); err != nil {
			return err
		}
		return reply(c, "not-our-id")
	})
	c := dial(t, path)
	_, err := c.Do(context.Background(), "ping", nil)
	checkErr(t, err, proto.ErrTransport, proto.ExitTransport, nil)
	_, err = c.Do(context.Background(), "ping", nil)
	checkErr(t, err, proto.ErrTargetDisconnected, proto.ExitTransport, net.ErrClosed)
}

func TestResponseValidation(t *testing.T) {
	const start = `{"v":1,"id":"r",`
	for _, tc := range []struct{ wire, code string }{
		{`{`, proto.ErrInvalidJSON}, {`{} {}`, proto.ErrInvalidJSON}, {`[]`, proto.ErrInvalidJSON},
		{`{"v":2,"id":"r","ok":true,"duration_ms":0,"result":{}}`, proto.ErrUnsupportedVersion},
		{start + `"duration_ms":0,"result":{}}`, proto.ErrInvalidJSON},
		{start + `"ok":true,"result":{}}`, proto.ErrInvalidJSON},
		{start + `"ok":true,"duration_ms":-1,"result":{}}`, proto.ErrInvalidJSON},
		{start + `"ok":true,"duration_ms":0}`, proto.ErrInvalidJSON},
		{start + `"ok":true,"duration_ms":0,"result":[]}`, proto.ErrInvalidJSON},
		{start + `"ok":true,"duration_ms":0,"result":{},"error":null}`, proto.ErrInvalidJSON},
		{start + `"ok":true,"ok":false,"duration_ms":0,"result":{}}`, proto.ErrInvalidJSON},
		{start + `"OK":true,"duration_ms":0,"result":{}}`, proto.ErrInvalidJSON},
		{start + `"ok":false,"duration_ms":0,"error":null}`, proto.ErrInvalidJSON},
		{start + `"ok":false,"duration_ms":0,"error":{"code":"TIMEOUT"}}`, proto.ErrInvalidJSON},
		{start + `"ok":false,"duration_ms":0,"error":{"message":"x"}}`, proto.ErrInvalidJSON},
		{start + `"ok":true,"duration_ms":0,"result":{"s":"` + string([]byte{0xff}) + `"}}`, proto.ErrInvalidJSON},
		{start + `"ok":true,"duration_ms":0,"result":{"n":` + strings.Repeat("[", 63) + "0" + strings.Repeat("]", 63) + "}}", proto.ErrInvalidJSON},
	} {
		_, err := decodeResponse([]byte(tc.wire), "r")
		checkErr(t, err, tc.code, proto.ExitTransport, nil)
	}
	// Future extension and bracket characters inside escaped strings are data.
	if _, err := decodeResponse([]byte(start+`"future":[1],"ok":true,"duration_ms":0,"result":{"s":"\"`+strings.Repeat("[", 100)+`"}}`), "r"); err != nil {
		t.Fatal(err)
	}
}

func TestDialErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	_, err := Dial(context.Background(), path)
	checkErr(t, err, proto.ErrTransport, proto.ExitTransport, syscall.ENOENT)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	ln.Close()
	_, err = Call(context.Background(), path, "ping", nil)
	checkErr(t, err, proto.ErrTransport, proto.ExitTransport, syscall.ECONNREFUSED)
	checkErr(t, ioError(context.Background(), fmt.Errorf("access: %w", syscall.EACCES)), proto.ErrTransport, proto.ExitTransport, syscall.EACCES)
}

func TestTimeoutAndCancellation(t *testing.T) {
	for _, mode := range []string{"deadline", "cancel-read", "cancel-write", "close"} {
		t.Run(mode, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			path := serve(t, func(c *net.UnixConn, r *bufio.Reader) error {
				if mode == "cancel-write" {
					// Stop reading after the first byte to fill the send buffer.
					if _, err := r.ReadByte(); err != nil {
						return err
					}
					close(started)
					select {
					case <-release:
						return nil
					case <-time.After(4 * time.Second):
						return errors.New("writer did not cancel")
					}
				}
				if _, err := readReq(r); err != nil {
					return err
				}
				close(started)
				_, err := io.Copy(io.Discard, r)
				return err
			})
			c := dial(t, path)
			defer close(release)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "deadline" {
				var c2 context.CancelFunc
				ctx, c2 = context.WithTimeout(ctx, 250*time.Millisecond)
				defer c2()
			}
			var p any
			if mode == "cancel-write" {
				p = proto.EvalParams{Code: strings.Repeat("x", 3<<20)}
			}
			done := make(chan error, 1)
			go func() { _, err := c.Do(ctx, "eval", p); done <- err }()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("request not received")
			}
			switch mode {
			case "cancel-read", "cancel-write":
				cancel()
			case "close":
				c.Close()
				c.Close()
			}
			select {
			case err := <-done:
				switch mode {
				case "deadline":
					checkErr(t, err, proto.ErrTimeout, proto.ExitTimeout, context.DeadlineExceeded)
				case "close":
					checkErr(t, err, proto.ErrTargetDisconnected, proto.ExitTransport, net.ErrClosed)
				default:
					checkErr(t, err, proto.ErrTransport, proto.ExitTransport, context.Canceled)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("blocked I/O not interrupted")
			}
		})
	}
}

func TestQueuedDeadlineAndPeerDescriptor(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	path := serve(t, func(c *net.UnixConn, r *bufio.Reader) error {
		for i := 0; i < 2; i++ {
			req, err := readReq(r)
			if err != nil {
				return err
			}
			if req.Op != "ping" {
				return errors.New("queued request reached wire")
			}
			if i == 0 {
				close(started)
				select {
				case <-release:
				case <-time.After(4 * time.Second):
					return errors.New("peer never released")
				}
			}
			if err := reply(c, req.ID); err != nil {
				return err
			}
		}
		return nil
	})
	c := dial(t, path)
	raw, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var kind int
	var sockErr error
	if err := raw.Control(func(fd uintptr) { kind, sockErr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_TYPE) }); err != nil || sockErr != nil || kind != syscall.SOCK_STREAM {
		t.Fatalf("descriptor: %d %v %v", kind, sockErr, err)
	}
	first := make(chan error, 1)
	go func() { _, err := c.Do(context.Background(), "ping", nil); first <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first call didn't reach peer")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = c.Do(ctx, "never_sent", nil)
	close(release)
	checkErr(t, err, proto.ErrTimeout, proto.ExitTimeout, context.DeadlineExceeded)
	if err := <-first; err != nil {
		t.Fatalf("queued deadline interrupted another call: %v", err)
	}
	if _, err := c.Do(context.Background(), "ping", nil); err != nil {
		t.Fatalf("connection not reusable: %v", err)
	}
}
