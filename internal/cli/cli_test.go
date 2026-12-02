package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"agentlisp/internal/proto"
)

// Exercise the real dispatcher and stdio contract without redirecting the
// parent test process's global files or risking a pipe-buffer deadlock.
func TestCLIEntrypoint(t *testing.T) {
	if os.Getenv("AGENTLISP_TEST_CLI_MAIN") == "1" {
		i := slices.Index(os.Args, "--")
		if i < 0 {
			t.Fatal("missing argument delimiter")
		}
		os.Exit(Dispatch(os.Args[i+1:]))
	}
}

type output struct {
	rc             int
	stdout, stderr string
}

func runCLI(t *testing.T, stdin string, args ...string) output {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestCLIEntrypoint$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "AGENTLISP_TEST_CLI_MAIN=1", "GORACE=atexit_sleep_ms=0")
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	} // nil means /dev/null, not a terminal
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("%v hung: %v", args, ctx.Err())
	}
	rc := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatal(err)
		}
		rc = exit.ExitCode()
	}
	return output{rc, out.String(), stderr.String()}
}

func (o output) json(t *testing.T, rc int, dest any) {
	t.Helper()
	if o.rc != rc || !json.Valid([]byte(o.stdout)) || o.stderr != "" {
		t.Fatalf("want exit %d and just JSON stdout; got %#v", rc, o)
	}
	if err := json.Unmarshal([]byte(o.stdout), dest); err != nil {
		t.Fatalf("%v: %s", err, o.stdout)
	}
}

type wireRequest struct {
	V      int             `json:"v"`
	ID     string          `json:"id"`
	Op     string          `json:"op"`
	Params json.RawMessage `json:"params"`
}

func raw(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func success(v any) *proto.Response { return &proto.Response{OK: true, Result: raw(v)} }

func echo(q wireRequest) *proto.Response {
	return success(map[string]any{"op": q.Op, "params": q.Params, "passed": true})
}

func listenMock(t *testing.T, path string, handle func(wireRequest) *proto.Response) {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				c.SetDeadline(time.Now().Add(4 * time.Second))
				dec, enc := json.NewDecoder(c), json.NewEncoder(c)
				for {
					var q wireRequest
					if err := dec.Decode(&q); err != nil {
						return
					}
					if q.V != 1 || q.ID == "" {
						t.Errorf("bad request: %#v", q)
						return
					}
					r := handle(q)
					if r == nil {
						return
					} // disconnect without an envelope
					r.V, r.ID, r.DurationMS = 1, q.ID, 7
					if enc.Encode(r) != nil {
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() { ln.Close(); wg.Wait() })
}

func tempRegistry(t *testing.T) string {
	t.Helper()
	// Keep the full socket pathname well below Linux's 108-byte limit, even
	// with verbose test names and an unusually long TMPDIR.
	dir, err := os.MkdirTemp("/tmp", "al-cli-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

func TestRPCArgumentsAndEnvelopes(t *testing.T) {
	socket := filepath.Join(tempRegistry(t), "direct.sock")
	listenMock(t, socket, echo)
	file := filepath.Join(t.TempDir(), "two words.lisp")
	if err := os.WriteFile(file, []byte("(values)"), 0600); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(wd, file)
	if err != nil {
		t.Fatal(err)
	}
	const multiline = "(defparameter *x* 1)\n(+ *x* 2)\n"
	cases := []struct {
		args         []string
		in, op, want string
	}{
		{[]string{"info", "ignored", "--dir", file}, "", "info", `null`}, // explicit socket wins, no scan of non-directory
		{[]string{"ping"}, "", "ping", `null`},
		{[]string{"eval", "ignored", "(+ 1 2)", "-p", "CL-USER", "--timeout", "5s"}, "", "eval", `{"code":"(+ 1 2)","package":"CL-USER","timeout_ms":5000}`},
		{[]string{"eval", "--print-length=0", "-", "--print-level", "1", "--max-bytes=24"}, multiline, "eval", string(raw(map[string]any{"code": multiline, "print_length": 0, "print_level": 1, "max_output_bytes": 24, "timeout_ms": 10000}))},
		{[]string{"eval"}, multiline, "eval", string(raw(map[string]any{"code": multiline, "timeout_ms": 10000}))},
		{[]string{"eval", "--", "--help"}, "", "eval", `{"code":"--help","timeout_ms":10000}`},
		{[]string{"load-file", relative, "--notes", "--force"}, "", "load_file", string(raw(map[string]any{"path": file, "include_notes": true, "force": true, "timeout_ms": 30000}))},
		{[]string{"check-file", "--notes", relative}, "", "compile_file", string(raw(map[string]any{"path": file, "include_notes": true, "timeout_ms": 30000}))},
		{[]string{"reload", "my-app", "--force"}, "", "reload_system", `{"system":"my-app","force":true,"timeout_ms":60000}`},
		{[]string{"reload"}, "", "reload_system", `{"timeout_ms":60000}`},
		{[]string{"test", "my-app"}, "", "test", `{"system":"my-app","timeout_ms":120000}`},
		{[]string{"introspect", "who-calls", "CL:LIST", "--limit=2", "-p", "CL-USER"}, "", "introspect", `{"kind":"who_calls","symbol":"CL:LIST","package":"CL-USER","limit":2}`},
		{[]string{"introspect", "macroexpand-1", "-"}, "(when t 7)", "introspect", `{"kind":"macroexpand_1","code":"(when t 7)"}`},
		{[]string{"introspect", "apropos", "hash"}, "", "introspect", `{"kind":"apropos","pattern":"hash"}`},
		{[]string{"introspect", "threads"}, "", "introspect", `{"kind":"threads"}`},
		{[]string{"introspect", "ignored", "systems"}, "", "introspect", `{"kind":"systems"}`},
		{[]string{"eval"}, "", "eval", `{"code":"","timeout_ms":10000}`}, // /dev/null is not a terminal
		{[]string{"action", "paint", "--args", `{"id":9007199254740993,"x":[1,null]}`}, "", "action", `{"name":"paint","args":{"id":9007199254740993,"x":[1,null]},"timeout_ms":30000}`},
		{[]string{"logs", "--tail=0", "--since-seq", "45"}, "", "logs", `{"tail":0,"since_seq":45}`},
		{[]string{"update-meta", "--desc=", "--hints", "", "--tags", `[]`}, "", "update_meta", `{"description":"","hints":"","tags":[]}`},
		{[]string{"update-meta", "--project-root", "/project", "--tag", "one", "--tag", "two"}, "", "update_meta", `{"project_root":"/project","tags":["one","two"]}`},
		{[]string{"stop"}, "", "shutdown", `{"exit_process":false}`},
		{[]string{"stop", "--exit"}, "", "shutdown", `{"exit_process":true}`},
	}
	decode := func(s string) any {
		t.Helper()
		d := json.NewDecoder(strings.NewReader(s))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			args := append([]string{"--json", tc.args[0], "--socket", socket}, tc.args[1:]...)
			var r proto.Response
			runCLI(t, tc.in, args...).json(t, 0, &r)
			var got struct {
				Op     string          `json:"op"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(r.Result, &got); err != nil {
				t.Fatal(err)
			}
			if r.V != 1 || r.ID == "" || !r.OK || r.DurationMS != 7 || got.Op != tc.op || !reflect.DeepEqual(decode(string(got.Params)), decode(tc.want)) {
				t.Errorf("unexpected envelope/request: %s", raw(r))
			}
		})
	}
}

func instance(t *testing.T, dir, name string, pid int, live bool, tags []string) proto.InstanceMeta {
	t.Helper()
	id := fmt.Sprintf("%s-%d", name, pid)
	m := proto.InstanceMeta{ID: id, V: 1, Name: name, PID: pid, Socket: filepath.Join(dir, id+".sock"), Tags: tags, Description: "interactive image", ProjectRoot: "/proj/" + id, StartedAt: "2026-01-01T00:00:00Z"}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), raw(m), 0600); err != nil {
		t.Fatal(err)
	}
	if live {
		listenMock(t, m.Socket, func(q wireRequest) *proto.Response {
			switch q.Op {
			case "ping":
				return success(proto.PingResult{ID: id, Name: name, PID: pid, Pong: true, UptimeSec: 123})
			case "info":
				return success(m)
			default:
				return echo(q)
			}
		})
	}
	return m
}

func TestRegistryCommandsAndTargetErrors(t *testing.T) {
	dir := tempRegistry(t)
	t.Setenv("AGENTLISP_DIR", filepath.Join(dir, "absent"))
	var empty []registryJSON
	runCLI(t, "", "list", "--json").json(t, 0, &empty)
	if empty == nil || len(empty) != 0 {
		t.Fatal("expected []")
	}
	if h := runCLI(t, "", "list"); h.rc != 0 || !strings.Contains(h.stdout, "No running Lisp instances.") {
		t.Fatal(h)
	}
	a := instance(t, dir, "demo", 1234, true, []string{"dev"})
	b := instance(t, dir, "demo", 2345, true, nil)
	stale := instance(t, dir, "old", 999999999, false, nil)
	var list []registryJSON
	runCLI(t, "", "list", "--tag", "dev", "--dir", dir, "--json").json(t, 0, &list)
	if len(list) != 1 || list[0].ID != a.ID || list[0].Status != "live" {
		t.Fatal(list)
	}
	if h := runCLI(t, "", "list", "--dir", dir, "--include-stale"); h.rc != 0 || !strings.Contains(h.stdout, "STATUS") || !strings.Contains(h.stdout, "stale") || !strings.Contains(h.stdout, "interactive image") {
		t.Fatal(h)
	}
	var rpc proto.Response
	runCLI(t, "", "eval", a.ID, "(+ 1 2)", "--json", "-p", "CL-USER", "--timeout", "5s", "--dir", dir).json(t, 0, &rpc)
	if !rpc.OK || !bytes.Contains(rpc.Result, []byte(`"timeout_ms":5000`)) {
		t.Fatal(string(rpc.Result))
	}
	var bad struct {
		OK    bool
		Error struct {
			Code, Message string
			Matches       []match
		}
	}
	runCLI(t, "", "info", "demo", "--dir", dir, "--json").json(t, 3, &bad)
	if bad.OK || bad.Error.Code != proto.ErrTargetAmbiguous || len(bad.Error.Matches) != 2 || bad.Error.Matches[0].ID != a.ID || bad.Error.Matches[1].ID != b.ID || bad.Error.Matches[0].ProjectRoot == "" || bad.Error.Matches[1].Description == "" {
		t.Fatal(bad)
	}
	runCLI(t, "", "ping", "missing", "--dir", dir, "--json").json(t, 3, &bad)
	if bad.Error.Code != proto.ErrTargetNotFound {
		t.Fatal(bad)
	}
	for _, dry := range []bool{true, false} {
		args := []string{"prune", "--dir", dir, "--json"}
		if dry {
			args = append(args, "--dry-run")
		}
		var pruned []struct {
			ID    string
			Files []string
		}
		runCLI(t, "", args...).json(t, 0, &pruned)
		if len(pruned) != 1 || pruned[0].ID != stale.ID || len(pruned[0].Files) != 1 {
			t.Fatal(pruned)
		}
		_, err := os.Stat(filepath.Join(dir, stale.ID+".json"))
		if (dry && err != nil) || (!dry && !errors.Is(err, os.ErrNotExist)) {
			t.Fatal(dry, err)
		}
	}
}

type registryJSON struct{ ID, Status string }

func TestInvalidStdinBeforeResolution(t *testing.T) {
	for _, input := range []string{string([]byte{0xff}), strings.Repeat("x", proto.MaxLineBytes+1)} {
		var problem struct{ Error struct{ Code string } }
		runCLI(t, input, "eval", "missing", "-", "--json").json(t, 2, &problem)
		if problem.Error.Code != proto.ErrInvalidParams {
			t.Fatal(problem)
		}
	}
}

func TestUsageAndHelp(t *testing.T) {
	for _, args := range [][]string{{"eval", "x", "1", "--unknown", "--json"}, {"ping", "--socket", "--json"}, {"ping", "--json"}, {"ping", "x", "--timeout", "nope", "--json"}, {"info", "--socket=", "--json"}, {"load-file", "missing-target", "/no/such/agentlisp-file", "--json"}, {"action", "x", "foo", "--args", "null", "--json"}, {"action", "x", "foo", "--args", "[]", "--json"}, {"action", "x", "foo", "--args", "{} {}", "--json"}, {"action", "x", "foo", "--timeout=11m", "--json"}, {"logs", "x", "--tail=5001", "--json"}, {"introspect", "x", "who-calls", "--json"}, {"introspect", "x", "typo", "--json"}, {"update-meta", "x", "--tags", `[null]`, "--json"}, {"update-meta", "x", "--tag", "x", "--tags", "[]", "--json"}, {"eval", "x", "1", "--timeout=11m", "--json"}, {"eval", "x", "1", "--print-level=-1", "--json"}, {"reload", "x", "--timeout=11m", "--json"}, {"test", "x", "--timeout=11m", "--json"}, {"invalid", "--json"}} {
		var bad struct {
			OK    bool
			Error struct{ Code, Message string }
		}
		runCLI(t, "", args...).json(t, 2, &bad)
		if bad.OK || bad.Error.Code != proto.ErrInvalidParams || bad.Error.Message == "" {
			t.Fatal(args, bad)
		}
	}
	for _, args := range [][]string{{"--help"}, {"eval", "--help"}, {"help", "stop"}} {
		h := runCLI(t, "", args...)
		if h.rc != 0 || !strings.Contains(h.stdout, "Usage: agentlisp") {
			t.Fatal(args, h)
		}
	}
	var cmd Command
	runCLI(t, "", "introspect", "--help", "--json=true").json(t, 0, &cmd)
	if cmd.Name != "introspect" || !strings.Contains(cmd.Usage, "--socket") {
		t.Fatal(cmd)
	}
}

func TestRPCFailureAndTransportExitCodes(t *testing.T) {
	socket := filepath.Join(tempRegistry(t), "responses.sock")
	listenMock(t, socket, func(q wireRequest) *proto.Response {
		if q.Op == "test" {
			return success(map[string]any{"passed": false})
		}
		if q.Op == "ping" {
			return nil
		}
		if q.Op == "info" {
			time.Sleep(150 * time.Millisecond)
			return success(map[string]bool{})
		}
		var e proto.EvalParams
		json.Unmarshal(q.Params, &e)
		code := proto.ErrEvalError
		if e.Code == "timeout" {
			// Simulate Lisp reaching its requested timeout and then serializing
			// the condition plus output. A deadline set to exactly timeout_ms
			// would throw this response away and report a local timeout instead.
			time.Sleep(time.Duration(*e.TimeoutMS)*time.Millisecond + 20*time.Millisecond)
			code = proto.ErrTimeout
		}
		return &proto.Response{Error: &proto.RPCError{Code: code, ConditionType: "TEST-CONDITION", Message: "message", Restarts: []string{"ABORT"}, Backtrace: []string{"frame-0"}}, Result: raw(map[string]any{"stdout": "partial out", "stderr": "partial err", "diagnostics": []proto.Diagnostic{{Severity: "warning", Message: "partial diagnostic"}}})}
	})
	for _, tc := range []struct {
		code string
		rc   int
		want string
	}{{"error", 1, proto.ErrEvalError}, {"timeout", 4, proto.ErrTimeout}} {
		var r proto.Response
		runCLI(t, "", "eval", "--socket", socket, tc.code, "--timeout=40ms", "--json").json(t, tc.rc, &r)
		if r.OK || r.V != 1 || r.Error == nil || r.Error.Code != tc.want || r.Error.ConditionType != "TEST-CONDITION" || !strings.Contains(string(r.Result), "partial out") {
			t.Fatal(r)
		}
	}
	h := runCLI(t, "", "eval", "error", "--socket", socket)
	if h.rc != 1 || !strings.Contains(h.stdout, "partial out") {
		t.Fatal(h)
	}
	for _, s := range []string{"partial err", "partial diagnostic", "TEST-CONDITION", "ABORT", "frame-0"} {
		if !strings.Contains(h.stderr, s) {
			t.Fatal(h)
		}
	}
	var failedTest proto.Response
	runCLI(t, "", "test", "--socket", socket, "--json").json(t, 1, &failedTest)
	if !failedTest.OK || !strings.Contains(string(failedTest.Result), `"passed":false`) {
		t.Fatal(failedTest)
	}
	for _, tc := range []struct {
		args []string
		rc   int
		code string
	}{{[]string{"ping", "--socket", socket, "--json"}, 5, proto.ErrTargetDisconnected}, {[]string{"info", "--socket", socket, "--timeout=15ms", "--json"}, 4, proto.ErrTimeout}, {[]string{"info", "--socket", socket + ".missing", "--json"}, 5, proto.ErrTransport}} {
		var bad struct {
			OK    bool
			Error struct{ Code string }
		}
		runCLI(t, "", tc.args...).json(t, tc.rc, &bad)
		if bad.OK || bad.Error.Code != tc.code {
			t.Fatal(tc, bad)
		}
	}
}

// This socket belongs to a separately exec'd child of this test. Never test
// signaling against a PID discovered on the machine or the test runner itself.
func TestCLIForceFixture(t *testing.T) {
	dir := os.Getenv("AGENTLISP_TEST_FORCE_DIR")
	if dir == "" {
		return
	}
	mode := os.Getenv("AGENTLISP_TEST_FORCE_MODE")
	pid := os.Getpid()
	if s := os.Getenv("AGENTLISP_TEST_FORCE_CLAIM_PID"); s != "0" {
		var err error
		pid, err = strconv.Atoi(s)
		if err != nil {
			t.Fatal(err)
		}
	}
	id := fmt.Sprintf("image-%d", pid)
	path := filepath.Join(dir, id+".sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	meta := proto.InstanceMeta{V: 1, ID: id, PID: pid, Name: "image", Socket: path}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), raw(meta), 0600); err != nil {
		t.Fatal(err)
	}
	fmt.Println(path) // signals listener + sidecar readiness to the test parent
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		dec, enc := json.NewDecoder(conn), json.NewEncoder(conn)
		for {
			var q wireRequest
			if dec.Decode(&q) != nil {
				break
			}
			var r *proto.Response
			switch q.Op {
			case "ping":
				r = success(proto.PingResult{ID: id, PID: pid, Name: "image", Pong: true})
			case "info":
				r = success(meta)
			case "shutdown":
				if mode == "spoof" {
					os.Exit(3)
				} // mismatch must prevent even the shutdown RPC
				var p proto.ShutdownParams
				if err := json.Unmarshal(q.Params, &p); err != nil {
					t.Fatal(err)
				}
				if mode == "reject" {
					r = &proto.Response{Error: &proto.RPCError{Code: proto.ErrInternalError, Message: "shutdown failed"}}
				} else {
					r = success(proto.ShutdownResult{Stopping: true, ExitProcess: p.ExitProcess})
				}
			default:
				t.Fatalf("unexpected op %s", q.Op)
			}
			r.V, r.ID = 1, q.ID
			if enc.Encode(r) != nil {
				break
			}
			if q.Op == "shutdown" && mode == "obey" {
				os.Exit(0)
			}
		}
		conn.Close()
	}
}

type forceFixture struct {
	cmd       *exec.Cmd
	dir, path string
	done      chan struct{}
}

func startForceFixture(t *testing.T, mode string, claimPID int) *forceFixture {
	t.Helper()
	dir := tempRegistry(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestCLIForceFixture$")
	cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0", "AGENTLISP_TEST_FORCE_DIR="+dir, "AGENTLISP_TEST_FORCE_MODE="+mode, fmt.Sprintf("AGENTLISP_TEST_FORCE_CLAIM_PID=%d", claimPID))
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	f := &forceFixture{cmd: cmd, dir: dir, done: make(chan struct{})}
	go func() { cmd.Wait(); close(f.done) }()
	t.Cleanup(func() {
		select {
		case <-f.done:
			return
		default:
		}
		// Only this owned child handle is ever used in test cleanup.
		cmd.Process.Kill()
		<-f.done
	})
	ready := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(io.LimitReader(stdout, 4096)).ReadString('\n')
		ready <- strings.TrimSpace(line)
	}()
	select {
	case f.path = <-ready:
		if filepath.Dir(f.path) != dir {
			t.Fatalf("bad child readiness line: %q", f.path)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("fixture did not become ready")
	}
	return f
}

func (f *forceFixture) alive(t *testing.T) {
	t.Helper()
	select {
	case <-f.done:
		t.Fatalf("owned child unexpectedly exited: %v", f.cmd.ProcessState)
	default:
	}
	if err := f.cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatal(err)
	}
}

func (f *forceFixture) terminated(t *testing.T, signal syscall.Signal) {
	t.Helper()
	select {
	case <-f.done:
	case <-time.After(3 * time.Second):
		t.Fatal("owned child did not exit")
	}
	if signal == 0 {
		if !f.cmd.ProcessState.Success() {
			t.Fatal(f.cmd.ProcessState)
		}
	} else if s := f.cmd.ProcessState.Sys().(syscall.WaitStatus); !s.Signaled() || s.Signal() != signal {
		t.Fatal(f.cmd.ProcessState)
	}
}

func kernelPeerPIDFD(t *testing.T, path string) bool {
	t.Helper()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw, err := conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var available bool
	if err := raw.Control(func(fd uintptr) {
		peer, err := syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, soPeerPIDFD)
		available = err == nil
		if available {
			syscall.Close(peer)
		}
	}); err != nil {
		t.Fatal(err)
	}
	return available
}

func TestVerifiedForce(t *testing.T) {
	t.Run("server-only never kills after success", func(t *testing.T) {
		f := startForceFixture(t, "ignore", 0)
		var r proto.Response
		runCLI(t, "", "stop", "--force", "--socket", f.path, "--json").json(t, 0, &r)
		if !r.OK || r.V != 1 || !bytes.Contains(r.Result, []byte(`"exit_process":false`)) {
			t.Fatal(r)
		}
		f.alive(t)
	})
	t.Run("clean exit keeps RPC envelope", func(t *testing.T) {
		f := startForceFixture(t, "obey", 0)
		var r proto.Response
		runCLI(t, "", "stop", "--exit", "--force", "--socket", f.path, "--json").json(t, 0, &r)
		if r.V != 1 || !r.OK {
			t.Fatal(r)
		}
		f.terminated(t, 0)
	})
	for _, mode := range []string{"reject", "ignore"} {
		t.Run("verified peer "+mode, func(t *testing.T) {
			f := startForceFixture(t, mode, 0)
			haveHandle := kernelPeerPIDFD(t, f.path)
			o := runCLI(t, "", "stop", "--exit", "--force", "--socket", f.path, "--timeout=100ms", "--json")
			if !haveHandle {
				var r proto.Response
				rc := 0
				if mode == "reject" {
					rc = 1
				}
				o.json(t, rc, &r)
				if r.V != 1 {
					t.Fatal("older kernels must get the actual shutdown response", r)
				}
				f.alive(t)
				return
			}
			var result struct {
				OK, Forced bool
				PID        int
				Signal     string
			}
			o.json(t, 0, &result)
			if !result.OK || !result.Forced || result.PID != f.cmd.Process.Pid || result.Signal != "SIGTERM" {
				t.Fatal(result)
			}
			f.terminated(t, syscall.SIGTERM)
		})
	}
	t.Run("forged sidecar and ping never select a victim", func(t *testing.T) {
		victim := startForceFixture(t, "ignore", 0)
		impostor := startForceFixture(t, "spoof", victim.cmd.Process.Pid)
		for _, target := range [][]string{{"--dir", impostor.dir, "image"}, {"--socket", impostor.path}} {
			var e struct {
				OK    bool
				Error struct{ Code, Message string }
			}
			runCLI(t, "", append([]string{"stop", "--force", "--json"}, target...)...).json(t, 5, &e)
			if e.OK || e.Error.Code != proto.ErrTransport || !strings.Contains(e.Error.Message, "no signal sent") {
				t.Fatal(e)
			}
			impostor.alive(t)
			victim.alive(t)
		}
	})
}

func TestHumanOutput(t *testing.T) {
	socket := filepath.Join(tempRegistry(t), "human.sock")
	listenMock(t, socket, func(q wireRequest) *proto.Response {
		switch q.Op {
		case "ping":
			return success(proto.PingResult{ID: "work-123", PID: 123, UptimeSec: 65, Pong: true})
		case "info":
			return success(proto.InfoResult{InstanceMeta: proto.InstanceMeta{ID: "work-123", Name: "Work", Lisp: proto.LispInfo{Impl: "SBCL", Version: "2"}, HasDispatch: true}, Systems: []string{"sys-a"}, Actions: []proto.ActionInfo{{Name: "refresh", Description: "refreshes everything"}}})
		case "logs":
			return success(proto.LogsResult{Entries: []proto.LogEntry{{Seq: 4, TS: "today", Level: "info", Stream: "stdout", Message: "hello"}}, Dropped: 2})
		case "introspect":
			return success(map[string]any{"entries": []any{map[string]string{"caller": "CL:LIST"}}, "value_preview": nil})
		case "reload_system":
			return success(proto.ReloadResult{System: ""})
		default:
			return success(proto.EvalResult{Stdout: "hello", Stderr: "err", Values: []string{"11", "22"}, Warnings: []proto.Diagnostic{{Severity: "style-warning", Message: "style!"}}, Truncated: true})
		}
	})
	for _, tc := range []struct{ args, std, diag []string }{{[]string{"ping"}, []string{"pong work-123 (pid 123, uptime 1m5s)"}, nil}, {[]string{"info"}, []string{"SBCL 2", "sys-a", "Main-thread dispatch: true", "refresh: refreshes everything"}, nil}, {[]string{"eval", "(+ 1 1)"}, []string{"[stdout]", "hello", "11\n22\n"}, []string{"[stderr]", "style-warning: style!", "[truncated]"}}, {[]string{"logs"}, []string{"[4] today INFO stdout: hello"}, []string{"2 log entries dropped"}}, {[]string{"introspect", "who_calls", "CL:LIST"}, []string{"caller: CL:LIST", "value_preview: null"}, nil}, {[]string{"reload"}, []string{"Reloaded.\n"}, nil}} {
		h := runCLI(t, "", append(slices.Clone(tc.args), "--socket", socket)...)
		if h.rc != 0 {
			t.Fatal(h)
		}
		for _, s := range tc.std {
			if !strings.Contains(h.stdout, s) {
				t.Fatal(tc.args, h)
			}
		}
		for _, s := range tc.diag {
			if !strings.Contains(h.stderr, s) {
				t.Fatal(tc.args, h)
			}
		}
	}
}
