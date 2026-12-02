// Package launcher starts an SBCL image and verifies its live RPC identity before
// reporting readiness. The parent owns the child until readiness is reported.
package launcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"agentlisp/internal/client"
	"agentlisp/internal/proto"
	"agentlisp/internal/registry"
)

const (
	DefaultReadyTimeout = 20 * time.Second
	stopGrace           = 2 * time.Second
	logTailBytes        = 16 * 1024
	// Private bootstrap status for failing to load the bridge, not an app error.
	sourceErrorStatus = 78
)

type Options struct {
	Name, Description, Project, Hints string
	SBCL, Dir, LogFile                string
	Tags, Systems, ExtraArgs          []string
	Detach, NoUserinit                bool
	ReadyTimeout                      time.Duration
	Stdin, Stdout, Stderr             *os.File // foreground streams; nil discards
}

// Result is the info RPC snapshot itself, not another RPC envelope. LogFile is
// empty for an unlogged foreground run; otherwise it is an absolute path.
type Result struct {
	proto.InfoResult
	LogFile string `json:"log_file"`
}

// CL string literals quote only the double quote and the escape character.
// Go/JSON \n and \u escapes do not have those meanings in the CL reader.
func clString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func clList(stringsToQuote []string) string {
	var b strings.Builder
	b.WriteString("(list")
	for _, s := range stringsToQuote {
		b.WriteByte(' ')
		b.WriteString(clString(s))
	}
	b.WriteByte(')')
	return b.String()
}

// A Lisp string is not yet a literal filesystem pathname. E.g. pathname or #P
// would interpret wildcard characters and backslashes in a valid Unix path.
func nativePath(path string) string {
	return "(sb-ext:parse-native-namestring " + clString(path) + ")"
}

// An empty result deliberately leaves resolution to this image's ASDF registry.
func findASD(envDir, executable, home string) string {
	dirs := []string{envDir}
	if executable != "" {
		dirs = append(dirs, filepath.Dir(executable))
	}
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".local/share/common-lisp/source/agentlisp"), filepath.Join(home, "quicklisp/local-projects/agentlisp"))
	}
	for _, dir := range dirs {
		if dir != "" {
			path, err := filepath.Abs(filepath.Join(dir, "agentlisp.asd"))
			if err == nil {
				if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
					return path
				}
			}
		}
	}
	return ""
}

func bootstrap(o Options, asd string) []string {
	args := []string{"--noinform"}
	// Runtime flags (e.g. --core) MUST precede toplevel flags. SBCL processes
	// --disable-debugger and --no-userinit before executing the ordered forms.
	extra, user := o.ExtraArgs, []string(nil)
	if i := slices.Index(extra, "--end-toplevel-options"); i >= 0 {
		extra, user = extra[:i], extra[i:]
	}
	args = append(args, extra...)
	args = append(args, "--disable-debugger")
	if o.NoUserinit {
		args = append(args, "--no-userinit")
	}
	eval := func(form string) { args = append(args, "--eval", form) }
	// Separate --eval arguments make newly loaded packages available to the
	// reader of each subsequent form. Never interpolate shell source or #. forms.
	eval("(require :asdf)")
	if o.Project != "" {
		dir := strings.TrimRight(o.Project, "/") + "/"
		eval("(pushnew " + nativePath(dir) + " asdf:*central-registry* :test #'equal)")
	}
	var loadASD string
	if asd != "" {
		loadASD = "(asdf:load-asd " + nativePath(asd) + ") "
	}
	eval(fmt.Sprintf(`(handler-case (progn %s(asdf:load-system "agentlisp"))
 (error (c) (format *error-output* "~&Cannot load agentlisp Lisp sources: ~A~%%Set AGENTLISP_LISP_DIR to the directory containing agentlisp.asd, or run make install-lisp.~%%" c)
 (finish-output *error-output*) (sb-ext:exit :code %d)))`, loadASD, sourceErrorStatus))
	if len(o.Systems) != 0 {
		// No QL reader prefix: a stock SBCL only needs bundled ASDF. Prefer
		// local ASDF systems, allowing Quicklisp to resolve others if installed.
		eval(`(let* ((ql (find-package "QL")) (quickload (and ql (find-symbol "QUICKLOAD" ql))))
 (dolist (system ` + clList(o.Systems) + `)
  (handler-case
      (if (and quickload (fboundp quickload) (not (asdf:find-system system nil)))
          (funcall quickload system) (asdf:load-system system))
    (error (c) (format *error-output* "~&Failed to load system ~S: ~A~%" system c)
               (finish-output *error-output*) (sb-ext:exit :code 1)))))`)
	}
	start := "(agentlisp:start :name " + clString(o.Name) + " :description " + clString(o.Description) +
		" :hints " + clString(o.Hints) + " :tags " + clList(o.Tags) + " :socket-dir " + clString(o.Dir)
	if o.Project != "" {
		start += " :project-root " + clString(o.Project)
	}
	eval(start + " :capture-output t)")
	eval("(agentlisp:wait)")
	eval("(sb-ext:exit :code 0)")
	return append(args, user...)
}

// prepare resolves all relative paths against the caller's directory before
// changing the child's cwd. In particular --sbcl ./wrapper and --log remain
// caller-relative, and --dir does not mutate the launching process environment.
func prepare(o *Options) (*exec.Cmd, error) {
	if o.Name == "" {
		return nil, errors.New("--name requires a nonempty instance name")
	}
	if o.ReadyTimeout <= 0 {
		return nil, errors.New("--ready-timeout must be positive")
	}
	if slices.Contains(o.Systems, "") {
		return nil, errors.New("--system requires a nonempty ASDF system name")
	}
	path, err := exec.LookPath(o.SBCL)
	if err != nil {
		return nil, fmt.Errorf("cannot execute SBCL %q: %w; install SBCL or pass --sbcl PATH", o.SBCL, err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if o.Project != "" {
		o.Project, err = filepath.Abs(o.Project)
		if err != nil {
			return nil, err
		}
		st, err := os.Stat(o.Project)
		if err != nil {
			return nil, fmt.Errorf("--project: %w", err)
		}
		if !st.IsDir() {
			return nil, fmt.Errorf("--project is not a directory: %q", o.Project)
		}
	}
	if o.Dir == "" {
		o.Dir, err = registry.RuntimeDir()
	} else {
		o.Dir, err = filepath.Abs(o.Dir)
	}
	if err != nil {
		return nil, err
	}
	if o.LogFile != "" {
		o.LogFile, err = filepath.Abs(o.LogFile)
		if err != nil {
			return nil, err
		}
	}
	exe, _ := os.Executable()
	home, _ := os.UserHomeDir()
	cmd := exec.Command(path, bootstrap(*o, findASD(os.Getenv("AGENTLISP_LISP_DIR"), exe, home))...)
	cmd.Dir = o.Project
	cmd.Env = append(cmd.Environ(), "AGENTLISP_DIR="+o.Dir)
	if o.Detach {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		// nil stdin is /dev/null. A detached child must not own a pipe to Go.
	} else {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if o.Stdin != nil {
			cmd.Stdin = o.Stdin
		}
		// Don't wait indefinitely on a pipe inherited by a subprocess.
		cmd.WaitDelay = 250 * time.Millisecond
	}
	return cmd, nil
}

type output struct {
	file   *os.File
	offset int64  // ignore existing log data when reporting a failed new launch
	tail   []byte // foreground stderr only; single writer, read after cmd.Wait
}

func (out *output) Write(p []byte) (int, error) {
	n := len(p)
	if n >= logTailBytes {
		out.tail = append(out.tail[:0], p[n-logTailBytes:]...)
	} else {
		if excess := len(out.tail) + n - logTailBytes; excess > 0 {
			out.tail = out.tail[:copy(out.tail, out.tail[excess:])]
		}
		out.tail = append(out.tail, p...)
	}
	return n, nil
}

func (out *output) diagnostic() string {
	if out.file == nil {
		return strings.TrimSpace(string(out.tail))
	}
	st, err := out.file.Stat()
	if err != nil {
		return ""
	}
	start := max(out.offset, st.Size()-logTailBytes)
	b := make([]byte, max(0, st.Size()-start))
	n, _ := out.file.ReadAt(b, start)
	return strings.TrimSpace(string(b[:n]))
}

func setOutput(cmd *exec.Cmd, o *Options) (*output, error) {
	out := new(output)
	if o.Detach || o.LogFile != "" {
		var f *os.File
		var err error
		if o.LogFile == "" {
			f, err = os.CreateTemp(o.Dir, registry.Slugify(o.Name)+"-*.log")
		} else {
			f, err = os.OpenFile(o.LogFile, os.O_CREATE|os.O_RDWR|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
		}
		if err != nil {
			return nil, err
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		if !st.Mode().IsRegular() {
			f.Close()
			return nil, fmt.Errorf("log is not a regular file: %q", f.Name())
		}
		out.file, out.offset, o.LogFile = f, st.Size(), f.Name()
		if o.Detach {
			cmd.Stdout, cmd.Stderr = f, f
			return out, nil
		}
	}
	// Explicitly check for nil *os.File before converting to an io.Writer.
	var stdout, stderr io.Writer = io.Discard, io.Discard
	if o.Stdout != nil {
		stdout = o.Stdout
	}
	if o.Stderr != nil {
		stderr = o.Stderr
	}
	if out.file != nil {
		cmd.Stdout, cmd.Stderr = io.MultiWriter(stdout, out.file), io.MultiWriter(stderr, out.file)
	} else {
		cmd.Stdout, cmd.Stderr = stdout, io.MultiWriter(out, stderr)
	}
	return out, nil
}

type child struct {
	cmd  *exec.Cmd
	done chan struct{} // closing publishes ProcessState; Wait is called exactly once
}

func (p *child) reap() {
	_ = p.cmd.Wait()
	close(p.done)
}

func (p *child) exitStatus() int {
	if state := p.cmd.ProcessState; state != nil {
		if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		if rc := state.ExitCode(); rc >= 0 {
			return rc
		}
	}
	return proto.ExitTransport
}

// Both modes have a private process group, so a wrapper/ASDF subprocess also
// receives the shutdown signal. Never return from failure with an unwaited SBCL.
func (p *child) terminate(sig syscall.Signal) {
	select {
	case <-p.done:
		return
	default:
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, sig)
	timer := time.NewTimer(stopGrace)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		_ = p.cmd.Process.Kill() // even if the child has changed process groups
		<-p.done
	}
}

func rpc(ctx context.Context, c *client.Conn, op string, dest any) error {
	r, err := c.Do(ctx, op, nil)
	if err != nil {
		return err
	}
	if !r.OK {
		return fmt.Errorf("%s: %s: %s", op, r.Error.Code, r.Error.Message)
	}
	return json.Unmarshal(r.Result, dest)
}

func probe(ctx context.Context, id, sock string, pid int, systems []string) (proto.InfoResult, error) {
	var info proto.InfoResult
	pingCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	c, err := client.Dial(pingCtx, sock)
	if err != nil {
		return info, err
	}
	defer c.Close()
	var ping proto.PingResult
	if err := rpc(pingCtx, c, "ping", &ping); err != nil {
		return info, err
	}
	if !ping.Pong || ping.PID != pid || ping.ID != id {
		return info, errors.New("ping did not identify the launched SBCL process")
	}
	if err := rpc(ctx, c, "info", &info); err != nil {
		return info, err
	}
	if info.V != proto.ProtocolVersion || info.ID != id || info.PID != pid || info.Socket != sock {
		return info, errors.New("info did not identify the expected instance and socket")
	}
	for _, want := range systems {
		if !slices.ContainsFunc(info.Systems, func(s string) bool { return strings.EqualFold(s, want) }) {
			return info, fmt.Errorf("requested system %q missing from info", want)
		}
	}
	return info, nil
}

func waitInfo(ctx context.Context, id, sock string, pid int, systems []string) (proto.InfoResult, error) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		info, err := probe(ctx, id, sock, pid, systems)
		if ctx.Err() != nil {
			return info, ctx.Err()
		}
		if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, context.DeadlineExceeded) {
			return info, err
		}
		select {
		case <-ctx.Done():
			return info, ctx.Err()
		case <-ticker.C:
		}
	}
}

func failure(status int, code, message string) (int, *proto.RPCError) {
	return status, &proto.RPCError{Code: code, Message: message}
}

func withLog(message string, out *output) string {
	if tail := out.diagnostic(); tail != "" {
		message += "\n" + tail
	}
	return message
}

func earlyExit(p *child, out *output, detach bool) (int, *proto.RPCError) {
	rc := p.exitStatus()
	msg := withLog(fmt.Sprintf("SBCL exited before readiness (status %d)", rc), out)
	if rc == sourceErrorStatus && strings.Contains(msg, "Set AGENTLISP_LISP_DIR") {
		return failure(proto.ExitUsage, proto.ErrInvalidParams, msg)
	}
	if rc == 0 || detach {
		rc = proto.ExitRemoteError
	}
	return failure(rc, proto.ErrEvalError, msg)
}

// removeStale only considers the two exact filenames derived for *this* child,
// after reaping it and confirming protocol §1.4's socket and PID conditions.
// Other instances (including other dead instances) are never pruned here.
func removeStale(pid int, sock, meta string) {
	if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return
	}
	c, err := net.DialTimeout("unix", sock, 50*time.Millisecond)
	if err == nil {
		c.Close()
		return
	}
	if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED) {
		return
	}
	for _, path := range []string{meta, sock} {
		st, err := os.Lstat(path)
		if err == nil && (path == meta && st.Mode().IsRegular() || path == sock && st.Mode()&os.ModeSocket != 0) {
			_ = os.Remove(path)
		}
	}
}

// Run calls ready exactly once on success; a failed report still rolls back the
// child. Before readiness problems are returned for CLI serialization. After a
// successful foreground report only the real process exit status is returned,
// so callers never need to emit two JSON documents. signals may be nil.
func Run(ctx context.Context, o Options, signals <-chan os.Signal, ready func(Result) error) (int, *proto.RPCError) {
	cmd, err := prepare(&o)
	if err != nil {
		return failure(proto.ExitUsage, proto.ErrInvalidParams, err.Error())
	}
	if err := registry.EnsureRuntimeDir(o.Dir); err != nil {
		return failure(proto.ExitTransport, proto.ErrTransport, err.Error())
	}
	if err := ctx.Err(); err != nil {
		return failure(proto.ExitTransport, proto.ErrTransport, err.Error())
	}
	autoLog := o.Detach && o.LogFile == ""
	out, err := setOutput(cmd, &o)
	if err != nil {
		return failure(proto.ExitTransport, proto.ErrTransport, "startup log: "+err.Error())
	}
	if out.file != nil {
		defer func() {
			// Only an unpublished, automatically created log is ours to unlink.
			// Do not remove a replacement at that filename or an explicit --log.
			if autoLog {
				original, err := out.file.Stat()
				current, statErr := os.Lstat(o.LogFile)
				if err == nil && statErr == nil && os.SameFile(original, current) {
					_ = os.Remove(o.LogFile)
				}
			}
			out.file.Close() // child inherited a separate descriptor in detach mode
		}()
	}
	if err := cmd.Start(); err != nil {
		return failure(proto.ExitTransport, proto.ErrTransport, "start SBCL: "+err.Error())
	}
	p := &child{cmd: cmd, done: make(chan struct{})}
	go p.reap() // continues reaping detached children in long-lived callers
	pid := cmd.Process.Pid
	id, sock, meta, err := registry.SocketPath(o.Dir, o.Name, pid)
	if err != nil {
		p.terminate(syscall.SIGTERM)
		return failure(proto.ExitTransport, proto.ErrTransport, err.Error())
	}
	owned := true
	defer func() {
		if owned {
			p.terminate(syscall.SIGTERM)
			removeStale(pid, sock, meta)
		}
	}()

	// Concurrent child.Wait, RPC readiness and signal handling. Cancel and join
	// the probe even when the child crashes in the middle of an info request.
	startCtx, cancel := context.WithTimeout(ctx, o.ReadyTimeout)
	var info proto.InfoResult
	var probeErr error
	probed := make(chan struct{})
	go func() {
		info, probeErr = waitInfo(startCtx, id, sock, pid, o.Systems)
		close(probed)
	}()
	defer func() { cancel(); <-probed }()
	onSignal := func(sig os.Signal) (int, *proto.RPCError) {
		p.terminate(sig.(syscall.Signal))
		rc := p.exitStatus()
		if rc == 0 || o.Detach {
			rc = 128 + int(sig.(syscall.Signal))
		}
		return failure(rc, proto.ErrTargetDisconnected, withLog("launch interrupted by "+sig.String(), out))
	}
	select {
	case <-p.done:
		return earlyExit(p, out, o.Detach)
	case sig := <-signals:
		return onSignal(sig)
	case <-probed:
	}
	cancel()
	// Give a simultaneous early death/signal priority over publishing success.
	select {
	case <-p.done:
		return earlyExit(p, out, o.Detach)
	case sig := <-signals:
		return onSignal(sig)
	default:
	}
	if probeErr != nil {
		p.terminate(syscall.SIGTERM) // join writers before reading the bounded tail
		if errors.Is(probeErr, context.DeadlineExceeded) {
			return failure(proto.ExitTimeout, proto.ErrTimeout, withLog(fmt.Sprintf("SBCL did not become ready within %s", o.ReadyTimeout), out))
		}
		return failure(proto.ExitTransport, proto.ErrTransport, withLog("checking SBCL readiness: "+probeErr.Error(), out))
	}
	if err := ready(Result{InfoResult: info, LogFile: o.LogFile}); err != nil {
		return failure(proto.ExitTransport, proto.ErrTransport, "reporting readiness: "+err.Error())
	}
	if o.Detach {
		owned, autoLog = false, false // only transfer ownership after the report was written
		return proto.ExitOK, nil
	}
	select {
	case <-p.done:
	case sig := <-signals:
		p.terminate(sig.(syscall.Signal))
	case <-ctx.Done():
		p.terminate(syscall.SIGTERM)
	}
	return p.exitStatus(), nil
}
