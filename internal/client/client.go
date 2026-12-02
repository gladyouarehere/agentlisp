// Package client exchanges bounded NDJSON requests with a local agentlisp image.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"agentlisp/internal/proto"
)

const defaultTimeout = 30 * time.Second
const maxDepth = 64

var nextID atomic.Uint64
var errTooLarge = fmt.Errorf("NDJSON payload exceeds %d bytes", proto.MaxLineBytes)

// ClientError describes a local failure, not a well-formed remote ok:false
// response. Unwrap preserves OS errors for safe registry liveness decisions.
type ClientError struct {
	Code     string
	ExitCode int
	Err      error
}

func (e *ClientError) Error() string { return e.Code + ": " + e.Err.Error() }
func (e *ClientError) Unwrap() error { return e.Err }

func ioError(ctx context.Context, err error) error {
	if cause := ctx.Err(); cause != nil {
		err = cause
	}
	var nerr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &nerr) && nerr.Timeout():
		if !errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("%w: %w", context.DeadlineExceeded, err)
		}
		return &ClientError{proto.ErrTimeout, proto.ExitTimeout, err}
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.EPIPE), errors.Is(err, syscall.ECONNRESET), errors.Is(err, net.ErrClosed):
		return &ClientError{proto.ErrTargetDisconnected, proto.ExitTransport, err}
	case errors.Is(err, errTooLarge):
		return &ClientError{proto.ErrInvalidJSON, proto.ExitTransport, err}
	default:
		return &ClientError{proto.ErrTransport, proto.ExitTransport, err}
	}
}

// Conn serializes complete exchanges on one socket. A failed exchange closes
// the connection so a subsequent caller never consumes another request's reply.
type Conn struct {
	socket   *net.UnixConn
	reader   *bufio.Reader
	gate     chan struct{}
	closed   chan struct{}
	once     sync.Once
	closeErr error
}

func Dial(ctx context.Context, sockPath string) (*Conn, error) {
	dialer := net.Dialer{Timeout: defaultTimeout}
	socket, err := dialer.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return nil, ioError(ctx, err)
	}
	return &Conn{socket: socket.(*net.UnixConn), reader: bufio.NewReader(socket), gate: make(chan struct{}, 1), closed: make(chan struct{})}, nil
}

// SyscallConn provides Control access for inspecting Unix peer credentials.
// Do not read, write, or close the descriptor: Conn owns its framing and lifetime.
func (c *Conn) SyscallConn() (syscall.RawConn, error) { return c.socket.SyscallConn() }

// Close is idempotent and can interrupt an in-flight call from another goroutine.
func (c *Conn) Close() error {
	c.once.Do(func() {
		close(c.closed)
		c.closeErr = c.socket.Close()
	})
	return c.closeErr
}

func withDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultTimeout)
}

// Call uses one connection for one operation. Use Dial and Do to reuse a socket.
func Call(ctx context.Context, sockPath, op string, params any) (*proto.Response, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	c, err := Dial(ctx, sockPath)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.Do(ctx, op, params)
}

// Do sends one operation. Params must be nil or encode a JSON object; use
// ordinary Go wire values or json.RawMessage, not custom marshal callbacks.
// A valid Lisp error reply (including TIMEOUT) is returned as a Response.
func (c *Conn) Do(ctx context.Context, op string, params any) (*proto.Response, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	select {
	case c.gate <- struct{}{}:
		defer func() { <-c.gate }()
	case <-c.closed:
		return nil, ioError(ctx, net.ErrClosed)
	case <-ctx.Done():
		return nil, ioError(ctx, ctx.Err())
	}
	select {
	case <-c.closed:
		return nil, ioError(ctx, net.ErrClosed)
	default:
	}
	if err := ctx.Err(); err != nil {
		return nil, ioError(ctx, err)
	}
	id := "req-" + strconv.FormatUint(nextID.Add(1), 10)
	frame, err := requestFrame(id, op, params)
	if err != nil {
		return nil, err // no bytes sent; the connection is still reusable
	}
	if err := ctx.Err(); err != nil {
		return nil, ioError(ctx, err)
	}
	deadline, _ := ctx.Deadline()
	if err := c.socket.SetDeadline(deadline); err != nil {
		c.Close()
		return nil, ioError(ctx, err)
	}
	// Deadlines alone do not notice an early cancellation. Join the callback
	// before releasing the gate, so it cannot change the next call's deadline.
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		c.socket.SetDeadline(time.Now())
		close(interrupted)
	})
	defer func() {
		if !stop() {
			<-interrupted
		}
	}()
	if _, err := c.socket.Write(frame); err != nil {
		c.Close()
		return nil, ioError(ctx, err)
	}
	line, err := readFrame(c.reader)
	if err != nil {
		c.Close()
		return nil, ioError(ctx, err)
	}
	r, err := decodeResponse(line, id)
	if err != nil {
		c.Close()
	}
	return r, err
}

// json.Marshal (including Encoder.Encode) builds its whole output before doing
// any Write. Cap the size/complexity of local input before asking it to encode:
// a huge eval string, byte slice or cyclic/shared object must not exhaust memory.
// Account both for input bytes and traversal work (including struct keys).
// requestFrame checks the actual escaped wire bytes after encoding.
var rawType = reflect.TypeFor[json.RawMessage]()
var marshalerType = reflect.TypeFor[json.Marshaler]()
var textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()

type inputBudget struct{ bytes, work int }

func (b *inputBudget) visit(v reflect.Value, depth int) error {
	b.work--
	if b.work < 0 {
		return errTooLarge
	}
	if !v.IsValid() {
		return nil
	}
	// Interfaces and pointers do not add JSON nesting but can form Go cycles.
	if depth > maxDepth*3 {
		return errors.New("request has cyclic or excessively nested Go values")
	}
	if v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		return b.visit(v.Elem(), depth+1)
	}
	t := v.Type()
	if t == rawType {
		b.bytes -= v.Len()
	} else {
		if t.Implements(marshalerType) || t.Implements(textMarshalerType) || reflect.PointerTo(t).Implements(marshalerType) || reflect.PointerTo(t).Implements(textMarshalerType) {
			return fmt.Errorf("custom JSON encoding of %s is not bounded; supply json.RawMessage instead", t)
		}
		switch v.Kind() {
		case reflect.String:
			b.bytes -= v.Len()
		case reflect.Map, reflect.Slice, reflect.Array:
			b.bytes -= v.Len()
			if b.bytes < 0 {
				return errTooLarge
			}
			if v.Kind() == reflect.Map {
				iter := v.MapRange()
				for iter.Next() {
					if err := b.visit(iter.Key(), depth+1); err != nil {
						return err
					}
					if err := b.visit(iter.Value(), depth+1); err != nil {
						return err
					}
				}
			} else if v.Kind() != reflect.Slice || t.Elem() != reflect.TypeFor[byte]() {
				for i := 0; i < v.Len(); i++ {
					if err := b.visit(v.Index(i), depth+1); err != nil {
						return err
					}
				}
			}
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				f := t.Field(i)
				if (f.IsExported() || f.Anonymous) && f.Tag.Get("json") != "-" {
					b.work -= len(f.Name) + len(f.Tag.Get("json"))
					if err := b.visit(v.Field(i), depth+1); err != nil {
						return err
					}
				}
			}
		}
	}
	if b.bytes < 0 {
		return errTooLarge
	}
	return nil
}

func requestFrame(id, op string, params any) ([]byte, error) {
	size := proto.MaxLineBytes - len(op)
	if size < 0 {
		return nil, &ClientError{proto.ErrInvalidJSON, proto.ExitUsage, errTooLarge}
	}
	if op == "" {
		return nil, &ClientError{proto.ErrInvalidParams, proto.ExitUsage, errors.New("empty operation")}
	}
	header, err := json.Marshal(proto.Request{V: proto.ProtocolVersion, ID: id, Op: op})
	if err != nil {
		return nil, &ClientError{proto.ErrInvalidJSON, proto.ExitUsage, err}
	}
	if params != nil {
		budget := inputBudget{bytes: size, work: 2 * proto.MaxLineBytes}
		if err := budget.visit(reflect.ValueOf(params), 0); err != nil {
			return nil, &ClientError{proto.ErrInvalidJSON, proto.ExitUsage, err}
		}
		p, err := json.Marshal(params)
		if err != nil {
			return nil, &ClientError{proto.ErrInvalidJSON, proto.ExitUsage, err}
		}
		if p[0] != '{' {
			return nil, &ClientError{proto.ErrInvalidParams, proto.ExitUsage, errors.New("params must be a JSON object")}
		}
		const prefix = `,"params":`
		if len(header)+len(prefix)+len(p) > proto.MaxLineBytes {
			return nil, &ClientError{proto.ErrInvalidJSON, proto.ExitUsage, errTooLarge}
		}
		header = append(header[:len(header)-1], prefix...)
		header = append(header, p...)
		header = append(header, '}')
	}
	if len(header) > proto.MaxLineBytes {
		return nil, &ClientError{proto.ErrInvalidJSON, proto.ExitUsage, errTooLarge}
	}
	if !utf8.Valid(header) || !validDepth(header) {
		return nil, &ClientError{proto.ErrInvalidJSON, proto.ExitUsage, errors.New("expected UTF-8 request JSON with nesting at most 64")}
	}
	return append(header, '\n'), nil
}

// readFrame never grows a buffer beyond the payload limit. Keep the buffered
// reader across calls so bytes after LF are not lost. EOF is not a delimiter.
func readFrame(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		if err == nil {
			part = part[:len(part)-1]
		}
		n := len(line) + len(part)
		if n > proto.MaxLineBytes {
			return nil, errTooLarge
		}
		if err == nil && line == nil {
			return part, nil // small frame; caller consumes it before next read
		}
		if n > cap(line) {
			grown := make([]byte, len(line), min(proto.MaxLineBytes, max(n, 2*cap(line))))
			copy(grown, line)
			line = grown
		}
		line = append(line, part...)
		switch err {
		case nil:
			return line, nil
		case bufio.ErrBufferFull:
			if len(line) == proto.MaxLineBytes {
				b, err := r.ReadByte()
				if err == io.EOF {
					return nil, io.ErrUnexpectedEOF
				}
				if err != nil {
					return nil, err
				}
				if b != '\n' {
					return nil, errTooLarge
				}
				return line, nil
			}
		case io.EOF:
			if len(line) != 0 {
				return nil, io.ErrUnexpectedEOF
			}
			fallthrough
		default:
			return nil, err
		}
	}
}

// Only measure nesting here; encoding/json checks the full JSON grammar.
func validDepth(b []byte) bool {
	depth := 0
	quoted := false
	for i := 0; i < len(b); i++ {
		if quoted && b[i] == '\\' {
			i++
		} else if b[i] == '"' {
			quoted = !quoted
		} else if !quoted {
			switch b[i] {
			case '{', '[':
				depth++
				if depth > maxDepth {
					return false
				}
			case '}', ']':
				depth--
			}
		}
	}
	return true
}

func badReply(message string) error {
	return &ClientError{proto.ErrInvalidJSON, proto.ExitTransport, errors.New("invalid response: " + message)}
}

func decodeResponse(line []byte, id string) (*proto.Response, error) {
	if !utf8.Valid(line) || !validDepth(line) || !json.Valid(line) {
		return nil, badReply("expected UTF-8 JSON with nesting at most 64")
	}
	// Match envelope keys case-sensitively (unmarshaling a Go struct alone does
	// not). Track only known fields so unknown extensions cannot grow our map.
	d := json.NewDecoder(bytes.NewReader(line))
	if tok, _ := d.Token(); tok != json.Delim('{') {
		return nil, badReply("expected an object")
	}
	var r proto.Response
	var ok *bool
	var duration *int64
	var rpc *struct {
		proto.RPCError
		Message *string `json:"message"`
	}
	seen := make(map[string]bool, 6)
	for d.More() {
		tok, _ := d.Token()
		key := tok.(string)
		var dest any
		switch key {
		case "v":
			dest = &r.V
		case "id":
			dest = &r.ID
		case "ok":
			dest = &ok
		case "duration_ms":
			dest = &duration
		case "result":
			dest = &r.Result
		case "error":
			dest = &rpc
		default:
			var ignored json.RawMessage
			_ = d.Decode(&ignored) // entire JSON was already validated
			continue
		}
		if seen[key] {
			return nil, badReply("duplicate " + key)
		}
		seen[key] = true
		if err := d.Decode(dest); err != nil {
			return nil, badReply("wrong type for " + key)
		}
	}
	if r.V != proto.ProtocolVersion {
		return nil, &ClientError{proto.ErrUnsupportedVersion, proto.ExitTransport, fmt.Errorf("unexpected response version %d", r.V)}
	}
	if id != r.ID {
		return nil, &ClientError{proto.ErrTransport, proto.ExitTransport, errors.New("response ID does not match request")}
	}
	if ok == nil || duration == nil || *duration < 0 {
		return nil, badReply("missing ok or invalid duration_ms")
	}
	r.OK, r.DurationMS = *ok, *duration
	if len(r.Result) != 0 && r.Result[0] != '{' {
		return nil, badReply("result is not an object")
	}
	if r.OK {
		if len(r.Result) == 0 || seen["error"] {
			return nil, badReply("success requires result and no error")
		}
	} else {
		if rpc == nil || rpc.Code == "" || rpc.Message == nil {
			return nil, badReply("failure requires error.code and error.message")
		}
		r.Error = &rpc.RPCError
		r.Error.Message = *rpc.Message
	}
	return &r, nil
}
