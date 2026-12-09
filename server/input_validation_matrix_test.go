package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/pbednarcik/flexmcp/mcp"
)

// The matrix of input validation inside the middleware chain: schema x tool
// mode x call kind x the client's arguments x a hook before the call x a
// middleware x an input validation handler. Each cell is one call; what its handler
// bound and its getters read on each run, the answer and the handler's asks
// are held against four rules (TestInputValidationInsideMiddlewareMatrix).

// vmSchema wants n, an integer at most 10, o.k one too, and big an integer
// at most 2^53; vmOptionalSchema is vmSchema without wanting n.
const (
	vmProperties = `"properties":{"n":{"type":"integer","maximum":10},` +
		`"o":{"type":"object","properties":{"k":{"type":"integer","maximum":10}}},` +
		`"big":{"type":"integer","maximum":9007199254740992}}`
	vmSchema         = `{"type":"object",` + vmProperties + `,"required":["n"]}`
	vmOptionalSchema = `{"type":"object",` + vmProperties + `}`
)

var vmArgs = []struct{ name, text string }{
	{"omitted", ""},
	{"null", "null"},
	{"empty", "{}"},
	{"validExact", `{"n":5,"o":{"k":1}}`},
	{"validInexact", `{"n":1e0,"o":{"k":1}}`},
	{"invalidExact", `{"n":11}`},
	{"invalidInexact", `{"n":1.1e1}`},
	{"past2p53", `{"n":5,"big":9007199254740993}`},
}

// vmHook is a hook before the call; fn nil sets none.
type vmHook struct {
	name string
	fn   func(*mcp.CallToolRequest)
}

var vmHooks = []vmHook{
	{"none", nil},
	{"empty", func(*mcp.CallToolRequest) {}},
	{"read", func(r *mcp.CallToolRequest) { _ = r.GetArguments() }},
	{"clamp", func(r *mcp.CallToolRequest) {
		if m := r.GetArguments(); m != nil {
			if f, ok := m["n"].(float64); ok && f > 10 {
				m["n"] = 10.0
			}
		}
	}},
	{"replaceMap", func(r *mcp.CallToolRequest) { r.Params.Arguments = map[string]any{"n": 3.0} }},
	{"replaceBytes", func(r *mcp.CallToolRequest) { r.Params.RawArguments = json.RawMessage(`{"n":4}`) }},
	{"setsBoth", func(r *mcp.CallToolRequest) {
		r.Params.Arguments = map[string]any{"n": 3.0}
		r.Params.RawArguments = json.RawMessage(`{"n":4}`)
	}},
	{"undecodable", func(r *mcp.CallToolRequest) { r.Params.RawArguments = json.RawMessage(`{"n":1e999}`) }},
	{"argsNil", func(r *mcp.CallToolRequest) { r.Params.Arguments = nil }},
}

// vmMiddleware is a middleware's body: it hands next the requests it
// chooses; passes is how many it hands down, and changes says it may change
// the call it was handed.
type vmMiddleware struct {
	name    string
	passes  int
	changes bool
	fn      func(r mcp.CallToolRequest, next func(mcp.CallToolRequest))
}

// vmSetN sets n in the call's own map.
func vmSetN(r mcp.CallToolRequest, v float64) {
	if m := r.GetArguments(); m != nil {
		m["n"] = v
	}
}

var vmMiddlewares = []vmMiddleware{
	{"pass", 1, false, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) { next(r) }},
	{"read", 1, false, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) { _ = r.GetArguments(); next(r) }},
	{"inPlaceValid", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) { vmSetN(r, 5); next(r) }},
	{"inPlaceInvalid", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) { vmSetN(r, 11); next(r) }},
	{"nested", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		if m := r.GetArguments(); m != nil {
			if o, ok := m["o"].(map[string]any); ok {
				o["k"] = 11.0
			}
		}
		next(r)
	}},
	{"replaceMapValid", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		r.Params.Arguments = map[string]any{"n": 7.0}
		next(r)
	}},
	{"replaceMapInvalid", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		r.Params.Arguments = map[string]any{"n": 12.0}
		next(r)
	}},
	{"copyBytes", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		if raw := r.Params.RawArguments; len(raw) >= 8 {
			copy(raw, `{"n":99`+strings.Repeat(" ", len(raw)-8)+`}`)
		}
		next(r)
	}},
	{"replaceBytes", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		r.Params.RawArguments = json.RawMessage(`{"n":12}`)
		next(r)
	}},
	{"appendWithinCapacity", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		if raw := r.Params.RawArguments; raw != nil {
			r.Params.RawArguments = append(raw[:0], `{"n":98}`...)
		}
		next(r)
	}},
	{"clearBytes", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		r.Params.RawArguments = nil
		next(r)
	}},
	{"restore", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		var m map[string]any
		if json.Unmarshal(r.Params.RawArguments, &m) == nil && m != nil {
			r.Params.Arguments = m
		}
		next(r)
	}},
	{"buildMap", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		var built mcp.CallToolRequest
		built.Params.Name = r.Params.Name
		built.Params.Arguments = map[string]any{"n": 11.0}
		next(built)
	}},
	{"buildBytes", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		var built mcp.CallToolRequest
		built.Params.Name = r.Params.Name
		built.Params.RawArguments = json.RawMessage(`{"n":13}`)
		next(built)
	}},
	{"twice", 2, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		next(r)
		again := r
		again.Params.Arguments = map[string]any{"n": 4.0}
		next(again)
	}},
	// A request the middleware decoded itself, whole or its params, from
	// other bytes, and from the params as it was handed them with its bytes
	// then rewritten in place.
	{"ownDecode", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		var own mcp.CallToolRequest
		if json.Unmarshal([]byte(`{"method":"tools/call","params":{"name":"t","arguments":{"n":11}}}`), &own) == nil {
			own.Params.Task = r.Params.Task
			next(own)
		}
	}},
	{"ownDecodeParams", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		var own mcp.CallToolRequest
		own.Request = r.Request
		if json.Unmarshal([]byte(`{"name":"t","arguments":{"n":11}}`), &own.Params) == nil {
			next(own)
		}
	}},
	{"ownDecodeRewrite", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		params, err := json.Marshal(r.Params)
		var own mcp.CallToolRequest
		own.Request = r.Request
		if err != nil || json.Unmarshal(params, &own.Params) != nil {
			next(r) // the params do not decode: an undecodable hook's bytes
			return
		}
		if raw := own.Params.RawArguments; len(raw) >= 8 {
			copy(raw, `{"n":99`+strings.Repeat(" ", len(raw)-8)+`}`)
		}
		next(own)
	}},
	// A request the middleware decoded itself from the map the getters
	// read, given back the call's own bytes and map: its decode's marks, not
	// the call's, tell what binds.
	{"ownDecodeRestore", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		read := r.Params.Arguments
		if read == nil {
			if m := r.GetArguments(); m != nil {
				read = m
			}
		}
		arguments, err := json.Marshal(read)
		var own mcp.CallToolRequest
		if err != nil || json.Unmarshal([]byte(`{"method":"tools/call","params":{"name":"t","arguments":`+string(arguments)+`}}`), &own) != nil {
			next(r)
			return
		}
		own.Params.RawArguments, own.Params.Arguments, own.Params.Task = r.Params.RawArguments, r.Params.Arguments, r.Params.Task
		next(own)
	}},
	// A request built around a copy of the bytes, and the bytes replaced
	// by their copy.
	{"builtRawCopy", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		next(mcp.CallToolRequest{Params: mcp.CallToolParams{Name: r.Params.Name, Task: r.Params.Task, RawArguments: bytes.Clone(r.Params.RawArguments)}})
	}},
	{"rawCopyAssigned", 1, true, func(r mcp.CallToolRequest, next func(mcp.CallToolRequest)) {
		r.Params.RawArguments = bytes.Clone(r.Params.RawArguments)
		next(r)
	}},
}

// vmHandlers are the input validation handlers: none, one that lets every
// failure through, and one that refuses only a failure listing a maximum.
var vmHandlers = []string{"none", "all", "noMaximum"}

// vmKinds are the call kinds: a sync call, a regular tool run as a task and
// a task tool, of the 2025-11-25 protocol version, and a 2026-07-28 call.
var vmKinds = []string{"sync", "task", "taskTool", "modern"}

// vmCell is one cell of the matrix.
type vmCell struct {
	optional   bool
	onDemand   bool
	kind       string
	args       int
	hook       int
	middleware int
	handler    int
}

func (c vmCell) String() string {
	return fmt.Sprintf("optional=%v/onDemand=%v/%s/%s/hook=%s/mw=%s/vh=%s", c.optional, c.onDemand, c.kind, vmArgs[c.args].name,
		vmHooks[c.hook].name, vmMiddlewares[c.middleware].name, vmHandlers[c.handler])
}

// vmRun is what one run of the tool's handler bound and read.
type vmRun struct {
	bound, bindErr, getters string
}

// vmOutcome is a cell's answer.
type vmOutcome struct {
	runs    []vmRun
	asked   int
	code    int
	text    string
	isError bool
}

// vmRecord records the runs and the asks of one cell.
type vmRecord struct {
	mu    sync.Mutex
	runs  []vmRun
	asked int
}

func (rec *vmRecord) handle(r mcp.CallToolRequest) {
	var run vmRun
	var raw json.RawMessage
	if err := r.BindArguments(&raw); err != nil {
		run.bindErr = err.Error()
	}
	run.bound = string(raw)
	getters, err := json.Marshal(r.GetArguments())
	if err != nil {
		getters = []byte("!" + err.Error())
	}
	run.getters = string(getters)
	rec.mu.Lock()
	rec.runs = append(rec.runs, run)
	rec.mu.Unlock()
}

// vmServer is the server of cell c, recording into rec.
func vmServer(c vmCell, rec *vmRecord) *MCPServer {
	opts := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true), WithInputValidationInsideMiddleware()}
	if hook := vmHooks[c.hook].fn; hook != nil {
		hooks := &Hooks{}
		hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) { hook(r) })
		opts = append(opts, WithHooks(hooks))
	}
	if handler := vmHandlers[c.handler]; handler != "none" {
		opts = append(opts, WithInputValidationHandler(func(_ context.Context, _ mcp.Tool, _ CallArguments, f InputValidationFailure) (*mcp.CallToolResult, bool) {
			rec.mu.Lock()
			rec.asked++
			rec.mu.Unlock()
			if handler == "all" {
				return nil, false
			}
			return nil, slices.ContainsFunc(f.Violations, func(v InputViolation) bool { return v.Keyword == "maximum" })
		}))
	}
	body := vmMiddlewares[c.middleware].fn
	if c.kind != "taskTool" {
		opts = append(opts, WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
			return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				var res *mcp.CallToolResult
				var err error
				body(r, func(x mcp.CallToolRequest) { res, err = next(ctx, x) })
				return res, err
			}
		}))
	}
	srv := NewMCPServer("test", "1.0.0", opts...)
	schema := vmSchema
	if c.optional {
		schema = vmOptionalSchema
	}
	tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(schema))
	if c.kind == "taskTool" {
		tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportRequired}
		srv.AddTaskTool(tool, func(_ context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			rec.handle(r)
			return &mcp.CreateTaskResult{Content: []mcp.Content{mcp.NewTextContent("ran")}}, nil
		})
		srv.UseForTaskTools(func(next TaskToolHandlerFunc) TaskToolHandlerFunc {
			return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				var res *mcp.CreateTaskResult
				var err error
				body(r, func(x mcp.CallToolRequest) { res, err = next(ctx, x) })
				return res, err
			}
		})
		return srv
	}
	tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
	srv.AddTools(ServerTool{
		Tool: tool,
		Handler: func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			rec.handle(r)
			return mcp.NewToolResultText("ran"), nil
		},
		ArgumentsOnDemand: c.onDemand,
	})
	return srv
}

// vmModernMeta is the _meta of a 2026-07-28 call.
const vmModernMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}`

// vmCall sends cell c's call and returns its answer: the JSON-RPC response,
// or the tasks/result of the task it created.
func vmCall(ctx context.Context, srv *MCPServer, c vmCell) (string, error) {
	params := `{"name":"t"`
	if text := vmArgs[c.args].text; text != "" {
		params += `,"arguments":` + text
	}
	task := c.kind == "task" || c.kind == "taskTool"
	if task {
		params += `,"task":{}`
	}
	if c.kind == "modern" {
		params += `,` + vmModernMeta
		name, _ := mcp.EncodeHeaderValue("t")
		ctx = context.WithValue(ctx, requestHeader, http.Header{"Mcp-Protocol-Version": {"2026-07-28"}, "Mcp-Method": {"tools/call"}, "Mcp-Name": {name}})
	}
	out, err := json.Marshal(srv.HandleMessage(ctx, json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+params+`}}`)))
	if err != nil || !task {
		return string(out), err
	}
	var created struct {
		Result struct {
			Task struct {
				TaskID string `json:"taskId"`
			} `json:"task"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &created); err != nil || created.Result.Task.TaskID == "" {
		return string(out), err
	}
	result, reqErr := srv.handleTaskResult(ctx, 2, mcp.TaskResultRequest{Params: mcp.TaskResultParams{TaskId: created.Result.Task.TaskID}})
	if reqErr != nil {
		return "", reqErr.err
	}
	got, err := json.Marshal(map[string]any{"result": result})
	return string(got), err
}

// vmRunCell runs cell c.
func vmRunCell(t *testing.T, c vmCell) vmOutcome {
	rec := &vmRecord{}
	srv := vmServer(c, rec)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	answer, err := vmCall(ctx, srv, c)
	if err != nil {
		t.Errorf("%v: %v", c, err)
	}
	var a struct {
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
		Result *struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(answer), &a); err != nil {
		t.Errorf("%v: answer %s: %v", c, answer, err)
	}
	var o vmOutcome
	switch {
	case a.Error != nil:
		o.code = a.Error.Code
	case a.Result != nil:
		if len(a.Result.Content) > 0 {
			o.text = a.Result.Content[0].Text
		}
		o.isError = a.Result.IsError
	}
	rec.mu.Lock()
	o.runs, o.asked = rec.runs, rec.asked
	rec.mu.Unlock()
	return o
}

// vmViolations are the keywords text, arguments as bound or read, fails
// under vmSchema, or vmOptionalSchema when optional: none or null as an
// empty object.
func vmViolations(text string, optional bool) []string {
	if text == "" || text == "null" {
		text = "{}"
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var doc any
	if dec.Decode(&doc) != nil {
		return []string{"type"}
	}
	m, ok := doc.(map[string]any)
	if !ok {
		return []string{"type"}
	}
	var kws []string
	bounded := func(v any, limit *big.Rat) {
		n, ok := v.(json.Number)
		var r big.Rat
		if ok {
			_, ok = r.SetString(string(n))
		}
		if !ok || !r.IsInt() {
			kws = append(kws, "type")
			return
		}
		if r.Cmp(limit) > 0 {
			kws = append(kws, "maximum")
		}
	}
	ten := big.NewRat(10, 1)
	if n, ok := m["n"]; ok {
		bounded(n, ten)
	} else if !optional {
		kws = append(kws, "required")
	}
	if o, ok := m["o"]; ok {
		if om, ok := o.(map[string]any); !ok {
			kws = append(kws, "type")
		} else if k, ok := om["k"]; ok {
			bounded(k, ten)
		}
	}
	if b, ok := m["big"]; ok {
		bounded(b, new(big.Rat).SetInt64(1<<53))
	}
	return kws
}

// vmLiveN reports whether c is a cell of rule (f) and the n its call binds:
// sync, valid arguments, no handler, a hook that changes nothing or sets a
// valid map, a middleware that leaves valid values.
func vmLiveN(c vmCell) (string, bool) {
	args, hook, mw := vmArgs[c.args].name, vmHooks[c.hook].name, vmMiddlewares[c.middleware].name
	if c.kind != "sync" || vmHandlers[c.handler] != "none" || args != "validExact" && args != "validInexact" {
		return "", false
	}
	n := "5"
	if args == "validInexact" {
		n = "1"
	}
	switch hook {
	case "none", "empty", "read", "clamp":
	case "replaceMap":
		n = "3"
	default:
		return "", false
	}
	switch mw {
	case "pass", "read":
	case "inPlaceValid":
		n = "5"
	case "replaceMapValid":
		n = "7"
	default:
		return "", false
	}
	return n, true
}

// vmBoundN is the n bound, as an exact fraction, or bound itself.
func vmBoundN(bound string) string {
	dec := json.NewDecoder(strings.NewReader(bound))
	dec.UseNumber()
	var m map[string]any
	if dec.Decode(&m) != nil {
		return bound
	}
	n, ok := m["n"].(json.Number)
	var r big.Rat
	if ok {
		_, ok = r.SetString(string(n))
	}
	if !ok {
		return bound
	}
	return r.RatString()
}

// vmBound is the list of what each run bound.
func vmBound(o vmOutcome) []string {
	bound := make([]string, len(o.runs))
	for i, r := range o.runs {
		bound[i] = r.bound
	}
	return bound
}

// Under the option, over the matrix of tool modes, call kinds, arguments,
// hooks before the call, middlewares and input validation handlers:
//   - (a) what binds and what the getters read passed, or the input
//     validation handler let its failure through;
//   - (b) a hook that changes nothing, or only reads the arguments, leaves
//     the verdict, the asks and what binds as they are with none;
//   - (d) the handler is asked at most once a validation pass: once a pass
//     of the chain, and once more before a task is created;
//   - (e) a task is never laxer than the sync call and binds what it binds,
//     and a 2026-07-28 call answers as the sync call does;
//   - (f) a sync call of valid arguments, with no input validation handler,
//     whose hook changes nothing or sets a valid map and whose middleware
//     leaves valid values, runs once and binds the n it was left.
//
// The whole matrix runs in a plain run; with -short or the race detector, a
// sample: one cell for each middleware and hook, the cells of (f), and the
// cells each is held against.
func TestInputValidationInsideMiddlewareMatrix(t *testing.T) {
	var all []vmCell
	for _, optional := range []bool{false, true} {
		for _, onDemand := range []bool{false, true} {
			for _, kind := range vmKinds {
				if kind == "taskTool" && onDemand {
					continue // a task tool cannot read its arguments on demand
				}
				for a := range vmArgs {
					for h := range vmHooks {
						for m := range vmMiddlewares {
							for v := range vmHandlers {
								all = append(all, vmCell{optional, onDemand, kind, a, h, m, v})
							}
						}
					}
				}
			}
		}
	}
	targets := all
	if testing.Short() || raceEnabled {
		targets = nil
		for m := range vmMiddlewares {
			for h := range vmHooks {
				i := m*len(vmHooks) + h
				pick := all[(i*7919)%len(all)]
				pick.hook, pick.middleware = h, m
				targets = append(targets, pick)
			}
		}
	}
	// (f)'s cells, the n each binds when it runs.
	live := map[vmCell]string{}
	for _, c := range all {
		if n, ok := vmLiveN(c); ok {
			live[c] = n
			if len(targets) != len(all) {
				targets = append(targets, c)
			}
		}
	}
	// The cells each target is held against.
	need := map[vmCell]struct{}{}
	for _, c := range targets {
		need[c] = struct{}{}
		if name := vmHooks[c.hook].name; name == "empty" || name == "read" {
			ref := c
			ref.hook = 0
			need[ref] = struct{}{}
		}
		if c.kind != "sync" {
			ref := c
			ref.kind = "sync"
			need[ref] = struct{}{}
		}
	}
	outcomes := make(map[vmCell]vmOutcome, len(need))
	var mu sync.Mutex
	t.Run("cells", func(t *testing.T) {
		const shards = 8
		cells := make([]vmCell, 0, len(need))
		for c := range need {
			cells = append(cells, c)
		}
		for shard := range shards {
			t.Run(fmt.Sprint(shard), func(t *testing.T) {
				t.Parallel()
				for i := shard; i < len(cells); i += shards {
					o := vmRunCell(t, cells[i])
					mu.Lock()
					outcomes[cells[i]] = o
					mu.Unlock()
				}
			})
		}
	})
	for _, c := range targets {
		o := outcomes[c]
		for i, run := range o.runs {
			bad := append(vmViolations(run.bound, c.optional), vmViolations(run.getters, c.optional)...)
			if len(bad) == 0 {
				continue
			}
			handler := vmHandlers[c.handler]
			if o.asked > 0 && (handler == "all" || handler == "noMaximum" && !slices.Contains(bad, "maximum")) {
				continue
			}
			assert.Failf(t, "(a) what binds or what the getters read was not judged", "%v run %d: bound %s, getters %s, fails %v, asked %d", c, i, run.bound, run.getters, bad, o.asked)
		}
		passes := vmMiddlewares[c.middleware].passes
		if (c.kind == "task" || c.kind == "taskTool") && vmMiddlewares[c.middleware].changes {
			passes++ // the pass before the task is created
		}
		assert.LessOrEqual(t, o.asked, passes, "(d) %v: the input validation handler asked more than once a pass", c)
		if name := vmHooks[c.hook].name; name == "empty" || name == "read" {
			ref := c
			ref.hook = 0
			r := outcomes[ref]
			assert.Equal(t, vmBound(r), vmBound(o), "(b) %v: what binds depends on the hook", c)
			assert.Equal(t, [3]any{r.asked, r.code, r.isError}, [3]any{o.asked, o.code, o.isError}, "(b) %v: the verdict depends on the hook", c)
		}
		if c.kind != "sync" {
			ref := c
			ref.kind = "sync"
			r := outcomes[ref]
			if c.kind == "modern" {
				assert.Equal(t, r, o, "(e) %v: a 2026-07-28 call answers otherwise than the sync call", c)
				continue
			}
			if assert.LessOrEqual(t, len(o.runs), len(r.runs), "(e) %v: the task is laxer than the sync call", c) && len(o.runs) == len(r.runs) {
				assert.Equal(t, vmBound(r), vmBound(o), "(e) %v: the task binds otherwise than the sync call", c)
			}
		}
	}
	for c, n := range live {
		o := outcomes[c]
		if !assert.Len(t, o.runs, 1, "(f) %v: a call of valid arguments did not run: %s", c, o.text) {
			continue
		}
		assert.Equal(t, n, vmBoundN(o.runs[0].bound), "(f) %v: the call binds another n", c)
	}
	t.Logf("cells held: %d, run: %d", len(targets), len(outcomes))
}
