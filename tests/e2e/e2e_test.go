// Package e2e runs the built agentlisp CLI against real SBCL processes.
// Every test uses its own private runtime directory and reaps every child.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var (
	cliBin   string
	repoRoot string
	binDir   string
)

func TestMain(m *testing.M) {
	var fatal error
	defer func() {
		if fatal != nil {
			fmt.Fprintln(os.Stderr, "e2e setup:", fatal)
			os.Exit(1)
		}
	}()
	if repoRoot, fatal = filepath.Abs("../.."); fatal != nil {
		return
	}
	if fatal = buildCLI(); fatal != nil {
		return
	}
	code := m.Run()
	os.RemoveAll(binDir)
	os.Exit(code)
}

func buildCLI() error {
	var err error
	binDir, err = os.MkdirTemp("/tmp", "al-e2e-bin-")
	if err != nil {
		return err
	}
	cliBin = filepath.Join(binDir, "agentlisp")
	cmd := exec.Command("go", "build", "-trimpath", "-o", cliBin, "./cmd/agentlisp")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		os.RemoveAll(binDir)
		return fmt.Errorf("building CLI: %w: %s", err, out)
	}
	return nil
}

// clString quotes a Go string as a Common Lisp string literal.
func clString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

type harness struct {
	t        *testing.T
	dir      string // isolated AGENTLISP_DIR
	home     string // isolated HOME and XDG caches
	env      []string
	pids     []int
	children []*trackedChild
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "al-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.MkdirTemp("/tmp", "al-home-")
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, dir: dir, home: home}
	override := map[string]string{
		"AGENTLISP_DIR":      dir,
		"AGENTLISP_LISP_DIR": repoRoot,
		"HOME":               home,
		"XDG_CACHE_HOME":     filepath.Join(home, "cache"),
		"XDG_CONFIG_HOME":    filepath.Join(home, "config"),
		"XDG_DATA_HOME":      filepath.Join(home, "data"),
		"XDG_RUNTIME_DIR":    "",
	}
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if _, ok := override[key]; !ok && key != "" {
			h.env = append(h.env, kv)
		}
	}
	for _, key := range []string{"AGENTLISP_DIR", "AGENTLISP_LISP_DIR", "HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR"} {
		h.env = append(h.env, key+"="+override[key])
	}
	t.Cleanup(func() {
		for _, child := range h.children {
			child.cleanup()
		}
		for _, pid := range h.pids {
			if pid > 1 && syscall.Kill(pid, 0) == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		os.RemoveAll(dir)
		os.RemoveAll(home)
	})
	return h
}

type result struct {
	stdout, stderr string
	code           int
}

func (h *harness) runIn(dir, stdin string, args ...string) result {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cliBin, args...)
	cmd.Env = h.env
	if dir != "" {
		cmd.Dir = dir
	}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if ctx.Err() != nil {
		h.t.Fatalf("%v hung: %v", args, ctx.Err())
	}
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		h.t.Fatal(err)
	}
	return result{out.String(), errb.String(), code}
}

func (h *harness) run(stdin string, args ...string) result {
	return h.runIn("", stdin, args...)
}

// jsonCall asserts an exit code and that stdout is exactly one JSON value.
func (h *harness) jsonCall(wantCode int, args ...string) map[string]any {
	return h.jsonCallIn("", wantCode, args...)
}

func (h *harness) jsonCallIn(dir string, wantCode int, args ...string) map[string]any {
	h.t.Helper()
	res := h.runIn(dir, "", args...)
	if res.code != wantCode {
		h.t.Fatalf("%v: want exit %d, got %d\nstdout: %s\nstderr: %s", args, wantCode, res.code, res.stdout, res.stderr)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(res.stdout), &v); err != nil {
		h.t.Fatalf("%v: stdout is not a JSON object: %v\n%s", args, err, res.stdout)
	}
	return v
}

func (h *harness) launch(args ...string) map[string]any {
	h.t.Helper()
	res := h.run("", append([]string{"launch", "--detach", "--no-userinit", "--json"}, args...)...)
	if res.code != 0 {
		h.t.Fatalf("launch %v failed (%d): %s %s", args, res.code, res.stdout, res.stderr)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(res.stdout), &v); err != nil {
		h.t.Fatalf("launch %v: invalid JSON: %v\n%s", args, err, res.stdout)
	}
	pid, _ := v["pid"].(float64)
	h.pids = append(h.pids, int(pid))
	return v
}

// processGone also treats a zombie as gone: the detached SBCL may be
// reparented to a subreaper that does not reap it immediately.
func processGone(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	if i := bytes.LastIndexByte(b, ')'); i >= 0 && i+2 < len(b) {
		return b[i+2] == 'Z'
	}
	return false
}

func (h *harness) awaitGone(pid int, d time.Duration) {
	h.t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if processGone(pid) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	h.t.Fatalf("process %d is still alive after %s", pid, d)
}

func (h *harness) awaitNoFiles(id string, d time.Duration) {
	h.t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		_, sockErr := os.Lstat(filepath.Join(h.dir, id+".sock"))
		_, metaErr := os.Lstat(filepath.Join(h.dir, id+".json"))
		if errors.Is(sockErr, os.ErrNotExist) && errors.Is(metaErr, os.ErrNotExist) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	h.t.Fatalf("registry files for %q still present after %s", id, d)
}

func (h *harness) stop(inst map[string]any) {
	h.t.Helper()
	id, _ := inst["id"].(string)
	res := h.run("", "stop", id, "--exit", "--json")
	if res.code != 0 {
		h.t.Fatalf("stop %s failed: %s %s", id, res.stdout, res.stderr)
	}
	h.awaitGone(int(inst["pid"].(float64)), 5*time.Second)
	h.awaitNoFiles(id, 5*time.Second)
}

// lockedBuffer is safe to read from a scanner goroutine while os/exec is
// still copying the child's stderr into it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// trackedChild owns a child process's stdio pipes and single Wait() call so
// markers can be awaited deterministically without goroutine leaks or races.
type trackedChild struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stderr  *lockedBuffer
	done    chan struct{}
	waitErr error

	mu     sync.Mutex
	lines  []string
	eof    bool
	notify chan struct{}
}

func (c *trackedChild) sendLine(line string) error {
	_, err := io.WriteString(c.stdin, line+"\n")
	return err
}

func (c *trackedChild) waitFor(t *testing.T, marker string, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		c.mu.Lock()
		for _, line := range c.lines {
			if strings.Contains(line, marker) {
				c.mu.Unlock()
				return
			}
		}
		if c.eof {
			c.mu.Unlock()
			t.Fatalf("stdout ended before %q appeared; stderr: %s", marker, c.stderr.String())
		}
		ch := c.notify
		c.mu.Unlock()
		select {
		case <-ch:
		case <-timer.C:
			t.Fatalf("timed out after %s waiting for %q; stderr: %s", timeout, marker, c.stderr.String())
		}
	}
}

func (c *trackedChild) awaitExit(t *testing.T, timeout time.Duration) {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(timeout):
		t.Fatalf("child did not exit within %s; stderr: %s", timeout, c.stderr.String())
	}
}

func (c *trackedChild) cleanup() {
	if c.stdin != nil {
		_ = c.stdin.Close()
	}
	select {
	case <-c.done:
		return
	default:
	}
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	<-c.done
}

func (h *harness) startTrackedCmd(cmd *exec.Cmd, extraEnv []string, marker string, timeout time.Duration) *trackedChild {
	h.t.Helper()
	cmd.Env = append(append([]string{}, h.env...), extraEnv...)
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		h.t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		h.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	child := &trackedChild{
		cmd:    cmd,
		stdin:  stdin,
		stderr: stderr,
		done:   make(chan struct{}),
		notify: make(chan struct{}),
	}
	h.children = append(h.children, child)
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		scan := bufio.NewScanner(stdout)
		for scan.Scan() {
			line := scan.Text()
			child.mu.Lock()
			child.lines = append(child.lines, line)
			close(child.notify)
			child.notify = make(chan struct{})
			child.mu.Unlock()
		}
		child.mu.Lock()
		child.eof = true
		close(child.notify)
		child.mu.Unlock()
	}()
	// Drain stdout completely before Wait(), per os/exec.Cmd.StdoutPipe contract.
	go func() {
		<-scanDone
		child.waitErr = cmd.Wait()
		close(child.done)
	}()
	if marker != "" {
		child.waitFor(h.t, marker, timeout)
	}
	return child
}

// startTrackedSBCL runs a fixture as a raw child that has agentlisp preloaded
// and waits for its READY-style stdout marker.
func (h *harness) startTrackedSBCL(fixture string, extraEnv []string, marker string, timeout time.Duration) *trackedChild {
	h.t.Helper()
	cmd := exec.Command("sbcl", "--noinform", "--no-userinit", "--non-interactive",
		"--eval", "(require :asdf)",
		"--eval", "(push "+clString(repoRoot+"/")+" asdf:*central-registry*)",
		"--eval", "(asdf:load-system :agentlisp)",
		"--load", fixture)
	return h.startTrackedCmd(cmd, extraEnv, marker, timeout)
}

func fixturePath(name string) string {
	return filepath.Join(repoRoot, "tests", "e2e", "fixtures", name)
}

// evalValues fetches the printed value strings of an eval RPC result.
func evalValues(r map[string]any) []string {
	result, _ := r["result"].(map[string]any)
	if result == nil {
		return nil
	}
	raw, _ := result["values"].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

func rpcError(r map[string]any) map[string]any {
	e, _ := r["error"].(map[string]any)
	return e
}

func wantEval(h *harness, target, code string, want ...string) {
	h.t.Helper()
	r := h.jsonCall(0, "eval", target, code, "--json")
	got := evalValues(r)
	if len(got) != len(want) {
		h.t.Fatalf("eval %s %q: want values %q, got %q", target, code, want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			h.t.Fatalf("eval %s %q: value %d: want %q, got %q", target, code, i, want[i], got[i])
		}
	}
}

// lineOf finds the 1-based line number of the first line containing needle.
func lineOf(content, needle string) int {
	for i, line := range strings.Split(content, "\n") {
		if strings.Contains(line, needle) {
			return i + 1
		}
	}
	return 0
}

func TestLaunchDiscoveryEvalStopLifecycle(t *testing.T) {
	h := newHarness(t)
	inst := h.launch("--name", "demo", "--description", "Demo service", "--tag", "dev",
		"--hints", "Use sample-app", "--project", fixturePath(""), "--system", "sample-app")
	id, _ := inst["id"].(string)
	pid := int(inst["pid"].(float64))
	if pid <= 1 || inst["uptime_sec"].(float64) < 0 {
		t.Fatalf("bad launch result: %v", inst)
	}

	listRaw := h.run("", "list", "--json")
	if listRaw.code != 0 {
		t.Fatalf("list failed: %s %s", listRaw.stdout, listRaw.stderr)
	}
	var entries []map[string]any
	if err := json.Unmarshal([]byte(listRaw.stdout), &entries); err != nil || len(entries) != 1 {
		t.Fatalf("list: %v %q", err, listRaw.stdout)
	}
	e := entries[0]
	if e["name"] != "demo" || e["description"] != "Demo service" || e["pid"].(float64) != float64(pid) {
		t.Fatalf("list entry mismatch: %v", e)
	}
	tags, _ := e["tags"].([]any)
	if len(tags) != 1 || tags[0] != "dev" || e["uptime_sec"].(float64) < 0 {
		t.Fatalf("list tags/uptime mismatch: %v", e)
	}

	info := h.jsonCall(0, "info", "demo", "--json")["result"].(map[string]any)
	if info["description"] != "Demo service" || info["hints"] != "Use sample-app" {
		t.Fatalf("info mismatch: %v", info)
	}
	systems, _ := info["systems"].([]any)
	found := false
	for _, s := range systems {
		if s == "sample-app" {
			found = true
		}
	}
	if !found {
		t.Fatalf("sample-app not loaded: %v", systems)
	}
	caps, _ := info["capabilities"].([]any)
	if len(caps) != 12 {
		t.Fatalf("want 12 capabilities, got %v", caps)
	}

	pong := h.jsonCall(0, "ping", "demo", "--json")["result"].(map[string]any)
	if pong["pong"] != true || pong["id"] != id {
		t.Fatalf("ping mismatch: %v", pong)
	}

	wantEval(h, "demo", "(+ 20 22)", "42")

	stdin := "(in-package :sample-app)\n(princ \"multi out\")\n(princ \"multi err\" *error-output*)\n(values 1 2 3)\n"
	res := h.run(stdin, "eval", "demo", "-", "--json")
	if res.code != 0 {
		t.Fatalf("stdin eval failed: %s %s", res.stdout, res.stderr)
	}
	var r map[string]any
	if err := json.Unmarshal([]byte(res.stdout), &r); err != nil {
		t.Fatal(err)
	}
	multi := r["result"].(map[string]any)
	if multi["package"] != "SAMPLE-APP" || multi["forms_evaluated"].(float64) != 4 {
		t.Fatalf("multi-form eval: %v", multi)
	}
	if multi["stdout"] != "multi out" || multi["stderr"] != "multi err" {
		t.Fatalf("captured output: %v", multi)
	}
	if fmt.Sprint(evalValues(r)) != "[1 2 3]" {
		t.Fatalf("values: %v", evalValues(r))
	}

	h.stop(inst)
}

func TestDebuggerProofErrors(t *testing.T) {
	h := newHarness(t)
	inst := h.launch("--name", "demo")
	target, _ := inst["id"].(string)

	cases := []struct{ code, want string }{
		{"(/ 1 0)", "EVAL_ERROR"},
		{"(error \"boom\")", "EVAL_ERROR"},
		{"(break \"halt\")", "EVAL_ERROR"},
		{"(+ 1 2", "READ_ERROR"},
	}
	for _, c := range cases {
		start := time.Now()
		r := h.jsonCall(1, "eval", target, c.code, "--json")
		e := rpcError(r)
		if e["code"] != c.want {
			t.Fatalf("%s: want %s, got %v", c.code, c.want, e)
		}
		if c.want == "EVAL_ERROR" {
			bt, _ := e["backtrace"].([]any)
			restarts, _ := e["restarts"].([]any)
			if len(bt) == 0 || len(restarts) == 0 {
				t.Fatalf("%s: empty backtrace/restarts: %v", c.code, e)
			}
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("%s took too long: %s", c.code, time.Since(start))
		}
		wantEval(h, target, "(+ 1 1)", "2")
	}
	h.stop(inst)
}

func TestTimeoutSurvival(t *testing.T) {
	h := newHarness(t)
	inst := h.launch("--name", "demo")
	target, _ := inst["id"].(string)

	for _, code := range []string{"(loop)", "(sleep 30)"} {
		start := time.Now()
		r := h.jsonCall(4, "eval", target, code, "--timeout", "500ms", "--json")
		if e := rpcError(r); e["code"] != "TIMEOUT" {
			t.Fatalf("%s: want TIMEOUT, got %v", code, e)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("%s took %s", code, d)
		}
	}
	wantEval(h, target, "(+ 1 1)", "2")
	h.stop(inst)
}

func TestCircularAndTruncatedOutput(t *testing.T) {
	h := newHarness(t)
	inst := h.launch("--name", "demo")
	target, _ := inst["id"].(string)

	r := h.jsonCall(0, "eval", target, "(let ((x (list 1))) (setf (cdr x) x) x)", "--json")
	values := evalValues(r)
	if len(values) != 1 || !strings.Contains(values[0], "#1=") {
		t.Fatalf("circular print failed: %q", values)
	}

	r = h.jsonCall(0, "eval", target,
		"(dotimes (i 200000) (write-string \"0123456789\"))", "--max-bytes", "4096", "--json")
	res := r["result"].(map[string]any)
	if res["truncated"] != true {
		t.Fatalf("expected truncated: %v", res)
	}
	stdout, _ := res["stdout"].(string)
	if len(stdout) == 0 || len(stdout) > 4096 {
		t.Fatalf("stdout not bounded: %d bytes", len(stdout))
	}
	h.stop(inst)
}

func TestFileOperationsAndNoFASLLitter(t *testing.T) {
	h := newHarness(t)
	inst := h.launch("--name", "demo", "--project", fixturePath(""), "--system", "sample-app")
	target, _ := inst["id"].(string)

	proj, err := os.MkdirTemp("/tmp", "al-proj-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(proj)
	source, err := os.ReadFile(fixturePath("sample-app.lisp"))
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(proj, "sample-app.lisp")
	if err := os.WriteFile(file, source, 0644); err != nil {
		t.Fatal(err)
	}
	rel := "sample-app.lisp"

	if r := h.jsonCallIn(proj, 0, "check-file", target, rel, "--json"); r["result"].(map[string]any)["compiled"] != true {
		t.Fatalf("check-file: %v", r)
	}
	if r := h.jsonCallIn(proj, 0, "load-file", target, rel, "--json"); r["result"].(map[string]any)["loaded"] != true {
		t.Fatalf("load-file: %v", r)
	}
	h.assertNoFASL(proj)

	broken := strings.Replace(string(source), "(defun answer () 42)", "(defun answer () 42", 1)
	if err := os.WriteFile(file, []byte(broken), 0644); err != nil {
		t.Fatal(err)
	}
	r := h.jsonCallIn(proj, 1, "load-file", target, rel, "--json")
	if e := rpcError(r); e["code"] != "COMPILE_ERROR" {
		t.Fatalf("want COMPILE_ERROR, got %v", e)
	}
	diagnostics, _ := r["result"].(map[string]any)["diagnostics"].([]any)
	if len(diagnostics) == 0 {
		t.Fatalf("no diagnostics: %v", r)
	}
	wantEval(h, target, "(sample-app:answer)", "42") // live function not clobbered

	fixed := strings.Replace(string(source), "(defun answer () 42)", "(defun answer () 43)", 1)
	if err := os.WriteFile(file, []byte(fixed), 0644); err != nil {
		t.Fatal(err)
	}
	if r := h.jsonCallIn(proj, 0, "load-file", target, rel, "--json"); r["result"].(map[string]any)["loaded"] != true {
		t.Fatalf("fixed load-file: %v", r)
	}
	wantEval(h, target, "(sample-app:answer)", "43")
	h.assertNoFASL(proj)

	if r := h.jsonCall(0, "reload", target, "sample-app", "--json"); r["ok"] != true {
		t.Fatalf("reload: %v", r)
	}
	if r := h.jsonCall(0, "test", target, "sample-app", "--json"); r["result"].(map[string]any)["passed"] != true {
		t.Fatalf("test sample-app: %v", r)
	}
	h.assertNoFASL(proj)
	h.stop(inst)
}

func (h *harness) assertNoFASL(dir string) {
	h.t.Helper()
	var litter []string
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(path, ".fasl") {
			litter = append(litter, path)
		}
		return err
	})
	if err != nil || len(litter) != 0 {
		h.t.Fatalf("FASL litter: %v (%v)", litter, err)
	}
}

func TestLiveIntrospectionSuite(t *testing.T) {
	h := newHarness(t)
	inst := h.launch("--name", "demo", "--project", fixturePath(""), "--system", "sample-app")
	target, _ := inst["id"].(string)
	source, err := os.ReadFile(fixturePath("sample-app.lisp"))
	if err != nil {
		t.Fatal(err)
	}
	srcFile := fixturePath("sample-app.lisp")

	desc := h.jsonCall(0, "introspect", target, "describe", "sample-app:target", "--json")["result"].(map[string]any)
	if desc["symbol"] != "SAMPLE-APP:TARGET" {
		t.Fatalf("describe: %v", desc)
	}
	if _, ok := desc["arglist"]; !ok {
		t.Fatalf("describe missing arglist: %v", desc)
	}

	src := h.jsonCall(0, "introspect", target, "source", "sample-app:target", "--json")["result"].(map[string]any)
	sources, _ := src["sources"].([]any)
	found := false
	for _, s := range sources {
		m, _ := s.(map[string]any)
		if m["type"] == "function" {
			found = true
			if m["file"] != srcFile {
				t.Fatalf("source file: want %s, got %v", srcFile, m["file"])
			}
			if int(m["line"].(float64)) != lineOf(string(source), "(defun target (x)") {
				t.Fatalf("source line: %v", m)
			}
		}
	}
	if !found {
		t.Fatalf("no function source: %v", sources)
	}

	wc := h.jsonCall(0, "introspect", target, "who-calls", "sample-app:target", "--json")["result"].(map[string]any)
	entries, _ := wc["entries"].([]any)
	found = false
	for _, en := range entries {
		m, _ := en.(map[string]any)
		if m["caller"] == "SAMPLE-APP:CALLER" {
			found = true
			if m["file"] != srcFile || int(m["line"].(float64)) != lineOf(string(source), "(defun caller (x)") {
				t.Fatalf("who-calls entry: %v", m)
			}
		}
	}
	if !found {
		t.Fatalf("caller not found: %v", entries)
	}

	wr := h.jsonCall(0, "introspect", target, "who-references", "sample-app:*shared*", "--json")["result"].(map[string]any)
	if entries, _ = wr["entries"].([]any); len(entries) == 0 {
		t.Fatalf("who-references empty: %v", wr)
	}

	ap := h.jsonCall(0, "introspect", target, "apropos", "answer", "-p", "sample-app", "--json")["result"].(map[string]any)
	matches, _ := ap["matches"].([]any)
	found = false
	for _, m := range matches {
		if mm, _ := m.(map[string]any); mm != nil && mm["symbol"] == "SAMPLE-APP:ANSWER" {
			found = true
		}
	}
	if !found {
		t.Fatalf("apropos: %v", ap)
	}

	m1 := h.jsonCall(0, "introspect", target, "macroexpand-1", "(stage-one 40)", "-p", "sample-app", "--json")["result"].(map[string]any)
	full := h.jsonCall(0, "introspect", target, "macroexpand", "(stage-one 40)", "-p", "sample-app", "--json")["result"].(map[string]any)
	if m1["expanded_p"] != true || full["expanded_p"] != true {
		t.Fatalf("macroexpand: %v %v", m1, full)
	}
	if m1["expanded"] != "(STAGE-TWO 40)" || full["expanded"] != "(+ 40 2)" {
		t.Fatalf("macroexpand-1 vs macroexpand mismatch: m1=%v full=%v", m1, full)
	}

	for _, kind := range []string{"packages", "systems", "threads", "memory"} {
		r := h.jsonCall(0, "introspect", target, kind, "--json")["result"].(map[string]any)
		if len(r) == 0 {
			t.Fatalf("%s: empty result", kind)
		}
	}
	if sys := h.jsonCall(0, "introspect", target, "systems", "--json")["result"].(map[string]any); sys["systems"] == nil {
		t.Fatalf("systems: %v", sys)
	}

	r := h.jsonCall(1, "introspect", target, "describe", "sample-app:absent-xyz", "--json")
	if e := rpcError(r); e["code"] != "SYMBOL_NOT_FOUND" {
		t.Fatalf("want SYMBOL_NOT_FOUND, got %v", e)
	}
	wantEval(h, target, "(find-symbol \"ABSENT-XYZ\" :sample-app)", "NIL", "NIL")
	h.stop(inst)
}

func TestActionsLogsAndUpdateMeta(t *testing.T) {
	h := newHarness(t)
	inst := h.launch("--name", "demo", "--tag", "initial", "--project", fixturePath(""), "--system", "sample-app")
	target, _ := inst["id"].(string)

	if r := h.jsonCall(0, "eval", target, "(sample-app:register-actions)", "--json"); r["ok"] != true {
		t.Fatalf("register-actions: %v", r)
	}

	r := h.jsonCall(0, "action", target, "greet", "--json")
	if v := evalValues(r); len(v) != 1 || v[0] != "\"hi\"" {
		t.Fatalf("action greet: %v", v)
	}
	r = h.jsonCall(0, "action", target, "echo", "--args", `{"n":21}`, "--json")
	if v := evalValues(r); len(v) != 1 || v[0] != "42" {
		t.Fatalf("action echo: %v", v)
	}
	r = h.jsonCall(1, "action", target, "missing", "--json")
	if e := rpcError(r); e["code"] != "UNKNOWN_ACTION" {
		t.Fatalf("want UNKNOWN_ACTION, got %v", e)
	}

	r = h.jsonCall(0, "eval", target,
		`(progn
		   (princ "captured stdout")
		   (agentlisp:log-message :info "hello ~A" "logs")
		   (sb-thread:join-thread
		     (sb-thread:make-thread
		       (lambda ()
		         (write-line "global tee stdout")
		         (write-line "global tee stderr" *error-output*)
		         (finish-output) (finish-output *error-output*)))))`, "--json")
	if res := r["result"].(map[string]any); res["stdout"] != "captured stdout" {
		t.Fatalf("stdout capture: %v", res)
	}
	logs := h.jsonCall(0, "logs", target, "--tail", "20", "--json")["result"].(map[string]any)
	entries, _ := logs["entries"].([]any)
	var foundApp, foundTeeOut, foundTeeErr bool
	for _, en := range entries {
		m, _ := en.(map[string]any)
		switch {
		case m["message"] == "hello logs" && m["stream"] == "app" && m["level"] == "info":
			foundApp = true
		case m["message"] == "global tee stdout" && m["stream"] == "stdout" && m["level"] == "info":
			foundTeeOut = true
		case m["message"] == "global tee stderr" && m["stream"] == "stderr" && m["level"] == "error":
			foundTeeErr = true
		}
	}
	if !foundApp || !foundTeeOut || !foundTeeErr {
		t.Fatalf("log entries missing (app=%t teeOut=%t teeErr=%t): %v", foundApp, foundTeeOut, foundTeeErr, logs)
	}
	latest := int(logs["latest_seq"].(float64))
	if r := h.jsonCall(0, "eval", target, `(agentlisp:log-message :warn "second entry")`, "--json"); r["ok"] != true {
		t.Fatalf("second log: %v", r)
	}
	logs = h.jsonCall(0, "logs", target, "--since-seq", strconv.Itoa(latest), "--json")["result"].(map[string]any)
	entries, _ = logs["entries"].([]any)
	if len(entries) == 0 || entries[0].(map[string]any)["message"] != "second entry" {
		t.Fatalf("since-seq pagination: %v", logs)
	}

	if r := h.jsonCall(0, "update-meta", target, "--description", "Updated desc", "--tags", "[]", "--json"); r["ok"] != true {
		t.Fatalf("update-meta: %v", r)
	}
	if r := h.jsonCall(0, "eval", target, `(agentlisp:update-meta :hints "Lisp updated hint")`, "--json"); r["ok"] != true {
		t.Fatalf("lisp update-meta: %v", r)
	}
	infoRes := h.jsonCall(0, "info", target, "--json")["result"].(map[string]any)
	if infoRes["description"] != "Updated desc" || infoRes["hints"] != "Lisp updated hint" {
		t.Fatalf("info after update-meta: %v", infoRes)
	}
	if tags, _ := infoRes["tags"].([]any); len(tags) != 0 {
		t.Fatalf("tags were not cleared: %v", infoRes["tags"])
	}
	listRaw := h.run("", "list", "--json")
	var entries2 []map[string]any
	if err := json.Unmarshal([]byte(listRaw.stdout), &entries2); err != nil || len(entries2) != 1 {
		t.Fatalf("list: %v %q", err, listRaw.stdout)
	}
	if entries2[0]["description"] != "Updated desc" {
		t.Fatalf("list description: %v", entries2[0])
	}
	h.stop(inst)
}

func TestLauncherFastFail(t *testing.T) {
	h := newHarness(t)
	start := time.Now()
	res := h.run("", "launch", "--name", "bad", "--system", "nonexistent-system-xyz",
		"--detach", "--no-userinit", "--ready-timeout", "15s", "--json")
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("fast-fail took %s", d)
	}
	if res.code == 0 {
		t.Fatalf("launch unexpectedly succeeded: %s", res.stdout)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(res.stdout), &v); err != nil {
		t.Fatalf("invalid JSON: %v\n%s\n%s", err, res.stdout, res.stderr)
	}
	if v["ok"] != false {
		t.Fatalf("want ok:false, got %v", v)
	}
	e, _ := v["error"].(map[string]any)
	if msg, _ := e["message"].(string); msg == "" {
		t.Fatalf("missing error message: %v", v)
	}
	if files, _ := os.ReadDir(h.dir); len(files) != 0 {
		t.Fatalf("leftover artifacts: %v", files)
	}
}

// runMany runs n goroutines each performing calls CLI invocations.
func (h *harness) runMany(n, calls int, args func(i int) []string) {
	h.t.Helper()
	var wg sync.WaitGroup
	failures := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for c := 0; c < calls; c++ {
				res := h.run("", args(i)...)
				if res.code != 0 {
					failures <- fmt.Sprintf("goroutine %d call %d: exit %d: %s", i, c, res.code, res.stdout)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(failures)
	for f := range failures {
		h.t.Fatal(f)
	}
}
