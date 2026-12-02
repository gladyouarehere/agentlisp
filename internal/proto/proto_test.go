package proto_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"agentlisp/internal/proto"
)

// Check the Go -> wire shape, then decode an independently written wire
// fixture into T and check that no fields were dropped or renamed. Compare
// objects independent of key order, without converting integers to float64.
func checkWire[T any](t *testing.T, value T, fixture string) {
	t.Helper()
	parse := func(text string) any {
		t.Helper()
		d := json.NewDecoder(strings.NewReader(text))
		d.UseNumber()
		var obj any
		if err := d.Decode(&obj); err != nil {
			t.Fatal(err)
		}
		return obj
	}
	want := parse(fixture)
	var decoded T
	if err := json.Unmarshal([]byte(fixture), &decoded); err != nil {
		t.Fatalf("decoding %T: %v", value, err)
	}
	for _, v := range []T{value, decoded} {
		got, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("encoding %T: %v", value, err)
		}
		if !reflect.DeepEqual(parse(string(got)), want) {
			t.Errorf("%T wire shape:\n got %s\nwant %s", value, got, fixture)
		}
	}
}

func TestWireConstants(t *testing.T) {
	if proto.ProtocolVersion != 1 || proto.MaxLineBytes != 4194304 {
		t.Error("wrong protocol version or line limit")
	}
	exit := [...]int{proto.ExitOK, proto.ExitRemoteError, proto.ExitUsage, proto.ExitTarget, proto.ExitTimeout, proto.ExitTransport}
	if exit != [...]int{0, 1, 2, 3, 4, 5} {
		t.Errorf("exit codes = %v", exit)
	}
	codes := [...]string{
		proto.ErrInvalidJSON, proto.ErrUnsupportedVersion, proto.ErrUnknownOp, proto.ErrInvalidParams,
		proto.ErrUnknownPackage, proto.ErrReadError, proto.ErrEvalError, proto.ErrCompileError,
		proto.ErrTimeout, proto.ErrDispatchError, proto.ErrUnknownAction, proto.ErrUnknownSystem,
		proto.ErrSymbolNotFound, proto.ErrShuttingDown, proto.ErrInternalError,
		proto.ErrTargetNotFound, proto.ErrTargetAmbiguous, proto.ErrTargetDisconnected, proto.ErrTransport,
	}
	if codes != [...]string{
		"INVALID_JSON", "UNSUPPORTED_VERSION", "UNKNOWN_OP", "INVALID_PARAMS",
		"UNKNOWN_PACKAGE", "READ_ERROR", "EVAL_ERROR", "COMPILE_ERROR",
		"TIMEOUT", "DISPATCH_ERROR", "UNKNOWN_ACTION", "UNKNOWN_SYSTEM",
		"SYMBOL_NOT_FOUND", "SHUTTING_DOWN", "INTERNAL_ERROR",
		"TARGET_NOT_FOUND", "TARGET_AMBIGUOUS", "TARGET_DISCONNECTED", "TRANSPORT",
	} {
		t.Errorf("error codes = %q", codes)
	}
}

func TestEnvelopes(t *testing.T) {
	checkWire(t, proto.Request{V: 1, Op: "ping"}, `{"v":1,"op":"ping"}`)
	checkWire(t, proto.Request{V: 1, ID: "r1", Op: "eval", Params: proto.EvalParams{Code: "(+ 1 2)"}},
		`{"v":1,"id":"r1","op":"eval","params":{"code":"(+ 1 2)"}}`)
	checkWire(t, proto.Response{V: 1, OK: true, Result: json.RawMessage(`{"index":9007199254740993}`)},
		`{"v":1,"id":"","ok":true,"duration_ms":0,"result":{"index":9007199254740993}}`)
	checkWire(t, proto.Response{V: 1, Error: &proto.RPCError{Code: proto.ErrUnknownOp, Message: "unknown"}},
		`{"v":1,"id":"","ok":false,"duration_ms":0,"error":{"code":"UNKNOWN_OP","message":"unknown"}}`)
	checkWire(t, proto.Response{
		V: 1, ID: "r2", DurationMS: 12, Result: json.RawMessage(`{"stdout":"partial"}`),
		Error: &proto.RPCError{
			Code: proto.ErrEvalError, ConditionType: "DIVISION-BY-ZERO", Message: "division by zero",
			Restarts: []string{"ABORT"}, Backtrace: []string{"0: (/ 1 0)"}, Details: json.RawMessage(`{}`),
		},
	}, `{"v":1,"id":"r2","ok":false,"duration_ms":12,"result":{"stdout":"partial"},"error":{
		"code":"EVAL_ERROR","condition_type":"DIVISION-BY-ZERO","message":"division by zero",
		"restarts":["ABORT"],"backtrace":["0: (/ 1 0)"],"details":{}}}`)
}

func TestMetadataAndInfo(t *testing.T) {
	meta := proto.InstanceMeta{
		V: 1, ID: "demo-2", Name: "demo", PID: 2, StartedAt: "2026-12-02T16:00:00Z", CWD: "/app",
		Socket: "/run/demo-2.sock", Lisp: proto.LispInfo{Impl: "SBCL", Version: "2.6.9", Arch: "X86-64"},
	}
	const metaFields = `"v":1,"id":"demo-2","name":"demo","pid":2,"description":"","started_at":"2026-12-02T16:00:00Z",
		"cwd":"/app","project_root":"","socket":"/run/demo-2.sock","tags":[],"hints":"",
		"lisp":{"impl":"SBCL","version":"2.6.9","arch":"X86-64"},"has_dispatch":false`
	checkWire(t, meta, `{`+metaFields+`}`)
	checkWire(t, proto.InfoResult{
		InstanceMeta: meta, UptimeSec: 120, Systems: []string{"agentlisp"}, PackagesCount: 9, ThreadsCount: 3,
		Capabilities: []string{"action"}, Actions: []proto.ActionInfo{{Name: "status", Description: "Get status"}},
		HasTestFn: true, Serialize: true,
	}, `{`+metaFields+`,"uptime_sec":120,"systems":["agentlisp"],"packages_count":9,"threads_count":3,
		"capabilities":["action"],"actions":[{"name":"status","description":"Get status"}],
		"has_test_fn":true,"has_reload_fn":false,"capture_output":false,"serialize":true}`)
	checkWire(t, proto.PingResult{Pong: true, ID: meta.ID, Name: meta.Name, PID: meta.PID},
		`{"pong":true,"id":"demo-2","name":"demo","pid":2,"uptime_sec":0}`)
}

func TestOperationParams(t *testing.T) {
	zero, ten := 0, 10
	checkWire(t, proto.EvalParams{}, `{"code":""}`)
	checkWire(t, proto.EvalParams{Code: "nil", Package: "APP", TimeoutMS: &ten, PrintLength: &zero, PrintLevel: &zero, MaxOutputBytes: &zero},
		`{"code":"nil","package":"APP","timeout_ms":10,"print_length":0,"print_level":0,"max_output_bytes":0}`)
	checkWire(t, proto.LoadFileParams{Path: "/a.lisp"}, `{"path":"/a.lisp"}`)
	checkWire(t, proto.LoadFileParams{Path: "/a.lisp", Force: true, IncludeNotes: true, TimeoutMS: &ten},
		`{"path":"/a.lisp","force":true,"include_notes":true,"timeout_ms":10}`)
	checkWire(t, proto.ReloadParams{}, `{}`)
	checkWire(t, proto.ReloadParams{System: "app", Force: true, TimeoutMS: &ten}, `{"system":"app","force":true,"timeout_ms":10}`)
	checkWire(t, proto.TestParams{}, `{}`)
	checkWire(t, proto.TestParams{System: "app", TimeoutMS: &ten}, `{"system":"app","timeout_ms":10}`)
	checkWire(t, proto.IntrospectParams{Kind: "memory"}, `{"kind":"memory"}`)
	checkWire(t, proto.IntrospectParams{Kind: "describe", Symbol: "APP:RUN", Package: "APP"},
		`{"kind":"describe","symbol":"APP:RUN","package":"APP"}`)
	checkWire(t, proto.IntrospectParams{Kind: "apropos", Pattern: "run", Limit: &zero},
		`{"kind":"apropos","pattern":"run","limit":0}`)
	checkWire(t, proto.IntrospectParams{Kind: "macroexpand", Code: "(loop)"}, `{"kind":"macroexpand","code":"(loop)"}`)
	checkWire(t, proto.LogsParams{}, `{}`)
	checkWire(t, proto.LogsParams{Tail: &zero, SinceSeq: 9007199254740993}, `{"tail":0,"since_seq":9007199254740993}`)
	checkWire(t, proto.ActionParams{Name: "status"}, `{"name":"status"}`)
	checkWire(t, proto.ActionParams{Name: "set", Args: map[string]any{"on": false}, TimeoutMS: &ten},
		`{"name":"set","args":{"on":false},"timeout_ms":10}`)
	checkWire(t, proto.ShutdownParams{}, `{"exit_process":false}`)
}

func TestUpdateMetaPatch(t *testing.T) {
	empty := ""
	checkWire(t, proto.UpdateMetaParams{}, `{}`)
	checkWire(t, proto.UpdateMetaParams{Description: &empty, Hints: &empty, Tags: []string{}, ProjectRoot: &empty},
		`{"description":"","hints":"","tags":[],"project_root":""}`)
}

func TestOperationResults(t *testing.T) {
	checkWire(t, proto.EvalResult{
		FormsEvaluated: 2, Package: "APP", Values: []string{"42"}, Stdout: "hello\n",
		Warnings: []proto.Diagnostic{{Severity: "style-warning", Message: "unused"}},
	}, `{"forms_evaluated":2,"package":"APP","values":["42"],"stdout":"hello\n","stderr":"",
		"warnings":[{"severity":"style-warning","message":"unused"}],"truncated":false}`)
	checkWire(t, proto.LoadFileResult{Path: "/a.lisp", FailureP: true, Diagnostics: []proto.Diagnostic{{Severity: "error", Message: "unreadable", File: "/a.lisp"}}},
		`{"path":"/a.lisp","compiled":false,"loaded":false,"warnings_p":false,"failure_p":true,"stdout":"","stderr":"",
		"diagnostics":[{"severity":"error","message":"unreadable","file":"/a.lisp"}],"truncated":false}`)
	checkWire(t, proto.ReloadResult{System: "app"}, `{"system":"app","stdout":"","stderr":"","diagnostics":[],"truncated":false}`)
	checkWire(t, proto.TestResult{System: "app", Passed: true}, `{"system":"app","passed":true,"values":[],"stdout":"","stderr":"","diagnostics":[],"truncated":false}`)
	checkWire(t, proto.LogsResult{Entries: []proto.LogEntry{{Seq: 7, TS: "2026-12-02T16:01:02Z", Level: "info", Stream: "stdout", Message: "hi"}}, LatestSeq: 7},
		`{"entries":[{"seq":7,"ts":"2026-12-02T16:01:02Z","level":"info","stream":"stdout","message":"hi"}],"latest_seq":7,"dropped":0}`)
	checkWire(t, proto.ActionResult{Name: "status"}, `{"name":"status","values":[],"stdout":"","stderr":"","truncated":false}`)
	checkWire(t, proto.ShutdownResult{Stopping: true}, `{"stopping":true,"exit_process":false}`)
}
