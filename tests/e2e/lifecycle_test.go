package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestGuiDispatchScenario verifies the Waterflow-style main-thread pattern:
// dispatched evals run on the mock UI thread, off-thread RPCs stay fast
// while it is blocked, and a timed-out dispatched thunk is cancelled as
// stale work that the UI thread later refuses to execute.
func TestGuiDispatchScenario(t *testing.T) {
	h := newHarness(t)
	cmd := h.startTrackedSBCL(fixturePath("gui-dispatch.lisp"), nil, "GUI-READY", 20*time.Second)
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

	wantEval(h, "gui", "(sb-thread:thread-name sb-thread:*current-thread*)", "\"mock-ui-thread\"")

	if r := h.jsonCall(0, "action", "gui", "pause-ui", "--json"); r["ok"] != true {
		t.Fatalf("pause-ui: %v", r)
	}

	// The UI thread now sleeps four seconds BEFORE running this thunk; the
	// caller's deadline expires first and the thunk becomes stale work.
	doomed := h.jsonCall(4, "eval", "gui", "(incf gui-fixture::*stale-runs*)", "--timeout", "400ms", "--json")
	if e := rpcError(doomed); e["code"] != "TIMEOUT" {
		t.Fatalf("want TIMEOUT, got %v", e)
	}

	// Off-thread operations keep answering while the UI thread is blocked.
	start := time.Now()
	for _, args := range [][]string{
		{"ping", "gui", "--json"},
		{"info", "gui", "--json"},
		{"logs", "gui", "--json"},
	} {
		if r := h.jsonCall(0, args...); r["ok"] != true {
			t.Fatalf("%v while UI paused: %v", args, r)
		}
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("off-thread RPCs took %s while UI paused", d)
	}

	// Give the UI thread time to wake, drain and SKIP the cancelled thunk.
	time.Sleep(4 * time.Second)
	wantEval(h, "gui", "gui-fixture::*stale-runs*", "0")
	wantEval(h, "gui", "(+ 1 1)", "2")

	h.stopByName("gui", cmd)
}

// stopByName stops a server started by a raw fixture child (not via launch).
func (h *harness) stopByName(name string, cmd *exec.Cmd) {
	h.t.Helper()
	res := h.run("", "stop", name, "--exit", "--json")
	if res.code != 0 {
		h.t.Fatalf("stop %s failed: %s %s", name, res.stdout, res.stderr)
	}
	h.awaitExit(cmd, 5*time.Second)
	socks, _ := filepath.Glob(filepath.Join(h.dir, "*.sock"))
	if len(socks) != 0 {
		h.t.Fatalf("socket files remain: %v", socks)
	}
}

// TestCrashRecoveryAndPrune kills an instance with SIGKILL, then verifies
// discovery classifies it as stale (never auto-deleted), dry-run prune lists
// it without removing files, prune removes only the confirmed-dead entry,
// and a frozen (SIGSTOP) live instance is never touched.
func TestCrashRecoveryAndPrune(t *testing.T) {
	h := newHarness(t)
	crashy := h.launch("--name", "crashy", "--no-userinit")
	healthy := h.launch("--name", "healthy", "--no-userinit")
	crashID, _ := crashy["id"].(string)
	healthyID, _ := healthy["id"].(string)
	crashPID := int(crashy["pid"].(float64))
	healthyPID := int(healthy["pid"].(float64))

	if err := syscall.Kill(crashPID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	h.awaitGone(crashPID, 5*time.Second)

	live := h.jsonList(t, "list", "--json")
	if len(live) != 1 || live[0]["name"] != "healthy" {
		t.Fatalf("default list must omit the dead instance: %v", live)
	}
	all := h.jsonList(t, "list", "--include-stale", "--json")
	if len(all) != 2 {
		t.Fatalf("include-stale must show both: %v", all)
	}
	states := map[string]string{}
	for _, e := range all {
		states[e["name"].(string)], _ = e["status"].(string)
	}
	if states["crashy"] != "stale" || states["healthy"] != "live" {
		t.Fatalf("states: %v", states)
	}

	dry := h.jsonList(t, "prune", "--dry-run", "--json")
	if len(dry) != 1 || dry[0]["id"] != crashID {
		t.Fatalf("dry-run prune: %v", dry)
	}
	for _, ext := range []string{".sock", ".json"} {
		if _, err := os.Lstat(filepath.Join(h.dir, crashID+ext)); err != nil {
			t.Fatalf("dry-run deleted %s: %v", ext, err)
		}
	}

	// Freeze the live instance: its socket still accepts (backlog) but the
	// probe times out, so it is "unresponsive" and must never be pruned.
	if err := syscall.Kill(healthyPID, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // let the stop take effect
	pruned := h.jsonList(t, "prune", "--json")
	if len(pruned) != 1 || pruned[0]["id"] != crashID {
		t.Fatalf("prune removed more than the dead entry: %v", pruned)
	}
	if len(pruned[0]["files"].([]any)) != 2 {
		t.Fatalf("prune must remove .sock and .json: %v", pruned[0])
	}
	for _, ext := range []string{".sock", ".json"} {
		if _, err := os.Lstat(filepath.Join(h.dir, crashID+ext)); !os.IsNotExist(err) {
			t.Fatalf("crashy %s not removed", ext)
		}
		if _, err := os.Lstat(filepath.Join(h.dir, healthyID+ext)); err != nil {
			t.Fatalf("healthy %s was touched: %v", ext, err)
		}
	}

	// After resuming, the healthy instance is plain "live" and a second
	// prune (now with a live entry present) still removes nothing.
	if err := syscall.Kill(healthyPID, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	if r := h.jsonCall(0, "ping", "healthy", "--json"); r["ok"] != true {
		t.Fatalf("healthy did not resume: %v", r)
	}
	if again := h.jsonList(t, "prune", "--json"); len(again) != 0 {
		t.Fatalf("prune with only live instances removed: %v", again)
	}
	h.stop(healthy)
}

func (h *harness) jsonList(t *testing.T, args ...string) []map[string]any {
	t.Helper()
	res := h.run("", args...)
	if res.code != 0 {
		t.Fatalf("%v failed: %s %s", args, res.stdout, res.stderr)
	}
	var v []map[string]any
	if err := json.Unmarshal([]byte(res.stdout), &v); err != nil {
		t.Fatalf("%v: stdout is not a JSON array: %v\n%s", args, err, res.stdout)
	}
	return v
}

// TestDuplicateNamesAndConcurrency launches two instances with the same
// name, verifies ambiguity errors and exact id/pid resolution, then runs
// 100 concurrent evals through the CLI against one instance.
func TestDuplicateNamesAndConcurrency(t *testing.T) {
	h := newHarness(t)
	first := h.launch("--name", "dup", "--no-userinit")
	second := h.launch("--name", "dup", "--no-userinit")
	id1, _ := first["id"].(string)
	id2, _ := second["id"].(string)
	pid1 := int(first["pid"].(float64))
	pid2 := int(second["pid"].(float64))
	if id1 == id2 || pid1 == pid2 {
		t.Fatalf("ids/pids collided: %v %v", first, second)
	}

	r := h.jsonCall(3, "eval", "dup", "(+ 1 1)", "--json")
	e := rpcError(r)
	if e["code"] != "TARGET_AMBIGUOUS" {
		t.Fatalf("want TARGET_AMBIGUOUS, got %v", e)
	}
	matches, _ := e["matches"].([]any)
	if len(matches) != 2 {
		t.Fatalf("ambiguous matches: %v", e)
	}
	ids := map[string]bool{}
	for _, m := range matches {
		if mm, ok := m.(map[string]any); ok {
			ids[mm["id"].(string)] = true
		}
	}
	if !ids[id1] || !ids[id2] {
		t.Fatalf("matches must list both ids: %v", ids)
	}

	wantEval(h, id1, "(+ 1 1)", "2")
	wantEval(h, strconv.Itoa(pid2), "(+ 1 1)", "2")

	// 20 concurrent clients x 5 sequential evals = 100 RPCs, all must pass.
	h.runMany(20, 5, func(int) []string {
		return []string{"eval", id1, "(+ 20 22)", "--json"}
	})
	wantEval(h, id1, "(+ 21 21)", "42") // server fully healthy afterwards

	h.stop(first)
	h.stop(second)
}

// TestSaveLispAndDieDump proves *save-hooks* stop the build-time server and
// unlink its files, and the dumped executable starts a fresh runtime server
// that answers discovery, ping and shutdown.
func TestSaveLispAndDieDump(t *testing.T) {
	h := newHarness(t)
	dump := filepath.Join(h.home, "dumped-app")
	cmd := h.startTrackedSBCL(fixturePath("dump-image.lisp"),
		[]string{"AL_DUMP_PATH=" + dump}, "BUILD-TIME-READY", 20*time.Second)

	// The build-time server must answer while the script holds it open.
	if r := h.jsonCall(0, "ping", "buildtime", "--json"); r["ok"] != true {
		t.Fatalf("buildtime ping: %v", r)
	}
	h.awaitExit(cmd, 60*time.Second)

	buildID := fmt.Sprintf("buildtime-%d", cmd.Process.Pid)
	for _, ext := range []string{".sock", ".json"} {
		if _, err := os.Lstat(filepath.Join(h.dir, buildID+ext)); !os.IsNotExist(err) {
			t.Fatalf("build-time registry file %s survived the dump", ext)
		}
	}
	if st, err := os.Stat(dump); err != nil || st.Size() < 1024*1024 {
		t.Fatalf("dumped executable missing or tiny: %v %v", st, err)
	}

	runtimeCmd := exec.Command(dump)
	runtimeCmd.Env = h.env
	stderr := &lockedBuffer{}
	runtimeCmd.Stderr = stderr
	stdout, err := runtimeCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := runtimeCmd.Start(); err != nil {
		t.Fatalf("dumped app failed to start: %v", err)
	}
	h.cmds = append(h.cmds, runtimeCmd)
	found := make(chan error, 1)
	go func() {
		scan := bufio.NewScanner(stdout)
		for scan.Scan() {
			if strings.Contains(scan.Text(), "RUNTIME-READY") {
				found <- nil
			}
		}
		found <- fmt.Errorf("stdout ended before RUNTIME-READY")
	}()
	select {
	case err := <-found:
		if err != nil {
			t.Fatalf("%v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("dumped app did not become ready; stderr: %s", stderr.String())
	}

	if r := h.jsonCall(0, "ping", "runtime", "--json"); r["ok"] != true {
		t.Fatalf("runtime ping: %v", r)
	}
	h.stopByName("runtime", runtimeCmd)
}
