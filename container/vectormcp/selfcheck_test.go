package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type scEnv struct {
	app    *App
	cfg    string // /api/get_config body
	kg     string // /api/get_kg_api body
	stt    string // /api/get_stt_info body
	stall  time.Duration
	data   string
	robot  net.Listener
	listen []net.Listener
}

func openPort(t *testing.T) (net.Listener, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l, strings.Split(l.Addr().String(), ":")[1]
}

const (
	cfgDone = `{"pastinitialsetup":true,"server":{"port":"443"}}`
	cfgNew  = `{"pastinitialsetup":false,"server":{"port":""}}`
)

// newSC builds an App against a fake wire-pod. Every key is a distinctive string so a leak is greppable.
func newSC(t *testing.T) *scEnv {
	t.Helper()
	e := &scEnv{cfg: cfgDone, data: t.TempDir(), stt: `{"provider":"whisper","language":"en-US"}`}
	e.kg = `{"enable":true,"provider":"custom","endpoint":"https://agents.test/v1","model":"agent/vector","key":"***"}`
	wp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e.stall > 0 {
			select {
			case <-time.After(e.stall):
			case <-r.Context().Done():
				return
			}
		}
		switch r.URL.Path {
		case "/api/get_stt_info":
			w.Write([]byte(e.stt))
		case "/api/get_config":
			w.Write([]byte(e.cfg))
		case "/api/get_kg_api":
			w.Write([]byte(e.kg))
		default:
			w.Write([]byte("ok"))
		}
	}))
	t.Cleanup(wp.Close)
	t.Setenv("VECTORMCP_WIREPOD", wp.URL)
	t.Setenv("WIREPOD_DATA_DIR", e.data)
	t.Setenv("WIREPOD_STT_SERVICE", "whisper")
	t.Setenv("OPENAI_KEY", "sk-OPENAISECRET123")
	t.Setenv("AW_KG_ENABLE", "true")
	t.Setenv("AW_KG_API_KEY", "AGENTSECRET456")
	t.Setenv("AW_KG_ENDPOINT", "https://agents.test/v1")
	t.Setenv("AW_KG_MODEL", "agent/vector")
	t.Setenv("AW_TTS_SERVICE", "auto")
	t.Setenv("WIREPOD_ROBOT_IP", "")
	t.Setenv("AW_SETUP_MODEL_DIR", filepath.Join(e.data, "models"))
	rl, rport := openPort(t)
	e.robot = rl
	t.Setenv("VECTORMCP_ROBOT_PORT", rport)
	e.app = NewApp()
	e.app.localIPs = func() map[string]bool { return map[string]bool{"172.17.0.2": true} }
	e.app.listeners = nil
	for i := 0; i < 3; i++ {
		l, p := openPort(t)
		e.listen = append(e.listen, l)
		e.app.listeners = append(e.app.listeners, p)
	}
	os.MkdirAll(filepath.Join(e.data, "chipper", "jdocs"), 0o755)
	e.pair("127.0.0.1")
	return e
}

func (e *scEnv) pair(ip string) {
	info := `{"global_guid":"G","robots":[{"esn":"00e00000","ip_address":"` + ip + `","guid":"g","activated":true}]}`
	os.WriteFile(filepath.Join(e.data, "chipper", "jdocs", "botSdkInfo.json"), []byte(info), 0o644)
}

type report struct {
	OK     bool    `json:"ok"`
	Checks []Check `json:"checks"`
}

func (e *scEnv) get(t *testing.T) (report, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	e.app.ServeHTTP(rec, httptest.NewRequest("GET", "/selfcheck", nil))
	var r report
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatalf("bad body %q: %v", rec.Body.String(), err)
	}
	return r, rec.Body.String()
}

func (r report) by(id string) []Check {
	var out []Check
	for _, c := range r.Checks {
		if c.ID == id {
			out = append(out, c)
		}
	}
	return out
}

func (r report) failing() []string {
	var ids []string
	for _, c := range r.Checks {
		if c.Level == "fail" {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

func TestSelfCheckHealthyPodIsGreen(t *testing.T) {
	e := newSC(t)
	r, _ := e.get(t)
	if !r.OK || len(r.failing()) != 0 {
		t.Fatalf("expected green, failing=%v: %+v", r.failing(), r.Checks)
	}
	for _, id := range []string{"setup_complete", "stt_service", "agent_key", "kg_applied", "robot_paired", "robot_reachable"} {
		if len(r.by(id)) == 0 {
			t.Errorf("missing check %s", id)
		}
	}
	if len(r.by("listener_"+e.app.listeners[0])) != 1 {
		t.Errorf("each listener gets its own check")
	}
}

func TestSelfCheckCleanPodIsRedNamingTheMissingItemsWithoutSecrets(t *testing.T) {
	e := newSC(t)
	e.cfg = cfgNew
	e.kg = `{"enable":false}`
	os.Remove(filepath.Join(e.data, "chipper", "jdocs", "botSdkInfo.json"))
	for _, l := range e.listen {
		l.Close()
	}
	r, body := e.get(t)
	if r.OK {
		t.Fatal("a clean pod must not be green")
	}
	got := strings.Join(r.failing(), ",")
	for _, want := range []string{"setup_complete", "listener_", "kg_applied", "robot_paired"} {
		if !strings.Contains(got, want) {
			t.Errorf("failing %q does not name %s", got, want)
		}
	}
	for _, c := range r.Checks {
		if c.Level == "fail" && c.Fix == "" {
			t.Errorf("failing check %s has no corrective step", c.ID)
		}
	}
	for _, secret := range []string{"OPENAISECRET", "AGENTSECRET"} {
		if strings.Contains(body, secret) {
			t.Fatalf("secret %s leaked into the self-check output", secret)
		}
	}
}

func TestSelfCheckMissingKeys(t *testing.T) {
	e := newSC(t)
	t.Setenv("AW_KG_API_KEY", "")
	t.Setenv("OPENAI_KEY", "")
	e.app = e.rebuild(t)
	r, _ := e.get(t)
	got := strings.Join(r.failing(), ",")
	if !strings.Contains(got, "agent_key") || !strings.Contains(got, "stt_service") {
		t.Fatalf("failing=%v", r.failing())
	}
}

// rebuild re-reads the environment (NewApp snapshots it) and keeps the test hooks.
func (e *scEnv) rebuild(t *testing.T) *App {
	a := NewApp()
	a.localIPs, a.listeners = e.app.localIPs, e.app.listeners
	return a
}

func TestSelfCheckVoskIsFlaggedAndMissingModelFails(t *testing.T) {
	e := newSC(t)
	t.Setenv("WIREPOD_STT_SERVICE", "vosk")
	t.Setenv("WIREPOD_STT_LANGUAGE", "en-US")
	e.stt = `{"provider":"vosk"}`
	e.app = e.rebuild(t)
	r, _ := e.get(t)
	if c := r.by("stt_service"); len(c) != 1 || c[0].Level != "warn" || c[0].OK {
		t.Fatalf("vosk must be flagged as a warning: %+v", c)
	}
	if c := r.by("stt_model"); len(c) != 1 || c[0].Level != "fail" {
		t.Fatalf("missing model must fail: %+v", c)
	}
	if r.OK {
		t.Fatal("a missing model must make the report red")
	}
	os.MkdirAll(filepath.Join(e.data, "models", "en-US", "model", "am"), 0o755)
	r, _ = e.get(t)
	if c := r.by("stt_model"); len(c) != 1 || !c[0].OK {
		t.Fatalf("model on disk must pass: %+v", c)
	}
	if !r.OK {
		t.Fatalf("a vosk pod with its model is a warning, not red: %v", r.failing())
	}
}

func TestSelfCheckKnowledgeGraphMustMatchConfiguredEndpointAndModel(t *testing.T) {
	for _, kg := range []string{
		`{"enable":true,"endpoint":"https://other.test/v1","model":"agent/vector"}`,
		`{"enable":true,"endpoint":"https://agents.test/v1","model":"gpt-4o"}`,
		`{"enable":false,"endpoint":"https://agents.test/v1","model":"agent/vector"}`,
	} {
		e := newSC(t)
		e.kg = kg
		r, _ := e.get(t)
		if c := r.by("kg_applied"); len(c) != 1 || c[0].Level != "fail" {
			t.Errorf("kg %s should fail: %+v", kg, c)
		}
	}
}

func TestSelfCheckRobotRecordedAsThePodItself(t *testing.T) {
	e := newSC(t)
	e.pair("172.17.0.2")
	e.app.RobotIP = ""
	r, _ := e.get(t)
	if c := r.by("robot_ip"); len(c) != 1 || c[0].Level != "fail" || !strings.Contains(c[0].Fix, "robot_ip") {
		t.Fatalf("own-address robot must fail robot_ip: %+v", r.Checks)
	}
	// with robot_ip set the problem is solved: no robot_ip failure
	e.app.RobotIP = "127.0.0.1"
	r, _ = e.get(t)
	if len(r.by("robot_ip")) != 0 {
		t.Fatalf("robot_ip set, check should not fire: %+v", r.by("robot_ip"))
	}
}

func TestSelfCheckRobotUnreachable(t *testing.T) {
	e := newSC(t)
	e.robot.Close()
	r, _ := e.get(t)
	if c := r.by("robot_reachable"); len(c) != 1 || c[0].Level != "fail" {
		t.Fatalf("closed robot port must fail: %+v", c)
	}
}

func TestSelfCheckTTSFallbackAndSTTErrorShowRedacted(t *testing.T) {
	e := newSC(t)
	os.MkdirAll(filepath.Join(e.data, "vectormcp"), 0o755)
	os.WriteFile(filepath.Join(e.data, "vectormcp", "tts-status.json"),
		[]byte(`{"last_engine":"vector","last_at":"T2","last_error":"openai 401 key sk-OTHERKEYVALUE999 and sk-OPENAISECRET123","last_error_at":"T2"}`), 0o600)
	os.WriteFile(filepath.Join(e.data, "vectormcp", "stt-status.json"),
		[]byte(`{"last_error":"whisper 429","last_error_at":"T3","last_ok_at":"T1"}`), 0o600)
	r, body := e.get(t)
	if len(r.by("tts")) != 1 || r.by("tts")[0].Level != "fail" || len(r.by("stt_last_error")) != 1 {
		t.Fatalf("tts and stt errors must show: %+v", r.Checks)
	}
	if strings.Contains(body, "OPENAISECRET") || strings.Contains(body, "OTHERKEYVALUE") {
		t.Fatal("key leaked through an upstream error text")
	}
}

func TestSelfCheckRoutesAreReadOnlyAndLiveIsOptIn(t *testing.T) {
	e := newSC(t)
	rec := httptest.NewRecorder()
	e.app.ServeHTTP(rec, httptest.NewRequest("POST", "/selfcheck", nil))
	if rec.Code != 405 {
		t.Fatalf("POST /selfcheck = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	e.app.ServeHTTP(rec, httptest.NewRequest("GET", "/selfcheck/live", nil))
	if rec.Code != 405 {
		t.Fatalf("GET /selfcheck/live must not spend a model call: %d", rec.Code)
	}
}

// fakeAgent remembers the code word per user, like an agent with resume_by_user.
type fakeAgent struct {
	mu       sync.Mutex
	memory   map[string]string
	amnesia  bool
	users    []string
	msgCount []int
	auth     string
}

func (f *fakeAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var b struct {
		User     string `json:"user"`
		Model    string `json:"model"`
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	json.NewDecoder(r.Body).Decode(&b)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = r.Header.Get("Authorization")
	f.users = append(f.users, b.User)
	f.msgCount = append(f.msgCount, len(b.Messages))
	q := b.Messages[len(b.Messages)-1].Content
	reply := "ok"
	if i := strings.Index(q, "code word: "); i >= 0 {
		f.memory[b.User] = strings.TrimSuffix(strings.Fields(q[i+len("code word: "):])[0], ".")
	} else if !f.amnesia {
		reply = f.memory[b.User]
	} else {
		reply = "I do not know"
	}
	json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]string{"content": reply}}}})
}

func TestLiveProbeResumesByUserWithoutReplayingHistory(t *testing.T) {
	e := newSC(t)
	fa := &fakeAgent{memory: map[string]string{}}
	hs := httptest.NewServer(fa)
	defer hs.Close()
	t.Setenv("AW_KG_ENDPOINT", hs.URL)
	e.app = e.rebuild(t)
	rec := httptest.NewRecorder()
	e.app.ServeHTTP(rec, httptest.NewRequest("POST", "/selfcheck/live", nil))
	var r report
	json.Unmarshal(rec.Body.Bytes(), &r)
	if !r.OK || len(r.Checks) != 1 || r.Checks[0].ID != "agent_live" {
		t.Fatalf("%s", rec.Body.String())
	}
	if len(fa.users) != 2 || fa.users[0] != fa.users[1] || !strings.HasPrefix(fa.users[0], "selfcheck-") {
		t.Fatalf("both turns must share one throwaway user id: %v", fa.users)
	}
	if fa.msgCount[0] != 1 || fa.msgCount[1] != 1 {
		t.Fatalf("history must not be replayed: %v", fa.msgCount)
	}
	if strings.Contains(rec.Body.String(), "AGENTSECRET") {
		t.Fatal("agent key leaked")
	}
	if fa.auth != "Bearer AGENTSECRET456" {
		t.Fatalf("the agent key must authenticate the call, got %q", fa.auth)
	}
}

func TestLiveProbeFailsWhenTheAgentDoesNotResume(t *testing.T) {
	e := newSC(t)
	fa := &fakeAgent{memory: map[string]string{}, amnesia: true}
	hs := httptest.NewServer(fa)
	defer hs.Close()
	t.Setenv("AW_KG_ENDPOINT", hs.URL)
	e.app = e.rebuild(t)
	c := e.app.liveProbe(context.Background())
	if c.OK || !strings.Contains(c.Fix, "resume_by_user") {
		t.Fatalf("%+v", c)
	}
}

func TestSelfCheckReportsTheSpeechBackendWirePodActuallyRuns(t *testing.T) {
	e := newSC(t)                                    // env says whisper with a key
	e.stt = `{"provider":"vosk","language":"en-US"}` // entrypoint fell back: whisper binary missing
	r, _ := e.get(t)
	c := r.by("stt_service")
	if len(c) != 1 || c[0].Level != "fail" || !strings.Contains(c[0].Detail, "vosk") {
		t.Fatalf("a pod that fell back to vosk must not be reported as whisper-ready: %+v", c)
	}
	if len(r.by("stt_model")) != 1 {
		t.Fatalf("the vosk model must be checked for the backend actually running: %+v", r.Checks)
	}
}

func TestSelfCheckStalledWirePodStillYieldsAStructuredReport(t *testing.T) {
	e := newSC(t)
	e.stall = time.Minute
	e.app.wpTimeout = 150 * time.Millisecond
	start := time.Now()
	r, _ := e.get(t)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("report took %s", d)
	}
	if c := r.by("setup_complete"); len(c) != 1 || c[0].Level != "fail" || c[0].Fix == "" {
		t.Fatalf("setup failure and its fix must survive a stalled wire-pod: %+v", r.Checks)
	}
	if len(r.by("robot_reachable")) != 1 {
		t.Fatalf("checks after the stalled call must still run: %+v", r.Checks)
	}
}

func TestSelfCheckPendingListsFailuresWithTheirFix(t *testing.T) {
	e := newSC(t)
	e.cfg = cfgNew
	rec := httptest.NewRecorder()
	e.app.ServeHTTP(rec, httptest.NewRequest("GET", "/selfcheck", nil))
	var v struct {
		Pending []string `json:"pending"`
	}
	json.Unmarshal(rec.Body.Bytes(), &v)
	if len(v.Pending) != 1 || !strings.HasPrefix(v.Pending[0], "setup_complete: ") || !strings.Contains(v.Pending[0], "first-run setup") {
		t.Fatalf("pending=%v", v.Pending)
	}
}
