package launcher_test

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
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agentlisp/internal/cli"
	"agentlisp/internal/client"
	"agentlisp/internal/launcher"
	"agentlisp/internal/proto"
	"agentlisp/internal/registry"
)

// A script execs this test binary (same PID) in place of SBCL. It exercises
// real setsid/signals, process exit/Wait, pipes, on-disk logs and Unix RPC.
func TestFakeSBCL(t *testing.T) {
	mode := os.Getenv("AL_LAUNCH_TEST_MODE")
	if mode == "" {
		return
	}
	pid := os.Getpid()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	if mode == "hang" {
		signal.Ignore(syscall.SIGTERM, syscall.SIGINT)
	} else {
		go func() {
			s := <-signals
			fmt.Fprintln(os.Stderr, "received", s)
			os.Exit(37)
		}()
	}
	if err := os.WriteFile(os.Getenv("AL_LAUNCH_TEST_PID"), []byte(strconv.Itoa(pid)), 0600); err != nil {
		t.Fatal(err)
	}
	fmt.Println("SBCL startup stdout")
	fmt.Fprintln(os.Stderr, "SBCL startup stderr")
	if mode == "crash" {
		fmt.Fprintln(os.Stderr, strings.Repeat("x", 64*1024), "specific boot failure")
		os.Exit(23)
	}
	if mode == "starting" {
		<-time.After(time.Minute)
		os.Exit(1)
	}
	id, sock, meta, err := registry.SocketPath(os.Getenv("AGENTLISP_DIR"), "fake", pid)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	info := proto.InfoResult{InstanceMeta: proto.InstanceMeta{V: 1, ID: id, PID: pid, Name: "fake", Socket: sock, Description: "from live info"}, Systems: []string{"agentlisp", "test-app"}}
	raw, _ := json.Marshal(info.InstanceMeta)
	if err := os.WriteFile(meta, raw, 0600); err != nil {
		t.Fatal(err)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		scan := bufio.NewScanner(c)
		for scan.Scan() {
			var q proto.Request
			if err := json.Unmarshal(scan.Bytes(), &q); err != nil {
				t.Fatal(err)
			}
			if mode == "hang" {
				<-time.After(time.Minute)
				os.Exit(1)
			}
			pong := proto.PingResult{ID: id, PID: pid, Name: "fake", Pong: true}
			if mode == "wrong-pid" {
				pong.PID++
			}
			var result any = pong
			if q.Op == "info" {
				result = info
			}
			raw, _ := json.Marshal(result)
			if err := json.NewEncoder(c).Encode(proto.Response{V: 1, ID: q.ID, OK: true, Result: raw}); err != nil {
				break
			}
			if q.Op == "shutdown" {
				c.Close()
				ln.Close()
				os.Exit(0)
			}
		}
		c.Close()
	}
}

func TestLaunchCLIHelper(t *testing.T) {
	if os.Getenv("AL_LAUNCH_TEST_CLI") != "1" {
		return
	}
	i := slices.Index(os.Args, "--")
	os.Exit(cli.Dispatch(os.Args[i+1:]))
}

func write(t *testing.T, path, text string, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), perm); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T, mode string) launcher.Options {
	t.Helper()
	// Use a short private path independent of the test name and $TMPDIR.
	dir, err := os.MkdirTemp("/tmp", "al-launch-")
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	pidfile := filepath.Join(work, "child.pid")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AL_LAUNCH_TEST_BINARY", exe)
	t.Setenv("AL_LAUNCH_TEST_PID", pidfile)
	t.Setenv("AL_LAUNCH_TEST_MODE", mode)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Cleanup(func() {
		// Fail-safe if a broken supervisor or a failed assertion left a helper.
		if pid := childPID(pidfile); pid > 1 && syscall.Kill(pid, 0) == nil {
			if cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil && bytes.Contains(cmdline, []byte("-test.run=^TestFakeSBCL$")) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	wrapper := filepath.Join(work, "fake sbcl")
	write(t, wrapper, "#!/bin/sh\nexec \"$AL_LAUNCH_TEST_BINARY\" '-test.run=^TestFakeSBCL$' -- \"$@\"\n", 0700)
	return launcher.Options{Name: "fake", SBCL: wrapper, Dir: dir, ReadyTimeout: 8 * time.Second, Detach: true}
}

func childPID(path string) int {
	data, _ := os.ReadFile(path)
	pid, _ := strconv.Atoi(string(data))
	return pid
}

func reaped(t *testing.T) {
	t.Helper()
	pid := childPID(os.Getenv("AL_LAUNCH_TEST_PID"))
	if pid <= 1 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		t.Fatalf("child %d was not reaped", pid)
	}
}

func noArtifacts(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("unexpected artifacts in runtime dir: %v, %v", files, err)
	}
}

func unexpectedReady(launcher.Result) error { return errors.New("unexpected readiness") }

func cliCmd(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Getenv("AL_LAUNCH_TEST_BINARY"), append([]string{"-test.run=^TestLaunchCLIHelper$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "AL_LAUNCH_TEST_CLI=1")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

func checkStatus(t *testing.T, err error, want int) {
	t.Helper()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != want {
		t.Fatalf("wanted exit %d: %v", want, err)
	}
}

func jsonFailure(t *testing.T, stdout []byte, code, message string) {
	t.Helper()
	var v struct {
		OK    *bool          `json:"ok"`
		Error proto.RPCError `json:"error"`
	}
	if err := json.Unmarshal(stdout, &v); err != nil || v.OK == nil || *v.OK || v.Error.Code != code || !strings.Contains(v.Error.Message, message) {
		t.Fatalf("invalid failure (%v), output: %.512s", err, stdout)
	}
}

func TestMissingOrInvalidSBCLAndJSONUsage(t *testing.T) {
	o := fixture(t, "crash")
	bad := filepath.Join(t.TempDir(), "unusable")
	for _, tc := range []struct {
		args          []string
		status        int
		code, message string
	}{
		{[]string{"--name", "fake", "--sbcl", bad}, 2, proto.ErrInvalidParams, "--sbcl"},
		{[]string{"--bogus"}, 2, proto.ErrInvalidParams, "bogus"},
		{[]string{"--name", "fake", "--sbcl", o.SBCL, "--ready-timeout=0"}, 2, proto.ErrInvalidParams, "positive"},
	} {
		args := append([]string{"launch", "--detach", "--dir", o.Dir}, tc.args...)
		out, err := cliCmd(t, append(args, "--json")...).Output()
		checkStatus(t, err, tc.status)
		jsonFailure(t, out, tc.code, tc.message)
		noArtifacts(t, o.Dir)
	}
	// LookPath succeeds but execve fails. The auto-created log must go away.
	write(t, bad, "not an executable format", 0700)
	o.SBCL = bad
	rc, problem := launcher.Run(t.Context(), o, nil, unexpectedReady)
	if rc != 5 || problem == nil || !strings.Contains(problem.Message, "start SBCL") {
		t.Fatal(rc, problem)
	}
	noArtifacts(t, o.Dir)
}

func TestStartupFailureIsFastBoundedAndSingleJSON(t *testing.T) {
	for _, detach := range []bool{false, true} {
		t.Run(fmt.Sprint("detach=", detach), func(t *testing.T) {
			o := fixture(t, "crash")
			args := []string{"--json", "launch", "--name", "fake", "--dir", o.Dir, "--sbcl", o.SBCL, "--ready-timeout=20s"}
			want := 23 // foreground preserves real code, even before readiness
			if detach {
				args = append(args, "--detach")
				want = 1
			}
			start := time.Now()
			out, err := cliCmd(t, append(args, "--", "--eval", `(error "boot fail")`)...).Output()
			checkStatus(t, err, want)
			jsonFailure(t, out, proto.ErrEvalError, "specific boot failure")
			if time.Since(start) > 3*time.Second || len(out) > 18000 {
				t.Fatal("late/unbounded failure", time.Since(start), len(out))
			}
			reaped(t)
			noArtifacts(t, o.Dir)
		})
	}
	// A caller-selected log is preserved and its old data is not a diagnostic.
	o := fixture(t, "crash")
	o.LogFile = filepath.Join(t.TempDir(), "requested.log")
	write(t, o.LogFile, "previous-run-secret\n", 0600)
	_, problem := launcher.Run(t.Context(), o, nil, unexpectedReady)
	log, err := os.ReadFile(o.LogFile)
	if err != nil || !strings.HasPrefix(string(log), "previous-run-secret") || !strings.Contains(string(log), "specific boot failure") || problem == nil || strings.Contains(problem.Message, "previous-run-secret") {
		t.Fatal(err, problem)
	}
}

func TestTimeoutKillsAndReapsEvenIgnoringTERM(t *testing.T) {
	o := fixture(t, "hang")
	o.ReadyTimeout = 400 * time.Millisecond
	rc, problem := launcher.Run(t.Context(), o, nil, unexpectedReady)
	if rc != 4 || problem == nil || problem.Code != proto.ErrTimeout || !strings.Contains(problem.Message, "startup stderr") {
		t.Fatal(rc, problem)
	}
	reaped(t)
	noArtifacts(t, o.Dir)
}

func TestInterruptedStartupReapsBeforeReturning(t *testing.T) {
	o := fixture(t, "starting")
	signals := make(chan os.Signal, 1)
	returned := make(chan struct{})
	var rc int
	var problem *proto.RPCError
	go func() { rc, problem = launcher.Run(t.Context(), o, signals, unexpectedReady); close(returned) }()
	deadline := time.Now().Add(3 * time.Second)
	for childPID(os.Getenv("AL_LAUNCH_TEST_PID")) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	signals <- syscall.SIGINT
	<-returned
	if rc != 130 || problem == nil || !strings.Contains(problem.Message, "received interrupt") {
		t.Fatal(rc, problem)
	}
	reaped(t)
	noArtifacts(t, o.Dir)
}

func TestDetachReportsLiveInfoSecureLogAndKeepsChild(t *testing.T) {
	o := fixture(t, "ready")
	o.Systems = []string{"test-app"}
	var r launcher.Result
	rc, problem := launcher.Run(t.Context(), o, nil, func(x launcher.Result) error { r = x; return nil })
	if rc != 0 || problem != nil || r.Description != "from live info" || r.PID != childPID(os.Getenv("AL_LAUNCH_TEST_PID")) || !slices.Contains(r.Systems, "test-app") {
		t.Fatal(r, rc, problem)
	}
	if pgid, err := syscall.Getpgid(r.PID); err != nil || pgid != r.PID {
		t.Fatal("child not isolated", pgid, err)
	}
	st, err := os.Stat(r.LogFile)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("missing/insecure detached log", st, err)
	}
	log, err := os.ReadFile(r.LogFile)
	if err != nil || !strings.Contains(string(log), "startup stdout") || !strings.Contains(string(log), "startup stderr") {
		t.Fatal(string(log), err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := client.Call(ctx, r.Socket, "shutdown", proto.ShutdownParams{ExitProcess: true}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Second); syscall.Kill(r.PID, 0) == nil && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	reaped(t)
}

func TestWrongIdentityOrFailedHandoffRollsBack(t *testing.T) {
	for _, mode := range []string{"wrong-pid", "ready"} {
		t.Run(mode, func(t *testing.T) {
			o := fixture(t, mode)
			called := false
			rc, problem := launcher.Run(t.Context(), o, nil, func(launcher.Result) error { called = true; return io.ErrClosedPipe })
			if rc != 5 || problem == nil || called != (mode == "ready") {
				t.Fatal(rc, problem, called)
			}
			reaped(t)
			noArtifacts(t, o.Dir)
		})
	}
}

func TestForegroundReadyJSONThenSignalReturnsActualExit(t *testing.T) {
	o := fixture(t, "ready")
	cmd := cliCmd(t, "launch", "--name", "fake", "--sbcl", o.SBCL, "--dir", o.Dir, "--json")
	stderr := new(bytes.Buffer)
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Signal(syscall.SIGTERM)
			cmd.Wait()
		}
	}()
	reader := bufio.NewReader(stdout)
	first, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(first, &got); err != nil || got["id"] == nil || got["pid"] == nil || got["socket"] == nil || got["description"] != "from live info" || got["log_file"] != "" || got["result"] != nil {
		t.Fatalf("readiness is not a flattened InfoResult: %s (%v)", first, err)
	}
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(reader)
	if err != nil || len(bytes.TrimSpace(rest)) != 0 {
		t.Fatal("extra stdout", string(rest), err)
	}
	checkStatus(t, cmd.Wait(), 37)
	if !strings.Contains(stderr.String(), "startup stdout") || !strings.Contains(stderr.String(), "received interrupt") {
		t.Fatal(stderr.String())
	}
	reaped(t)
}

// The process supervisor above doesn't need SBCL installed. When available,
// additionally use the real reader/ASDF with hermetic miniature systems. This
// does not require the repository's Lisp server to be implemented or installed.
func realSBCL(t *testing.T) (launcher.Options, string) {
	t.Helper()
	path, err := exec.LookPath("sbcl")
	if err != nil {
		t.Skip("optional SBCL reader/ASDF checks: sbcl not installed")
	}
	o := fixture(t, "unused")
	o.SBCL, o.NoUserinit = path, true
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", root)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("CL_SOURCE_REGISTRY", "(:source-registry :ignore-inherited-configuration)")
	t.Setenv("ASDF_OUTPUT_TRANSLATIONS", "(:output-translations :enable-user-cache :ignore-inherited-configuration)")
	t.Setenv("AGENTLISP_LISP_DIR", "")
	o.ExtraArgs = []string{"--no-sysinit"}
	return o, root
}

func TestRealReaderPreservesLiteralDataAndNativePaths(t *testing.T) {
	o, root := realSBCL(t)
	// Quotes, repeated/trailing backslashes, newlines, Unicode, and strings that
	// would become executable forms under unsafe concatenation.
	payload := "Ä☃\t\n\\\\\") (error \"INJECTED\") (list \"\\"
	source, project := `bridge 雪\?[*]"`, `project ☃\[x]*?"`
	for _, dir := range []string{source, project} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(source, "agentlisp.asd"), `(asdf:defsystem "agentlisp" :components ((:file "bridge")))`, 0600)
	write(t, filepath.Join(source, "bridge.lisp"), `(defpackage :agentlisp (:use :cl) (:export :start :wait))
(in-package :agentlisp)
(defun start (&key name description project-root hints tags socket-dir capture-output)
 (let ((expected (sb-ext:posix-getenv "AL_LAUNCH_EXPECT_TEXT")))
   (assert (every (lambda (item) (equal expected item)) (list name description hints)))
   (assert (equal tags (list "" expected)))
   (assert (equal project-root (sb-ext:posix-getenv "AL_LAUNCH_EXPECT_PROJECT")))
   (assert (equal socket-dir (sb-ext:posix-getenv "AGENTLISP_DIR")))
   (assert (equal project-root (string-right-trim "/" (sb-ext:native-namestring (uiop:getcwd)))))
   (assert capture-output)
   (assert (eq (symbol-value (find-symbol "*EXTRA-RAN*" "CL-USER")) :yes))
   (assert (member "test-app" (asdf:already-loaded-systems) :test #'equal))
   (assert (member "literal-user-arg" sb-ext:*posix-argv* :test #'equal))
   (format *error-output* "~&ALL-LITERAL-DATA-VERIFIED~%")
   (finish-output *error-output*)
   (sb-ext:exit :code 31)))
(defun wait () (error "test bridge must exit from start"))`, 0600)
	write(t, filepath.Join(project, "test-app.asd"), `(asdf:defsystem "test-app")`, 0600)
	t.Setenv("AGENTLISP_LISP_DIR", source) // relative to CLI, not child's --project
	t.Setenv("AL_LAUNCH_EXPECT_TEXT", payload)
	t.Setenv("AL_LAUNCH_EXPECT_PROJECT", filepath.Join(root, project))
	o.Name, o.Description, o.Hints = payload, payload, payload
	o.Tags, o.Systems = []string{"", payload}, []string{"test-app"}
	o.Project, o.Dir, o.Detach = project, filepath.Join(o.Dir, `run\?[*]"`), false
	o.ExtraArgs = []string{"--dynamic-space-size", "512", "--no-sysinit", "--eval", "(defparameter cl-user::*extra-ran* :yes)", "--end-toplevel-options", "literal-user-arg"}
	rc, problem := launcher.Run(t.Context(), o, nil, unexpectedReady)
	if rc != 31 || problem == nil || !strings.Contains(problem.Message, "ALL-LITERAL-DATA-VERIFIED") {
		t.Fatal(rc, problem)
	}
}

func TestRealASDFDiscoveryAndMissingSource(t *testing.T) {
	for _, installed := range []bool{false, true} {
		t.Run(fmt.Sprint("installed=", installed), func(t *testing.T) {
			o, root := realSBCL(t)
			message := "Cannot load agentlisp Lisp sources"
			if installed {
				// An invalid env candidate is skipped. When both install paths
				// contain an ASD, the standard Common Lisp source path wins.
				t.Setenv("AGENTLISP_LISP_DIR", filepath.Join(root, "missing"))
				for dir, marker := range map[string]string{".local/share/common-lisp/source/agentlisp": "standard source chosen", "quicklisp/local-projects/agentlisp": "wrong precedence"} {
					if err := os.MkdirAll(dir, 0700); err != nil {
						t.Fatal(err)
					}
					write(t, filepath.Join(dir, "agentlisp.asd"), `(error "`+marker+`")`, 0600)
				}
				message = "standard source chosen"
			}
			rc, problem := launcher.Run(t.Context(), o, nil, unexpectedReady)
			if rc != 2 || problem == nil || !strings.Contains(problem.Message, message) || !strings.Contains(problem.Message, "AGENTLISP_LISP_DIR") {
				t.Fatal(rc, problem)
			}
			noArtifacts(t, o.Dir)
		})
	}
}
