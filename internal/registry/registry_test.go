package registry

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"agentlisp/internal/proto"
)

func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "al-reg-")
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

func sidecar(t *testing.T, dir, name string, pid int, tags []string) proto.InstanceMeta {
	t.Helper()
	id, sock, path, err := SocketPath(dir, name, pid)
	if err != nil {
		t.Fatal(err)
	}
	m := proto.InstanceMeta{V: 1, ID: id, Name: name, PID: pid, Socket: sock, StartedAt: "2026-01-01T00:00:00Z", Description: "test service", Tags: tags}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return m
}

func serve(t *testing.T, m proto.InstanceMeta, pongPID int) {
	t.Helper()
	ln, err := net.Listen("unix", m.Socket)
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
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				scan := bufio.NewScanner(c)
				for scan.Scan() {
					var q proto.Request
					if json.Unmarshal(scan.Bytes(), &q) != nil {
						return
					}
					var data any = proto.PingResult{ID: m.ID, PID: pongPID, Name: m.Name, Pong: true, UptimeSec: 123}
					if q.Op == "info" {
						data = m
					}
					result, _ := json.Marshal(data)
					if json.NewEncoder(c).Encode(proto.Response{V: 1, ID: q.ID, OK: true, Result: result}) != nil {
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() { ln.Close(); wg.Wait() })
}

func TestRuntimeDirectory(t *testing.T) {
	dir := t.TempDir()
	xdg := filepath.Join(dir, "xdg")
	t.Setenv("AGENTLISP_DIR", "")
	t.Setenv("XDG_RUNTIME_DIR", "")
	if got, err := RuntimeDir(); err != nil || got != "/tmp/agentlisp-"+strconv.Itoa(os.Geteuid()) {
		t.Fatal(got, err)
	}
	t.Setenv("XDG_RUNTIME_DIR", xdg)
	if got, err := RuntimeDir(); err != nil || got != filepath.Join(xdg, "agentlisp") {
		t.Fatal(got, err)
	}
	private := filepath.Join(dir, "new")
	t.Setenv("AGENTLISP_DIR", private)
	if got, err := RuntimeDir(); err != nil || got != private {
		t.Fatal(got, err)
	}
	if entries, err := Discover(context.Background(), DiscoverOptions{}); err != nil || entries == nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	if _, err := os.Stat(private); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("discover created directory: %v", err)
	}
	if err := EnsureRuntimeDir(private); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(private)
	if err != nil || st.Mode().Perm() != 0700 {
		t.Fatal(st, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(private, link); err != nil {
		t.Fatal(err)
	}
	if err := EnsureRuntimeDir(link + "/"); err == nil {
		t.Fatal("symlink accepted")
	}
	if err := os.Chmod(private, 0777); err != nil {
		t.Fatal(err)
	}
	if err := EnsureRuntimeDir(private); err == nil {
		t.Fatal("unsafe runtime dir accepted")
	}
	if _, err := Discover(context.Background(), DiscoverOptions{}); err == nil {
		t.Fatal("scanned unsafe directory")
	}
}

func TestSlugAndPathByteBudget(t *testing.T) {
	for name, want := range map[string]string{" --Gui 😃 SHELL--": "gui-shell", "A-!B": "a--b", "Ä": "lisp", "": "lisp", "A__0": "a__0", strings.Repeat("B", 50): strings.Repeat("b", 32)} {
		if got := Slugify(name); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
	// Multibyte directory leaves four ASCII bytes for the slug.
	dir := "/" + strings.Repeat("é", 45) // 91 bytes; / + slug + -42.sock
	id, sock, meta, err := SocketPath(dir, "long slug", 42)
	if err != nil || len(sock) != 104 || id != "long-42" || meta != strings.TrimSuffix(sock, ".sock")+".json" {
		t.Fatal(id, sock, meta, err)
	}
	if _, _, _, err := SocketPath(dir+"z", "long slug", 42); err == nil || !strings.Contains(err.Error(), "UNIX_PATH_MAX") {
		t.Fatal("expected explicit limit error", err)
	}
	if _, _, _, err := SocketPath(dir+"z", "abc", 42); err != nil {
		t.Fatal("short slug fits", err)
	}
}

func TestDiscoveryAndResolution(t *testing.T) {
	dir := shortDir(t)
	t.Setenv("AGENTLISP_DIR", dir)
	ctx := context.Background()
	a := sidecar(t, dir, "demo", 1234, []string{"dev"})
	b := sidecar(t, dir, "demo", 2345, nil)
	c := sidecar(t, dir, "Demo Shell", 3456, []string{"dev"})
	d := sidecar(t, dir, "wrong", 4567, nil)
	serve(t, a, a.PID)
	serve(t, b, b.PID)
	serve(t, c, c.PID)
	serve(t, d, 1)
	// A bound socket with no sidecar yet still exposes tags/desc via info.
	if err := os.Remove(filepath.Join(dir, c.ID+".json")); err != nil {
		t.Fatal(err)
	}
	entries, err := Discover(ctx, DiscoverOptions{Tag: "dev"})
	if err != nil || len(entries) != 2 {
		t.Fatal(entries, err)
	}
	if entries[0].ID != a.ID || entries[1].ID != c.ID || entries[1].UptimeSec != 123 || entries[1].Description != "test service" {
		t.Fatal(entries)
	}
	for _, q := range []string{a.ID, "1234", "Demo S", "demo-she"} {
		e, err := ResolveTarget(ctx, q, "")
		if err != nil || e.Status != "live" {
			t.Fatal(q, e, err)
		}
	}
	for _, q := range []string{"demo", "dem"} {
		_, err := ResolveTarget(ctx, q, "")
		var amb *AmbiguousTargetError
		if !errors.As(err, &amb) || len(amb.Matches) < 2 || amb.Matches[0].ID != a.ID {
			t.Fatal(q, err)
		}
	}
	if e, err := ResolveTargetIn(ctx, "/unused/registry", "demo", b.Socket); err != nil || e.Socket != b.Socket {
		t.Fatal(e, err)
	}
	_, err = ResolveTarget(ctx, "wrong", "")
	var missing *TargetNotFoundError
	if !errors.As(err, &missing) {
		t.Fatalf("mismatched pong considered live: %v", err)
	}
}

func TestExactIDAndPIDPrecedeDisplayNames(t *testing.T) {
	dir := shortDir(t)
	a := sidecar(t, dir, "host", 7001, nil)
	for _, m := range []proto.InstanceMeta{a, sidecar(t, dir, a.ID, 7002, nil), sidecar(t, dir, "7001", 7003, nil)} {
		serve(t, m, m.PID)
	}
	for _, target := range []string{a.ID, "7001"} {
		e, err := ResolveTargetIn(context.Background(), dir, target, "")
		if err != nil || e.ID != a.ID {
			t.Fatalf("target %q: %#v, %v", target, e, err)
		}
	}
}

func TestUnsuccessfulPingNeverProvesStaleness(t *testing.T) {
	dir := shortDir(t)
	m := sidecar(t, dir, "mismatch", 999999999, nil)
	serve(t, m, 23) // A connection succeeded: the nominal PID being dead is not enough.
	pruned, err := PruneIn(context.Background(), dir, false)
	if err != nil || len(pruned) != 0 {
		t.Fatal(pruned, err)
	}
	if _, err := os.Stat(m.Socket); err != nil {
		t.Fatal(err)
	}
}

func TestPruneRequiresRefusedOrMissingAndDeadPID(t *testing.T) {
	dir := shortDir(t)
	t.Setenv("AGENTLISP_DIR", dir)
	ctx := context.Background()
	const deadPID = 999999999
	if !errors.Is(syscall.Kill(deadPID, 0), syscall.ESRCH) {
		t.Fatal("test pid unexpectedly exists")
	}
	stale := sidecar(t, dir, "dead", deadPID, nil)
	orphan := sidecar(t, dir, "orphan", deadPID, nil)
	busy := sidecar(t, dir, "busy", os.Getpid(), nil)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: stale.Socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	ln.Close()
	live := sidecar(t, dir, "live", 2345, nil)
	serve(t, live, live.PID)
	// A sidecar is data, never authority over the paths we remove.
	orphan.Socket = live.Socket
	bytes, err := json.Marshal(orphan)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, orphan.ID+".json"), bytes, 0600); err != nil {
		t.Fatal(err)
	}
	unsafe := filepath.Join(dir, "link-999999999.json")
	if err := os.Symlink(filepath.Join(dir, live.ID+".json"), unsafe); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo-999999999.json")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	all, err := Discover(ctx, DiscoverOptions{IncludeStale: true})
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, e := range all {
		states[e.ID] = e.Status
	}
	if states[stale.ID] != "stale" || states[orphan.ID] != "stale" || states[busy.ID] != "unresponsive" || states[live.ID] != "live" {
		t.Fatal(states)
	}
	for _, dry := range []bool{true, false} {
		entries, err := Prune(ctx, dry)
		if err != nil || len(entries) != 2 {
			t.Fatal(entries, err)
		}
		var files []string
		for _, e := range entries {
			files = append(files, e.Files...)
		}
		if len(files) != 3 || !slices.Contains(files, stale.Socket) {
			t.Fatal(files)
		}
		for _, path := range files {
			_, err := os.Lstat(path)
			if dry && err != nil || !dry && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(path, err)
			}
		}
		for _, path := range []string{live.Socket, filepath.Join(dir, live.ID+".json"), filepath.Join(dir, busy.ID+".json"), unsafe, fifo} {
			if _, err := os.Lstat(path); err != nil {
				t.Fatal(path, err)
			}
		}
	}
}
