package main

// Self-check routes served next to /mcp on the sidecar port (declared in aw-app.json as the app's
// contributes.doctor entry). GET /selfcheck answers "is this pod ready to carry a spoken agent reply",
// one check per thing that can be wrong, each with the step that fixes it. It reads state only: a check
// reports whether a secret is present, never its value. POST /selfcheck/live is the opt-in probe that
// actually talks to the agent endpoint (costs a model call, so it is never part of the GET).

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Check is one self-check result. Level is "fail" (the pod cannot carry a reply), "warn" (works, but is
// not the supported fresh-install shape) or "ok".
type Check struct {
	ID     string `json:"id"`
	OK     bool   `json:"ok"`
	Level  string `json:"level"`
	Detail string `json:"detail,omitempty"`
	Fix    string `json:"fix,omitempty"`
}

func pass(id, detail string) Check { return Check{ID: id, OK: true, Level: "ok", Detail: detail} }
func bad(id, detail, fix string) Check {
	return Check{ID: id, Level: "fail", Detail: detail, Fix: fix}
}
func warn(id, detail, fix string) Check {
	return Check{ID: id, Level: "warn", Detail: detail, Fix: fix}
}

// selfCheckBudget bounds the whole GET report; each wire-pod call is further bounded by App.wpTimeout.
const selfCheckBudget = 15 * time.Second

var keyShape = regexp.MustCompile(`sk-[A-Za-z0-9*_\-]{3,}`)

// scrub keeps secrets out of anything echoed from upstream text: the configured keys and anything key-shaped.
func scrub(s string) string {
	for _, k := range []string{os.Getenv("OPENAI_KEY"), os.Getenv("AW_KG_API_KEY")} {
		if len(k) >= 4 {
			s = strings.ReplaceAll(s, k, "***")
		}
	}
	return keyShape.ReplaceAllString(s, "sk-***")
}

// localAddrs lists the addresses of this container; a robot recorded under one of them was recorded
// with the pod's own (NAT) address, which wire-pod cannot dial back.
func localAddrs() map[string]bool {
	out := map[string]bool{}
	addrs, _ := net.InterfaceAddrs()
	for _, ad := range addrs {
		if ipn, ok := ad.(*net.IPNet); ok {
			out[ipn.IP.String()] = true
		}
	}
	return out
}

// tcpOpenCtx is tcpOpen bounded by the caller's deadline too.
func tcpOpenCtx(ctx context.Context, addr string) bool {
	d := net.Dialer{Timeout: 800 * time.Millisecond}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// wpGet asks wire-pod with its own short deadline, so one stalled call cannot eat the whole report's budget.
func (a *App) wpGet(ctx context.Context, path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, a.wpTimeout)
	defer cancel()
	return a.wp(ctx, http.MethodGet, path, nil, nil)
}

func (a *App) selfChecks(ctx context.Context) []Check {
	var cs []Check
	add := func(c ...Check) { cs = append(cs, c...) }

	// 1. first-run setup done (the wizard's language + Escape Pod mode).
	cfgBody, cfgErr := a.wpGet(ctx, "/api/get_config")
	switch {
	case cfgErr != nil:
		add(bad("setup_complete", "wire-pod is not answering its web API: "+scrub(cfgErr.Error()),
			"start the app (aw-workspace-cli start vector-escape-pod) and check its logs"))
	default:
		var cfg struct {
			Past   bool `json:"pastinitialsetup"`
			Server struct {
				Port string `json:"port"`
			} `json:"server"`
		}
		_ = json.Unmarshal(cfgBody, &cfg)
		if cfg.Past && cfg.Server.Port != "" {
			add(pass("setup_complete", "language chosen and Escape Pod mode on"))
		} else {
			add(bad("setup_complete", "wire-pod first-run setup has not finished",
				"wait for the first-run setup to log \"pod set up\" (aw-workspace-cli logs vector-escape-pod), or finish the wizard in the Vector Escape Pod window"))
		}
	}

	// 2. robot-facing listeners.
	for _, p := range a.listeners {
		id := "listener_" + p
		if tcpOpenCtx(ctx, "127.0.0.1:"+p) {
			add(pass(id, "port "+p+" is listening"))
		} else {
			add(bad(id, "nothing is listening on port "+p,
				"finish first-run setup; if it is done, restart the app (aw-workspace-cli restart vector-escape-pod) and check that no other service uses port "+p))
		}
	}

	// 3. speech to text.
	// The sidecar starts before the entrypoint's select_stt may fall back to vosk (no key, no whisper
	// binary), so the configured service is only a hint: ask wire-pod which one it is really running.
	want := strings.ToLower(firstNonEmpty(os.Getenv("WIREPOD_STT_SERVICE"), "vosk"))
	svc := want
	if b, err := a.wpGet(ctx, "/api/get_stt_info"); err == nil {
		var info struct {
			Provider string `json:"provider"`
		}
		if json.Unmarshal(b, &info) == nil && info.Provider != "" {
			svc = strings.ToLower(info.Provider)
		}
	}
	openaiKey := os.Getenv("OPENAI_KEY") != ""
	if want == "whisper" && svc != "whisper" {
		add(bad("stt_service", "stt_service is whisper but wire-pod is running "+svc+" (no OpenAI key, or the whisper build is missing)",
			"set openai_api_key in the app config and restart; check the app logs for \"falling back to vosk\""))
	}
	switch svc {
	case "whisper":
		if openaiKey {
			add(pass("stt_service", "whisper with an OpenAI key set"))
		} else {
			add(bad("stt_service", "stt_service is whisper but openai_api_key is empty (the pod falls back to vosk)",
				"set openai_api_key in the app config, or set stt_service to vosk"))
		}
		if sb, err := os.ReadFile(a.statePath("stt-status.json")); err == nil {
			var st struct {
				LastError   string `json:"last_error"`
				LastErrorAt string `json:"last_error_at"`
				LastOKAt    string `json:"last_ok_at"`
			}
			if json.Unmarshal(sb, &st) == nil && st.LastError != "" && st.LastErrorAt > st.LastOKAt {
				add(bad("stt_last_error", "the last speech-to-text call failed: "+scrub(st.LastError),
					"check openai_api_key and the pod's network access to api.openai.com"))
			}
		}
	default:
		if want != "whisper" {
			add(warn("stt_service", "the pod is on vosk (local, one language); the supported fresh install uses whisper",
				"choose stt_service=whisper and set openai_api_key in the app config (see docs/fresh-install.md)"))
		}
		lang := firstNonEmpty(os.Getenv("WIREPOD_STT_LANGUAGE"), "en-US")
		dir := firstNonEmpty(os.Getenv("AW_SETUP_MODEL_DIR"), "/opt/wire-pod/vosk/models")
		if _, err := os.Stat(filepath.Join(dir, lang, "model", "am")); err != nil {
			add(bad("stt_model", "the vosk speech model for "+lang+" is missing",
				"restart the app so the first-run setup downloads it, or switch to whisper"))
		} else {
			add(pass("stt_model", "the vosk model for "+lang+" is on disk"))
		}
	}

	// 4. spoken replies.
	tts := strings.ToLower(os.Getenv("AW_TTS_SERVICE"))
	if tb, err := os.ReadFile(a.statePath("tts-status.json")); err == nil {
		var st struct {
			Engine    string `json:"last_engine"`
			LastAt    string `json:"last_at"`
			LastError string `json:"last_error"`
			ErrorAt   string `json:"last_error_at"`
		}
		if json.Unmarshal(tb, &st) == nil {
			if st.LastError != "" && st.ErrorAt == st.LastAt {
				add(bad("tts", "the last spoken reply fell back to the robot voice: "+scrub(st.LastError),
					"check openai_api_key and the pod's network access to api.openai.com"))
			} else {
				add(pass("tts", "last spoken reply used "+firstNonEmpty(st.Engine, "no engine yet")))
			}
		}
	}
	if (tts == "openai" || tts == "auto" || tts == "") && svc != "whisper" {
		add(warn("tts_engine", "tts_service="+firstNonEmpty(tts, "auto")+" needs stt_service=whisper; the robot keeps its own voice",
			"choose stt_service=whisper with an OpenAI key, or set tts_service=vector"))
	}

	// 5. Knowledge Graph -> workspace agent.
	endpoint := firstNonEmpty(os.Getenv("AW_KG_ENDPOINT"), "https://agents-platform.aw.tekflox.com/v1")
	model := firstNonEmpty(os.Getenv("AW_KG_MODEL"), "agent/vector")
	switch {
	case os.Getenv("AW_KG_ENABLE") != "true":
		add(warn("agent_answers", "agent_answers is off: the robot does not answer general questions through the workspace agent",
			"set agent_answers to true in the app config"))
	case os.Getenv("AW_KG_API_KEY") == "":
		add(bad("agent_key", "agent_answers is on but agent_api_key is empty",
			"create a workspace API key for the vector agent and set it as agent_api_key in the app config"))
	default:
		add(pass("agent_key", "agent_api_key is set"))
		kb, err := a.wpGet(ctx, "/api/get_kg_api")
		var kg struct {
			Enable   bool   `json:"enable"`
			Endpoint string `json:"endpoint"`
			Model    string `json:"model"`
		}
		switch {
		case err != nil:
			add(bad("kg_applied", "cannot read the Knowledge Graph setting: "+scrub(err.Error()), "check that wire-pod is running"))
		case json.Unmarshal(kb, &kg) != nil || !kg.Enable || kg.Endpoint != endpoint || kg.Model != model:
			add(bad("kg_applied", "the Knowledge Graph is not set to "+endpoint+" with model "+model,
				"restart the app so aw-kg-apply re-applies it (aw-workspace-cli restart vector-escape-pod)"))
		default:
			add(pass("kg_applied", "Knowledge Graph points at "+endpoint+" with model "+model))
		}
	}

	// 6. robot.
	rs, err := a.robots()
	if err != nil {
		add(bad("robot_paired", err.Error(), "pair the robot (docs/fresh-install.md, pairing); pairing is browser-only"))
		return cs
	}
	add(pass("robot_paired", fmt.Sprintf("%d robot(s) paired", len(rs))))
	own := a.localIPs()
	for _, r := range rs {
		if a.RobotIP == "" && own[r.RecordedIP] {
			add(bad("robot_ip", "robot "+r.Esn+" is recorded under this pod's own address ("+r.RecordedIP+"), which the pod cannot dial back",
				"set robot_ip in the app config to the robot's LAN address"))
		}
		addr := net.JoinHostPort(r.IP, a.RobotPort)
		if tcpOpenCtx(ctx, addr) {
			add(pass("robot_reachable", "robot "+r.Esn+" answers on "+addr))
		} else {
			add(bad("robot_reachable", "robot "+r.Esn+" does not answer on "+addr,
				"check that the robot is on its charger and on the same network as the pod, and that robot_ip is correct"))
		}
	}
	add(a.eventChecks()...)
	add(a.presenceChecks()...)
	return cs
}

func (a *App) selfCheckJSON(ctx context.Context) map[string]any {
	cs := a.selfChecks(ctx)
	ok := true
	for _, c := range cs {
		if c.Level == "fail" {
			ok = false
		}
	}
	// "pending" is the list the workspace doctor prints for a failing self-check, so the failing checks and
	// their recovery steps reach the operator without a core change.
	pending := []string{}
	for _, c := range cs {
		if c.Level == "fail" {
			pending = append(pending, c.ID+": "+c.Fix)
		}
	}
	return map[string]any{"ok": ok, "pending": pending, "checks": cs}
}

// liveProbe asks the agent endpoint two questions as one throwaway user: the first plants a random word,
// the second sends only a new message and passes when the reply carries the word, which proves the agent
// resumes the conversation by user id (resume_by_user) without the pod replaying history.
func (a *App) liveProbe(ctx context.Context) Check {
	key := os.Getenv("AW_KG_API_KEY")
	if key == "" {
		return bad("agent_live", "agent_api_key is empty", "set agent_api_key in the app config")
	}
	endpoint := strings.TrimRight(firstNonEmpty(os.Getenv("AW_KG_ENDPOINT"), "https://agents-platform.aw.tekflox.com/v1"), "/")
	model := firstNonEmpty(os.Getenv("AW_KG_MODEL"), "agent/vector")
	rb := make([]byte, 6)
	rand.Read(rb)
	id := "selfcheck-" + hex.EncodeToString(rb)
	word := "word" + hex.EncodeToString(rb[:3])
	ask := func(q string) (string, error) {
		body, _ := json.Marshal(map[string]any{"model": model, "user": id, "stream": false,
			"messages": []map[string]string{{"role": "user", "content": q}}})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := a.HTTP.Do(req)
		if err != nil {
			return "", fmt.Errorf("%s", scrub(err.Error()))
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode >= 400 {
			return "", fmt.Errorf("HTTP %d from the agent endpoint", resp.StatusCode)
		}
		var v struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if json.Unmarshal(b, &v) != nil || len(v.Choices) == 0 {
			return "", fmt.Errorf("the agent endpoint answered without a completion")
		}
		return v.Choices[0].Message.Content, nil
	}
	fix := "check agent_api_key, agent_endpoint and agent_model, and that the vector agent exists on the workspace"
	if _, err := ask("Remember this code word: " + word + ". Reply with only: ok"); err != nil {
		return bad("agent_live", "first turn failed: "+err.Error(), fix)
	}
	r2, err := ask("What code word did I just give you? Reply with only the word.")
	if err != nil {
		return bad("agent_live", "second turn failed: "+err.Error(), fix)
	}
	if !strings.Contains(strings.ToLower(r2), word) {
		return bad("agent_live", "the agent answered both turns but did not remember the first (conversation is not resumed by user)",
			"make sure the vector agent has params.resume_by_user true (re-install or reconcile the app's agents)")
	}
	return pass("agent_live", "the agent answered and resumed the conversation by user")
}

func (a *App) serveSelfCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	timeout := 120 * time.Second
	if r.URL.Path == "/selfcheck" {
		timeout = selfCheckBudget // the workspace doctor gives up after 20s; answer before that
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	switch r.URL.Path {
	case "/selfcheck":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, `{"error":"GET only"}`, http.StatusMethodNotAllowed)
			return
		}
		json.NewEncoder(w).Encode(a.selfCheckJSON(ctx))
	case "/selfcheck/live":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, `{"error":"POST only: this spends a model call"}`, http.StatusMethodNotAllowed)
			return
		}
		c := a.liveProbe(ctx)
		json.NewEncoder(w).Encode(map[string]any{"ok": c.OK, "checks": []Check{c}})
	default:
		http.NotFound(w, r)
	}
}
