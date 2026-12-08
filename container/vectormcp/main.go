// vectormcp: MCP server (streamable HTTP, JSON responses) that lets workspace agents drive a Vector
// robot paired with this wire-pod. Robot actions go direct over gRPC with the same SDK wire-pod uses;
// everything wire-pod owns goes through wire-pod's own HTTP API on loopback. See README for the tools.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"
)

const protocolVersion = "2025-03-26"

// Content is one MCP content block.
type Content struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// Result is a tool result.
type Result struct {
	Content []Content `json:"content"`
	IsError bool      `json:"isError,omitempty"`
}

func text(s string) *Result { return &Result{Content: []Content{{Type: "text", Text: s}}} }

func jsonResult(v any) *Result {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fail(err.Error())
	}
	return text(string(b))
}

func fail(format string, a ...any) *Result {
	r := text(fmt.Sprintf(format, a...))
	r.IsError = true
	return r
}

// Tool is one registered MCP tool.
type Tool struct {
	Name        string
	Description string
	Schema      map[string]any
	Handler     func(ctx context.Context, a *App, args Args) (*Result, error)
}

// App holds configuration shared by every tool.
type App struct {
	WirePod    string // base URL of wire-pod's HTTP API
	DataDir    string // wire-pod data volume (read-only use, except StateDir)
	StateDir   string
	ImagesDir  string
	RobotIP    string // effective-IP override (WIREPOD_ROBOT_IP)
	RobotPort  string
	HTTP       *http.Client
	GeocodeURL string                 // Open-Meteo geocoding search endpoint (overridable for tests)
	wpTimeout  time.Duration          // per wire-pod call inside the self-check
	listeners  []string               // robot-facing ports the self-check expects open
	localIPs   func() map[string]bool // this container's addresses (overridable for tests)
	tools      map[string]Tool
	recMu      sync.Mutex
	recGen     map[string]int
	animMu     sync.Mutex
	animMem    map[string][]string
	battery    *batteryCache
	events     *eventsRT
	presence   *presenceRT
}

func NewApp() *App {
	data := env("WIREPOD_DATA_DIR", "/data")
	a := &App{
		WirePod:    env("VECTORMCP_WIREPOD", "http://127.0.0.1:8080"),
		DataDir:    data,
		StateDir:   env("VECTORMCP_STATE", data+"/vectormcp"),
		ImagesDir:  env("VECTORMCP_IMAGES", "/images"),
		RobotIP:    os.Getenv("WIREPOD_ROBOT_IP"),
		RobotPort:  env("VECTORMCP_ROBOT_PORT", "443"),
		HTTP:       &http.Client{Timeout: 20 * time.Second},
		GeocodeURL: env("VECTORMCP_GEOCODE_URL", "https://geocoding-api.open-meteo.com/v1/search"),
		localIPs:   localAddrs,
		wpTimeout:  4 * time.Second,
		listeners:  []string{"80", "443", "8084"},
		tools:      map[string]Tool{},
		recGen:     map[string]int{},
		animMem:    map[string][]string{},
		battery:    newBatteryCache(),
	}
	for _, g := range [][]Tool{statusTools(), settingsTools(), speechTools(), motionTools(), perceptionTools(), adminTools(), destructiveTools(), behaviorTools(), eventTools(), presenceTools()} {
		for _, t := range g {
			a.tools[t.Name] = t
		}
	}
	a.events = newEventsRT(a)
	a.presence = newPresenceRT(a)
	return a
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (a *App) toolList() []map[string]any {
	names := make([]string, 0, len(a.tools))
	for n := range a.tools {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, n := range names {
		t := a.tools[n]
		out = append(out, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.Schema})
	}
	return out
}

// dispatch handles one JSON-RPC request. ok=false means "notification, no response body".
func (a *App) dispatch(ctx context.Context, req rpcReq) (result any, e *rpcErr, ok bool) {
	if len(req.ID) == 0 {
		return nil, nil, false
	}
	switch req.Method {
	case "initialize":
		return map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "vector", "version": "1.0.0"},
			"instructions":    "Control a Vector robot paired with this wire-pod Escape Pod. Start with get_status or pod_health.",
		}, nil, true
	case "ping":
		return map[string]any{}, nil, true
	case "tools/list":
		return map[string]any{"tools": a.toolList()}, nil, true
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcErr{-32602, "invalid params"}, true
		}
		t, found := a.tools[p.Name]
		if !found {
			return nil, &rpcErr{-32602, "unknown tool " + p.Name}, true
		}
		if p.Arguments == nil {
			p.Arguments = map[string]any{}
		}
		return a.call(ctx, t, Args(p.Arguments)), nil, true
	}
	return nil, &rpcErr{-32601, "method not found: " + req.Method}, true
}

func (a *App) call(ctx context.Context, t Tool, args Args) (res *Result) {
	defer func() {
		if r := recover(); r != nil {
			res = fail("internal error in %s: %v", t.Name, r)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, toolTimeout(t, args))
	defer cancel()
	return a.withBattery(ctx, t, args, func() *Result {
		r, err := t.Handler(ctx, a, args)
		if err != nil {
			return fail("%s", err.Error())
		}
		return r
	})
}

func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/healthz":
		fmt.Fprint(w, "ok")
		return
	case r.URL.Path == "/selfcheck" || r.URL.Path == "/selfcheck/live":
		a.serveSelfCheck(w, r)
		return
	case r.URL.Path != "/mcp":
		http.NotFound(w, r)
		return
	case r.Method != http.MethodPost:
		w.Header().Set("Allow", "POST")
		http.Error(w, "streamable HTTP: POST JSON-RPC to /mcp", http.StatusMethodNotAllowed)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), callerRunKey, r.Header.Get("x-aw-caller-run-id")))
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	var batch []rpcReq
	single := true
	if len(body) > 0 && body[0] == '[' {
		single = false
		err = json.Unmarshal(body, &batch)
	} else {
		var one rpcReq
		err = json.Unmarshal(body, &one)
		batch = []rpcReq{one}
	}
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": nil, "error": rpcErr{-32700, "parse error"}})
		return
	}
	var out []map[string]any
	for _, req := range batch {
		res, e, ok := a.dispatch(r.Context(), req)
		if !ok {
			continue
		}
		m := map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req.ID)}
		if e != nil {
			m["error"] = e
		} else {
			m["result"] = res
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if single {
		json.NewEncoder(w).Encode(out[0])
	} else {
		json.NewEncoder(w).Encode(out)
	}
}

func main() {
	addr := "0.0.0.0:" + env("VECTORMCP_PORT", "8765")
	log.Printf("vectormcp listening on %s", addr)
	app := NewApp()
	go app.warmAnimations(context.Background(), 2*time.Minute)
	app.events.start(context.Background())
	app.presence.start(context.Background())
	srv := &http.Server{Addr: addr, Handler: app, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
