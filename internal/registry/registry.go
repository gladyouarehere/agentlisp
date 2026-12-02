// Package registry discovers SBCL instances without modifying the runtime
// directory. Only Prune removes entries, and never on a failed ping alone.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"agentlisp/internal/client"
	"agentlisp/internal/proto"
)

const probeTimeout = 250 * time.Millisecond

func RuntimeDir() (string, error) {
	if dir := os.Getenv("AGENTLISP_DIR"); dir != "" {
		return filepath.Abs(dir)
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Abs(filepath.Join(dir, "agentlisp"))
	}
	return fmt.Sprintf("/tmp/agentlisp-%d", os.Geteuid()), nil
}

func checkDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || st.Uid != uint32(os.Geteuid()) || fi.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("unsafe runtime directory %q: expected a private directory owned by uid %d (mode 0700)", dir, os.Geteuid())
	}
	return nil
}

func EnsureRuntimeDir(dir string) error {
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return checkDir(dir)
}

func Slugify(name string) string {
	var b strings.Builder
	invalid := false
	for _, c := range name {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			b.WriteByte(byte(c))
			invalid = false
		} else if !invalid {
			b.WriteByte('-')
			invalid = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "lisp"
	}
	return slug[:min(len(slug), 32)]
}

func SocketPath(dir, name string, pid int) (id, sockPath, metaPath string, err error) {
	if pid <= 0 {
		return "", "", "", fmt.Errorf("invalid pid %d", pid)
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return
	}
	slug, suffix := Slugify(name), fmt.Sprintf("-%d.sock", pid)
	room := 104 - len(filepath.Join(dir, suffix)) // bytes, not Unicode code points
	if len(slug) > room {
		if room >= 4 {
			slug = slug[:room]
		} else {
			h := fnv.New32a()
			_, _ = io.WriteString(h, name)
			slug = fmt.Sprintf("%08x", h.Sum32())
		}
	}
	if len(slug) > room {
		return "", "", "", fmt.Errorf("UNIX_PATH_MAX exceeded under %q; set AGENTLISP_DIR to a shorter private path", dir)
	}
	id = slug + "-" + strconv.Itoa(pid)
	return id, filepath.Join(dir, id+".sock"), filepath.Join(dir, id+".json"), nil
}

type DiscoverOptions struct {
	Dir          string // optional override; never changes the process environment
	IncludeStale bool
	Tag          string
}

type Entry struct {
	proto.InstanceMeta
	Status    string `json:"status"`
	UptimeSec int64  `json:"uptime_sec"`
	// File identities from the scan. Metadata never controls deletion paths.
	socketFile, metaFile os.FileInfo
}

func instancePID(id string) (int, bool) {
	i := strings.LastIndexByte(id, '-')
	if i <= 0 || i > 32 {
		return 0, false
	}
	for _, c := range id[:i] {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return 0, false
		}
	}
	p, err := strconv.ParseInt(id[i+1:], 10, 32)
	return int(p), err == nil && p > 0 && strconv.FormatInt(p, 10) == id[i+1:]
}

// A sidecar is optional (the listener is published first). Never follow a
// symlink, open a FIFO for blocking I/O, or read an unbounded file.
func readMeta(path string) (m proto.InstanceMeta, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return m, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > proto.MaxLineBytes {
		return m, fmt.Errorf("invalid metadata file: %s", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, proto.MaxLineBytes+1))
	if err != nil || len(b) > proto.MaxLineBytes {
		return m, fmt.Errorf("could not read metadata: %s", path)
	}
	err = json.Unmarshal(b, &m)
	return m, err
}

func inspect(ctx context.Context, dir, id string) Entry {
	pid, _ := instancePID(id) // only called with validated filename stems
	sock, meta := filepath.Join(dir, id+".sock"), filepath.Join(dir, id+".json")
	e := Entry{InstanceMeta: proto.InstanceMeta{ID: id, PID: pid, Socket: sock}, Status: "unresponsive"}
	var err error
	e.socketFile, err = os.Lstat(sock)
	if err != nil && !errors.Is(err, os.ErrNotExist) || e.socketFile != nil && e.socketFile.Mode()&os.ModeSocket == 0 {
		return e
	}
	e.metaFile, err = os.Lstat(meta)
	if err != nil && !errors.Is(err, os.ErrNotExist) || e.metaFile != nil && !e.metaFile.Mode().IsRegular() {
		return e
	}
	if e.metaFile != nil {
		m, err := readMeta(meta)
		if err != nil || m.ID != id || m.PID != pid || m.V != proto.ProtocolVersion {
			return e // inconsistent identity: never use it to route, signal or prune
		}
		e.InstanceMeta = m
		e.Socket = sock // authoritative path is derived from the registry directory
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	c, err := client.Dial(ctx, sock)
	if err != nil {
		if (errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT)) && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			e.Status = "stale"
		}
		return e
	}
	defer c.Close()
	r, err := c.Do(ctx, "ping", nil)
	var pong proto.PingResult
	if err != nil || !r.OK || json.Unmarshal(r.Result, &pong) != nil || !pong.Pong || pong.PID != pid || pong.ID != id {
		return e
	}
	e.Status, e.V, e.Name, e.UptimeSec = "live", proto.ProtocolVersion, pong.Name, pong.UptimeSec
	if e.metaFile == nil {
		if r, err := c.Do(ctx, "info", nil); err == nil && r.OK {
			var m proto.InstanceMeta
			if json.Unmarshal(r.Result, &m) == nil && m.ID == id && m.PID == pid && m.V == proto.ProtocolVersion {
				e.InstanceMeta, e.Socket = m, sock
			}
		}
	}
	return e
}

func resolveDir(dir string) (string, error) {
	if dir == "" {
		return RuntimeDir()
	}
	return filepath.Abs(dir)
}

func Discover(ctx context.Context, opts DiscoverOptions) ([]Entry, error) {
	dir, err := resolveDir(opts.Dir)
	if err != nil {
		return nil, err
	}
	if err := checkDir(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Entry{}, nil
		}
		return nil, err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var ids []string
	seen := make(map[string]bool)
	for _, f := range files {
		ext := filepath.Ext(f.Name())
		if ext == ".sock" || ext == ".json" {
			id := strings.TrimSuffix(f.Name(), ext)
			if _, ok := instancePID(id); ok && !seen[id] {
				ids, seen[id] = append(ids, id), true
			}
		}
	}
	entries := make([]Entry, len(ids))
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(len(ids), 8) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := range jobs {
				entries[i] = inspect(ctx, dir, ids[i])
			}
		}()
	}
scan:
	for i := range ids {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break scan
		}
	}
	close(jobs)
	workers.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries = slices.DeleteFunc(entries, func(e Entry) bool {
		return (!opts.IncludeStale && e.Status != "live") || (opts.Tag != "" && !slices.Contains(e.Tags, opts.Tag))
	})
	sort.Slice(entries, func(i, j int) bool {
		a, _ := time.Parse(time.RFC3339Nano, entries[i].StartedAt)
		b, _ := time.Parse(time.RFC3339Nano, entries[j].StartedAt)
		if a.Equal(b) {
			return entries[i].ID < entries[j].ID
		}
		return a.Before(b)
	})
	return entries, nil
}

type AmbiguousTargetError struct {
	Query   string
	Matches []Entry
}

func (e *AmbiguousTargetError) Error() string {
	return fmt.Sprintf("ambiguous target %q (%d matches)", e.Query, len(e.Matches))
}

type TargetNotFoundError struct{ Query string }

func (e *TargetNotFoundError) Error() string {
	return fmt.Sprintf("no live target matching %q", e.Query)
}

func ResolveTarget(ctx context.Context, target, explicitSocket string) (*Entry, error) {
	return ResolveTargetIn(ctx, "", target, explicitSocket)
}

func ResolveTargetIn(ctx context.Context, dir, target, explicitSocket string) (*Entry, error) {
	if explicitSocket != "" {
		path, err := filepath.Abs(explicitSocket)
		if err != nil {
			return nil, err
		}
		st, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if st.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("not a Unix socket: %q", path)
		}
		return &Entry{InstanceMeta: proto.InstanceMeta{Socket: path}}, nil
	}
	if target == "" {
		return nil, &TargetNotFoundError{target}
	}
	entries, err := Discover(ctx, DiscoverOptions{Dir: dir})
	if err != nil {
		return nil, err
	}
	pid, _ := strconv.Atoi(target)
	for _, matches := range []func(Entry) bool{
		func(e Entry) bool { return e.ID == target },
		func(e Entry) bool { return pid > 0 && e.PID == pid },
		func(e Entry) bool { return e.Name == target },
		func(e Entry) bool { return strings.HasPrefix(e.ID, target) || strings.HasPrefix(e.Name, target) },
	} {
		var found []Entry
		for _, e := range entries {
			if matches(e) {
				found = append(found, e)
			}
		}
		switch len(found) {
		case 0:
			continue
		case 1:
			return &found[0], nil
		default:
			return nil, &AmbiguousTargetError{target, found}
		}
	}
	return nil, &TargetNotFoundError{target}
}

type PrunedEntry struct {
	ID    string   `json:"id"`
	PID   int      `json:"pid"`
	Files []string `json:"files"`
}

func Prune(ctx context.Context, dryRun bool) ([]PrunedEntry, error) { return PruneIn(ctx, "", dryRun) }

func PruneIn(ctx context.Context, dir string, dryRun bool) ([]PrunedEntry, error) {
	dir, err := resolveDir(dir)
	if err != nil {
		return nil, err
	}
	entries, err := Discover(ctx, DiscoverOptions{Dir: dir, IncludeStale: true})
	if err != nil {
		return nil, err
	}
	out := []PrunedEntry{}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if e.Status != "stale" {
			continue
		}
		// Confirm again immediately before unlinking, including inode identity.
		fresh := inspect(ctx, dir, e.ID)
		if fresh.Status != "stale" {
			continue
		}
		p := PrunedEntry{ID: e.ID, PID: e.PID}
		for _, f := range []struct {
			ext      string
			old, now os.FileInfo
		}{
			{".json", e.metaFile, fresh.metaFile}, {".sock", e.socketFile, fresh.socketFile},
		} {
			if f.old == nil || f.now == nil || !os.SameFile(f.old, f.now) {
				continue
			}
			path := filepath.Join(dir, e.ID+f.ext)
			if !dryRun {
				if err := os.Remove(path); errors.Is(err, os.ErrNotExist) {
					continue
				} else if err != nil {
					return out, err
				}
			}
			p.Files = append(p.Files, path)
		}
		if len(p.Files) != 0 {
			out = append(out, p)
		}
	}
	return out, nil
}
