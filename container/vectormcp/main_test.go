package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

var jpegBytes = []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 16, 'J', 'F', 'I', 'F', 0, 1, 1, 0, 0, 1, 0, 1, 0, 0, 0xFF, 0xD9}

// fakeRobot is a TLS gRPC Vector.
type fakeRobot struct {
	vectorpb.UnimplementedExternalInterfaceServer
	mu            sync.Mutex
	calls         []string
	said          []string
	auth          string
	released      bool
	updates       []string
	holdOpen      bool
	updAuth       string
	failUpd       bool
	updBody       string // optional HTTP 200 body to answer instead of {}
	onUpdate      func(map[string]any)
	played        [][3]uint32 // audio streams: frame rate, volume, bytes
	stopForbidden bool
	status        uint32 // robot_state status bits; 0 means on-charger
	failList      int    // ListAnimations fails this many times with DeadlineExceeded first
	failState     int    // EventStream fails this many times with DeadlineExceeded first
	listCalls     int
	stateCalls    int
	onList        func()                         // called when a ListAnimations failure is injected
	battery       *vectorpb.BatteryStateResponse // nil = 4.1 V on the charger platform
	batteryErr    bool
	batteryCalls  int
	stream        bool   // EventStream stays open and keeps sending
	mute          bool   // stream open but silent
	onSay         func() // called when SayText arrives
	chargerSeen   bool   // object_event streams report the charger
	dockResult    vectorpb.BehaviorResults
	dockErr       error
	dockDelay     time.Duration
	onDock        func()
	failTurn      bool
}

func (f *fakeRobot) rec(s string) { f.mu.Lock(); f.calls = append(f.calls, s); f.mu.Unlock() }
func (f *fakeRobot) has(s string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == s {
			return true
		}
	}
	return false
}

func (f *fakeRobot) VersionState(ctx context.Context, _ *vectorpb.VersionStateRequest) (*vectorpb.VersionStateResponse, error) {
	if md, ok := metadata.FromIncomingContext(ctx); ok && len(md["authorization"]) > 0 {
		f.mu.Lock()
		f.auth = md["authorization"][0]
		f.mu.Unlock()
	}
	return &vectorpb.VersionStateResponse{OsVersion: "1.8.0-fake"}, nil
}
func (f *fakeRobot) BatteryState(context.Context, *vectorpb.BatteryStateRequest) (*vectorpb.BatteryStateResponse, error) {
	f.mu.Lock()
	f.batteryCalls++
	b, fail := f.battery, f.batteryErr
	f.mu.Unlock()
	if fail {
		return nil, status.Error(codes.Unavailable, "battery down")
	}
	if b != nil {
		return b, nil
	}
	return &vectorpb.BatteryStateResponse{BatteryVolts: 4.1, IsOnChargerPlatform: true}, nil
}
func (f *fakeRobot) BehaviorControl(st vectorpb.ExternalInterface_BehaviorControlServer) error {
	for {
		m, err := st.Recv()
		if err != nil {
			return nil
		}
		if m.GetControlRequest() != nil {
			f.rec("control")
			st.Send(&vectorpb.BehaviorControlResponse{ResponseType: &vectorpb.BehaviorControlResponse_ControlGrantedResponse{ControlGrantedResponse: &vectorpb.ControlGrantedResponse{}}})
		}
		if m.GetControlRelease() != nil {
			f.mu.Lock()
			f.released = true
			f.mu.Unlock()
			if f.holdOpen { // acknowledge like the robot does, but keep the response stream open
				st.Send(&vectorpb.BehaviorControlResponse{ResponseType: &vectorpb.BehaviorControlResponse_ControlLostEvent{ControlLostEvent: &vectorpb.ControlLostResponse{}}})
				<-st.Context().Done()
				return nil
			}
		}
	}
}
func (f *fakeRobot) SayText(_ context.Context, r *vectorpb.SayTextRequest) (*vectorpb.SayTextResponse, error) {
	f.mu.Lock()
	f.said = append(f.said, r.Text)
	f.mu.Unlock()
	f.rec("say")
	f.mu.Lock()
	cb := f.onSay
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
	return &vectorpb.SayTextResponse{}, nil
}
func (f *fakeRobot) DriveWheels(context.Context, *vectorpb.DriveWheelsRequest) (*vectorpb.DriveWheelsResponse, error) {
	f.rec("drive")
	return &vectorpb.DriveWheelsResponse{}, nil
}
func (f *fakeRobot) StopAllMotors(context.Context, *vectorpb.StopAllMotorsRequest) (*vectorpb.StopAllMotorsResponse, error) {
	f.rec("stop")
	if f.stopForbidden {
		return &vectorpb.StopAllMotorsResponse{Status: &vectorpb.ResponseStatus{Code: vectorpb.ResponseStatus_FORBIDDEN}}, nil
	}
	return &vectorpb.StopAllMotorsResponse{}, nil
}
func (f *fakeRobot) CaptureSingleImage(context.Context, *vectorpb.CaptureSingleImageRequest) (*vectorpb.CaptureSingleImageResponse, error) {
	return &vectorpb.CaptureSingleImageResponse{Data: jpegBytes, ImageEncoding: vectorpb.ImageChunk_JPEG_COLOR}, nil
}
func (f *fakeRobot) statusBits() uint32 {
	if f.status != 0 {
		return f.status
	}
	return uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_ON_CHARGER)
}
func (f *fakeRobot) EventStream(req *vectorpb.EventRequest, st vectorpb.ExternalInterface_EventStreamServer) error {
	f.mu.Lock()
	f.stateCalls++
	fail := f.failState > 0
	if fail {
		f.failState--
	}
	f.mu.Unlock()
	if fail {
		return status.Error(codes.DeadlineExceeded, "no event")
	}
	for _, w := range req.GetWhiteList().GetList() {
		if w == "object_event" {
			f.mu.Lock()
			seen := f.chargerSeen
			f.mu.Unlock()
			if !seen {
				return nil // stream ends with nothing observed
			}
			return st.Send(&vectorpb.EventResponse{Event: &vectorpb.Event{EventType: &vectorpb.Event_ObjectEvent{ObjectEvent: &vectorpb.ObjectEvent{
				ObjectEventType: &vectorpb.ObjectEvent_RobotObservedObject{RobotObservedObject: &vectorpb.RobotObservedObject{ObjectType: vectorpb.ObjectType_CHARGER_BASIC}}}}}})
		}
	}
	send := func() error {
		f.mu.Lock()
		bits := f.statusBits()
		f.mu.Unlock()
		return st.Send(&vectorpb.EventResponse{Event: &vectorpb.Event{EventType: &vectorpb.Event_RobotState{RobotState: &vectorpb.RobotState{
			Status: bits, HeadAngleRad: 0.5, TouchData: &vectorpb.TouchData{RawTouchValue: 7}}}}})
	}
	if !f.stream {
		return send()
	}
	for { // long-lived stream used by the event monitor tests
		if f.silent() {
			<-st.Context().Done()
			return nil
		}
		if err := send(); err != nil {
			return err
		}
		select {
		case <-st.Context().Done():
			return nil
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (f *fakeRobot) silent() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.mute }
func (f *fakeRobot) DriveOnCharger(ctx context.Context, _ *vectorpb.DriveOnChargerRequest) (*vectorpb.DriveOnChargerResponse, error) {
	f.rec("dock")
	if f.onDock != nil {
		f.onDock()
	}
	f.mu.Lock()
	res, err, d := f.dockResult, f.dockErr, f.dockDelay
	f.mu.Unlock()
	if d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
	if err != nil {
		return nil, err
	}
	if res == 0 && !f.dockExplicit() {
		res = vectorpb.BehaviorResults_BEHAVIOR_COMPLETE_STATE
	}
	return &vectorpb.DriveOnChargerResponse{Result: res}, nil
}
func (f *fakeRobot) dockExplicit() bool { return f.dockResult != 0 }

// ServeHTTP is the robot's HTTPS gateway (same port as gRPC), like the real robot's /v1/update_settings.
func (f *fakeRobot) update(rw http.ResponseWriter, r *http.Request) {
	var b struct {
		Settings map[string]any `json:"settings"`
	}
	json.NewDecoder(r.Body).Decode(&b)
	f.mu.Lock()
	f.updAuth = r.Header.Get("Authorization")
	fail := f.failUpd
	raw, _ := json.Marshal(b.Settings)
	f.updates = append(f.updates, string(raw))
	f.mu.Unlock()
	if fail || r.URL.Path != "/v1/update_settings" {
		http.Error(rw, "nope", 500)
		return
	}
	if f.onUpdate != nil {
		f.onUpdate(b.Settings)
	}
	if f.updBody != "" {
		rw.Write([]byte(f.updBody))
		return
	}
	rw.Write([]byte("{}"))
}

// fakeWirePod records every request and models the settings jdoc.
type fakeWirePod struct {
	mu       sync.Mutex
	log      []string
	settings map[string]any
	failVol  bool
	deadline bool // volume writes fail with a non-closing RPC error
	stale    bool // wire-pod's cached robot connection is closed until /api-sdk/disconnect
}

func (w *fakeWirePod) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, r.URL.Path)
	// like wire-pod's Lookup, SDK handlers only match an explicit, known ESN
	if strings.HasPrefix(r.URL.Path, "/api-sdk/") && r.FormValue("serial") != "00e00000" && r.FormValue("serial") != "00e00001" {
		rw.Write([]byte("error: robot " + r.FormValue("serial") + " not found in bot info"))
		return
	}
	if r.URL.Path == "/api-sdk/disconnect" {
		w.stale = false
		rw.Write([]byte("done"))
		return
	}
	if w.stale && r.URL.Path == "/api-sdk/get_sdk_settings" {
		rw.Write([]byte("rpc error: code = Canceled desc = grpc: the client connection is closing"))
		return
	}
	switch r.URL.Path {
	case "/api-sdk/cloud_intent":
		if w.deadline {
			rw.Write([]byte("error: rpc error: code = DeadlineExceeded desc = context deadline exceeded"))
			return
		}
		rw.Write([]byte("done"))
	case "/api-sdk/volume":
		if w.deadline {
			rw.Write([]byte("error: rpc error: code = DeadlineExceeded desc = context deadline exceeded"))
			return
		}
		if w.failVol {
			rw.Write([]byte("error: bot not connected"))
			return
		}
		w.settings["master_volume"] = json.Number(r.FormValue("volume"))
		rw.Write([]byte("done"))
	case "/api-sdk/location":
		w.settings["default_location"] = r.FormValue("location")
		rw.Write([]byte("done"))
	case "/api-sdk/get_sdk_settings":
		json.NewEncoder(rw).Encode(w.settings)
	case "/api/is_running":
		rw.Write([]byte("true"))
	case "/api/get_stt_info":
		rw.Write([]byte(`{"provider":"whisper","language":"pt-BR"}`))
	case "/api/get_kg_api":
		rw.Write([]byte(`{"provider":"openai","key":"sk-****1234"}`))
	case "/api/set_kg_api":
		b := new(bytes.Buffer)
		b.ReadFrom(r.Body)
		w.log = append(w.log, "body:"+b.String())
		rw.Write([]byte("Changes successfully applied."))
	default:
		rw.Write([]byte("ok"))
	}
}

func (w *fakeWirePod) paths() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.log...)
}

type env_ struct {
	app    *App
	robot  *fakeRobot
	wp     *fakeWirePod
	data   string
	images string
}

func selfSigned(t *testing.T) tls.Certificate {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
}

func newEnv(t *testing.T, paired bool) *env_ {
	t.Helper()
	e := &env_{robot: &fakeRobot{}, wp: &fakeWirePod{settings: map[string]any{"master_volume": json.Number("4"), "default_location": "Test City"}}}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	vectorpb.RegisterExternalInterfaceServer(gs, e.robot)
	hsrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			gs.ServeHTTP(w, r)
			return
		}
		e.robot.update(w, r)
	}), TLSConfig: &tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}}
	go hsrv.ServeTLS(lis, "", "")
	t.Cleanup(func() { hsrv.Close() })
	hs := httptest.NewServer(e.wp)
	t.Cleanup(hs.Close)

	e.data, e.images = t.TempDir(), t.TempDir()
	if paired {
		os.MkdirAll(filepath.Join(e.data, "chipper", "jdocs"), 0o755)
		info := `{"global_guid":"GLOBAL","robots":[{"esn":"00e00000","ip_address":"10.9.9.9","guid":"robot-guid","activated":true}]}`
		os.WriteFile(filepath.Join(e.data, "chipper", "jdocs", "botSdkInfo.json"), []byte(info), 0o644)
	}
	t.Setenv("WIREPOD_DATA_DIR", e.data)
	t.Setenv("VECTORMCP_IMAGES", e.images)
	t.Setenv("VECTORMCP_WIREPOD", hs.URL)
	t.Setenv("VECTORMCP_ROBOT_PORT", strings.Split(lis.Addr().String(), ":")[1])
	t.Setenv("WIREPOD_ROBOT_IP", "127.0.0.1") // the recorded IP is a NAT address; the override must win
	e.robot.onUpdate = func(s map[string]any) {
		e.wp.mu.Lock()
		defer e.wp.mu.Unlock()
		for k, v := range s {
			if f, ok := v.(float64); ok {
				v = json.Number(strconv.Itoa(int(f)))
			}
			e.wp.settings[k] = v
		}
	}
	e.app = NewApp()
	return e
}

func ptr[T any](v T) *T { return &v }

// call posts a JSON-RPC tools/call through the real HTTP handler.
func (e *env_) call(t *testing.T, name string, args map[string]any) (res struct {
	Content []Content `json:"content"`
	IsError bool      `json:"isError"`
}) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	rec := httptest.NewRecorder()
	e.app.ServeHTTP(rec, httptest.NewRequest("POST", "/mcp", bytes.NewReader(body)))
	var out struct {
		Result *struct {
			Content []Content `json:"content"`
			IsError bool      `json:"isError"`
		} `json:"result"`
		Error *rpcErr `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Result == nil {
		t.Fatalf("bad response %q: %v", rec.Body.String(), err)
	}
	return *out.Result
}

func TestProtocolAndToolSurface(t *testing.T) {
	e := newEnv(t, false)
	rec := httptest.NewRecorder()
	e.app.ServeHTTP(rec, httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)))
	if rec.Code != 202 {
		t.Fatalf("notification must be 202, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	e.app.ServeHTTP(rec, httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)))
	if !strings.Contains(rec.Body.String(), `"protocolVersion"`) {
		t.Fatal(rec.Body.String())
	}
	rec = httptest.NewRecorder()
	e.app.ServeHTTP(rec, httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)))
	var l struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	json.Unmarshal(rec.Body.Bytes(), &l)
	if n := len(l.Result.Tools); n < 55 {
		t.Fatalf("expected ~55+ tools, got %d", n)
	}
	for _, tl := range l.Result.Tools {
		if tl.Description == "" || tl.InputSchema["type"] != "object" {
			t.Errorf("tool %s lacks description or object schema", tl.Name)
		}
	}
	rec = httptest.NewRecorder()
	e.app.ServeHTTP(rec, httptest.NewRequest("GET", "/mcp", nil))
	if rec.Code != 405 {
		t.Fatalf("GET /mcp should be 405, got %d", rec.Code)
	}
}

func TestNoRobotFailsClearly(t *testing.T) {
	e := newEnv(t, false)
	for _, tool := range []string{"say_text", "get_status", "take_photo", "list_robots"} {
		r := e.call(t, tool, map[string]any{"text": "hi"})
		if !r.IsError || !strings.Contains(r.Content[0].Text, "no robot paired with this pod") {
			t.Errorf("%s: want clear no-robot error, got %+v", tool, r)
		}
	}
}

func TestSayTextAcquiresAndReleasesControl(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "say_text", map[string]any{"text": "Hello"})
	if r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	if len(e.robot.said) != 1 || e.robot.said[0] != "Hello" || !e.robot.has("control") {
		t.Fatalf("robot saw %+v", e.robot.calls)
	}
	e.robot.mu.Lock()
	rel := e.robot.released
	e.robot.mu.Unlock()
	if !rel {
		t.Fatal("behavior control was not released")
	}
}

func TestLongTextIsChunked(t *testing.T) {
	e := newEnv(t, true)
	long := strings.Repeat("word ", 300)
	if r := e.call(t, "say_text", map[string]any{"text": long}); r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	if len(e.robot.said) < 3 {
		t.Fatalf("expected the text to be split, got %d chunks", len(e.robot.said))
	}
	for _, s := range e.robot.said {
		if len([]rune(s)) >= 600 {
			t.Fatalf("chunk of %d runes", len([]rune(s)))
		}
	}
}

func TestSettingsWriteIsFollowedByResync(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "set_volume", map[string]any{"level": 2})
	if r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	p := e.wp.paths()
	if len(p) != 1 || p[0] != "/api-sdk/get_sdk_settings" {
		t.Fatalf("the write goes to the robot and must be followed by wire-pod's get_sdk_settings, got %v", p)
	}
	if len(e.robot.updates) != 1 || e.robot.updates[0] != `{"master_volume":2}` || e.robot.updAuth != "Bearer robot-guid" {
		t.Fatalf("robot saw %v auth %q", e.robot.updates, e.robot.updAuth)
	}
	if !strings.Contains(r.Content[0].Text, `"master_volume": 2`) {
		t.Fatal(r.Content[0].Text)
	}
	g := e.call(t, "set_location", map[string]any{"default_location": "Berlin, Germany"})
	if g.IsError || !strings.Contains(g.Content[0].Text, "Berlin, Germany") {
		t.Fatalf("%+v", g)
	}
}

func TestInvalidArgsNeverReachWirePod(t *testing.T) {
	e := newEnv(t, true)
	for _, a := range []map[string]any{{"level": 9}, {"level": "loud"}, {}} {
		if r := e.call(t, "set_volume", a); !r.IsError {
			t.Errorf("%v should be rejected", a)
		}
	}
	if len(e.wp.paths()) != 0 || len(e.robot.updates) != 0 {
		t.Fatalf("nothing may be called: wire-pod %v robot %v", e.wp.paths(), e.robot.updates)
	}
}

func TestRobotRefusingTheWriteBecomesToolError(t *testing.T) {
	e := newEnv(t, true)
	e.robot.failUpd = true
	r := e.call(t, "set_volume", map[string]any{"level": 1})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "refused") {
		t.Fatalf("%+v", r)
	}
	if contains(e.wp.paths(), "/api-sdk/get_sdk_settings") {
		t.Fatal("no resync is needed when nothing changed")
	}
}

func TestGetStatusAndAuth(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "get_status", nil)
	if r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	for _, want := range []string{`"firmware": "1.8.0-fake"`, `"on_charger": true`, `"online": true`} {
		if !strings.Contains(r.Content[0].Text, want) {
			t.Errorf("missing %s in %s", want, r.Content[0].Text)
		}
	}
	if e.robot.auth != "Bearer robot-guid" {
		t.Fatalf("bearer must be the robot GUID, got %q", e.robot.auth)
	}
}

func TestTakePhotoReturnsRealJPEG(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "take_photo", nil)
	if r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	var img *Content
	for i := range r.Content {
		if r.Content[i].Type == "image" {
			img = &r.Content[i]
		}
	}
	if img == nil || img.MimeType != "image/jpeg" {
		t.Fatalf("no image content: %+v", r.Content)
	}
	b, _ := base64.StdEncoding.DecodeString(img.Data)
	if !bytes.Equal(b, jpegBytes) {
		t.Fatal("image bytes differ")
	}
	files, _ := filepath.Glob(filepath.Join(e.images, "vector-*.jpg"))
	if len(files) != 1 {
		t.Fatalf("photo not saved: %v", files)
	}
}

func TestDriveWheelsCapsAndAlwaysStops(t *testing.T) {
	e := newEnv(t, true)
	if r := e.call(t, "drive_wheels", map[string]any{"left_mmps": 500, "right_mmps": 10, "duration_s": 1}); !r.IsError {
		t.Fatal("speed over the cap must be refused")
	}
	if e.robot.has("drive") {
		t.Fatal("robot must not have been driven")
	}
	if r := e.call(t, "drive_wheels", map[string]any{"left_mmps": 50, "right_mmps": 50, "duration_s": 0.2}); r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	if !e.robot.has("drive") || !e.robot.has("stop") {
		t.Fatalf("expected drive then stop, got %v", e.robot.calls)
	}
}

func TestDestructiveToolsRefuseWithoutTypedConfirmation(t *testing.T) {
	e := newEnv(t, true)
	cases := []struct {
		tool string
		bad  []map[string]any
		good map[string]any
		path string
	}{
		{"wirepod_restart", []map[string]any{{}, {"confirm": true}, {"confirm": "yes"}, {"confirm": "restart wirepod"}}, map[string]any{"confirm": "RESTART WIREPOD"}, ""},
		{"wirepod_delete_bot", []map[string]any{{"serial": "00e00000"}, {"serial": "00e00000", "confirm": true}, {"serial": "00e00000", "confirm": "other"}, {"confirm": "00e00000"}}, map[string]any{"serial": "00e00000", "confirm": "00e00000"}, "/delete_bot"},
		{"wirepod_regenerate_certs", []map[string]any{{}, {"confirm": true}, {"confirm": "REGENERATE"}}, map[string]any{"confirm": "REGENERATE CERTS"}, "/api/generate_certs"},
	}
	flag := filepath.Join(e.app.StateDir, "restart-wirepod")
	for _, c := range cases {
		os.Remove(flag)
		for _, a := range c.bad {
			if r := e.call(t, c.tool, a); !r.IsError || !strings.Contains(r.Content[0].Text, "refused") {
				t.Errorf("%s %v must be refused, got %+v", c.tool, a, r)
			}
		}
		if len(e.wp.paths()) != 0 {
			t.Fatalf("%s reached wire-pod without confirmation: %v", c.tool, e.wp.paths())
		}
		if _, err := os.Stat(flag); err == nil {
			t.Fatalf("%s wrote the restart flag without confirmation", c.tool)
		}
		if r := e.call(t, c.tool, c.good); r.IsError {
			t.Errorf("%s with the typed confirmation failed: %s", c.tool, r.Content[0].Text)
		}
		if _, err := os.Stat(flag); c.tool == "wirepod_restart" && err != nil {
			t.Error("confirmed restart did not write the flag file")
		}
		if c.path != "" && !contains(e.wp.paths(), c.path) {
			t.Errorf("%s did not call %s: %v", c.tool, c.path, e.wp.paths())
		}
		e.wp.mu.Lock()
		e.wp.log = nil
		e.wp.mu.Unlock()
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestConfirmGatedDeletes(t *testing.T) {
	e := newEnv(t, true)
	for tool, a := range map[string]map[string]any{"delete_photo": {"id": 1}, "delete_face": {"face_id": 1}, "wirepod_remove_intent": {"number": 1}} {
		if r := e.call(t, tool, a); !r.IsError || !strings.Contains(r.Content[0].Text, "refused") {
			t.Errorf("%s must refuse without confirm=true: %+v", tool, r)
		}
	}
}

func TestSeveralRobotsNeedSerial(t *testing.T) {
	e := newEnv(t, true)
	info := `{"global_guid":"G","robots":[{"esn":"00e00001","ip_address":"1.1.1.1","guid":"a"},{"esn":"00e00002","ip_address":"1.1.1.2","guid":"b"}]}`
	os.WriteFile(filepath.Join(e.data, "chipper", "jdocs", "botSdkInfo.json"), []byte(info), 0o644)
	r := e.call(t, "get_battery", nil)
	if !r.IsError || !strings.Contains(r.Content[0].Text, "00e00001, 00e00002") {
		t.Fatalf("%+v", r)
	}
}

func TestKnowledgeGraphKeyIsNotLeaked(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "wirepod_set_knowledge_graph", map[string]any{"config": map[string]any{"model": "gpt-x", "key": "sk-SECRET-VALUE"}})
	if r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	if strings.Contains(r.Content[0].Text, "SECRET") {
		t.Fatal("key echoed in tool output")
	}
}

func TestWavResampleAndChunking(t *testing.T) {
	var b bytes.Buffer
	samples := make([]int16, 16000)
	h := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	h(uint32(36 + len(samples)*2))
	b.WriteString("WAVEfmt ")
	h(uint32(16))
	h(uint16(1))
	h(uint16(1))
	h(uint32(16000))
	h(uint32(32000))
	h(uint16(2))
	h(uint16(16))
	b.WriteString("data")
	h(uint32(len(samples) * 2))
	h(samples)
	pcm, rate, err := parseWAV(b.Bytes())
	if err != nil || rate != 16000 || len(pcm) != 16000 {
		t.Fatalf("%v %d %d", err, rate, len(pcm))
	}
	if n := len(resample(pcm, rate, 8000)); n != 8000 {
		t.Fatalf("resampled length %d", n)
	}
	if _, _, err := parseWAV([]byte("not a wav at all, definitely not riff data............")); err == nil {
		t.Fatal("garbage must be rejected")
	}
	if got := chunkText("a b c", 500); len(got) != 1 {
		t.Fatal(got)
	}
}

func TestDefaultRobotSerialIsSentToWirePod(t *testing.T) {
	e := newEnv(t, true)
	if r := e.call(t, "get_settings", nil); r.IsError {
		t.Fatalf("get_settings with no serial must resolve the only robot: %s", r.Content[0].Text)
	}
}

func TestSetSettingsValidatesEverythingBeforeWriting(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "set_settings", map[string]any{"master_volume": 2, "button_wakeword": "bogus"})
	if !r.IsError {
		t.Fatal("invalid button_wakeword must be rejected")
	}
	if p := e.wp.paths(); len(p) != 0 || len(e.robot.updates) != 0 {
		t.Fatalf("nothing may be written when any field is invalid, wire-pod saw %v robot %v", p, e.robot.updates)
	}
}

func TestMuteRemembersVolumePerRobot(t *testing.T) {
	e := newEnv(t, true)
	info := `{"global_guid":"G","robots":[{"esn":"00e00000","ip_address":"1.1.1.1","guid":"a"},{"esn":"00e00001","ip_address":"1.1.1.2","guid":"b"}]}`
	os.WriteFile(filepath.Join(e.data, "chipper", "jdocs", "botSdkInfo.json"), []byte(info), 0o644)
	set := func(v string, serial string) {
		e.wp.mu.Lock()
		e.wp.settings["master_volume"] = json.Number(v)
		e.wp.mu.Unlock()
		if r := e.call(t, "mute", map[string]any{"serial": serial}); r.IsError {
			t.Fatal(r.Content[0].Text)
		}
	}
	set("2", "00e00000")
	set("5", "00e00001")
	if r := e.call(t, "unmute", map[string]any{"serial": "00e00000"}); r.IsError || !strings.Contains(r.Content[0].Text, `"master_volume": 2`) {
		t.Fatalf("robot A must get back its own volume: %+v", r)
	}
}

func TestKnowledgeGraphSendsOnlyRequestedFields(t *testing.T) {
	e := newEnv(t, true)
	if r := e.call(t, "wirepod_set_knowledge_graph", map[string]any{"config": map[string]any{"model": "gpt-x"}}); r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	var body string
	for _, l := range e.wp.paths() {
		if strings.HasPrefix(l, "body:") {
			body = l
		}
	}
	if body != `body:{"model":"gpt-x"}` {
		t.Fatalf("a model-only update must not carry the stale masked key: %q", body)
	}
}

func TestListRobotsReportsActivation(t *testing.T) {
	e := newEnv(t, true)
	if r := e.call(t, "list_robots", nil); !strings.Contains(r.Content[0].Text, `"activated": true`) {
		t.Fatalf("%s", r.Content[0].Text)
	}
}

func TestStaleWirePodConnectionIsDroppedAndRetried(t *testing.T) {
	e := newEnv(t, true)
	e.wp.stale = true
	r := e.call(t, "get_settings", nil)
	if r.IsError || !strings.Contains(r.Content[0].Text, "master_volume") {
		t.Fatalf("a stale wire-pod connection must be disconnected and retried once: %+v", r)
	}
	if p := e.wp.paths(); len(p) != 3 || p[1] != "/api-sdk/disconnect" {
		t.Fatalf("expected get, disconnect, get; got %v", p)
	}
}

func TestOtherRPCErrorsAreNotReplayed(t *testing.T) {
	e := newEnv(t, true)
	e.wp.deadline = true
	r := e.call(t, "trigger_intent", map[string]any{"intent": "intent_system_sleep"})
	if !r.IsError {
		t.Fatal("expected an error")
	}
	n := 0
	for _, p := range e.wp.paths() {
		if p == "/api-sdk/cloud_intent" {
			n++
		}
	}
	if n != 1 || contains(e.wp.paths(), "/api-sdk/disconnect") {
		t.Fatalf("a deadline error must not disconnect or replay: %v", e.wp.paths())
	}
}

func TestConcurrentRecoveryDisconnectsOnce(t *testing.T) {
	e := newEnv(t, true)
	e.wp.stale = true
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r := e.call(t, "get_settings", nil); r.IsError {
				t.Errorf("%s", r.Content[0].Text)
			}
		}()
	}
	wg.Wait()
	n := 0
	for _, p := range e.wp.paths() {
		if p == "/api-sdk/disconnect" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("expected exactly one disconnect for one stale connection, got %d", n)
	}
}

func TestSetSettingsSendsOneUpdateWithAllFields(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "set_settings", map[string]any{"master_volume": 3, "time_zone": "UTC", "clock_24_hour": true, "button_wakeword": "alexa", "eye_color": "purple"})
	if r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	if len(e.robot.updates) != 1 {
		t.Fatalf("%v", e.robot.updates)
	}
	var got map[string]any
	json.Unmarshal([]byte(e.robot.updates[0]), &got)
	if got["master_volume"] != 3.0 || got["time_zone"] != "UTC" || got["clock_24_hour"] != true || got["button_wakeword"] != 1.0 || got["eye_color"] != 5.0 {
		t.Fatalf("%v", got)
	}
}

func TestRobotRejectionInA200BodyIsAnError(t *testing.T) {
	for _, body := range []string{`{"status":{"code":"ERROR_UPDATE_IN_PROGRESS"}}`, `{"code":"ERROR_UPDATE_IN_PROGRESS"}`, `{"code":1}`} {
		e := newEnv(t, true)
		e.robot.updBody = body
		r := e.call(t, "set_volume", map[string]any{"level": 1})
		if !r.IsError || !strings.Contains(r.Content[0].Text, "refused") {
			t.Errorf("%s must be reported as a refusal, got %+v", body, r)
		}
		if contains(e.wp.paths(), "/api-sdk/get_sdk_settings") {
			t.Errorf("no resync after a refused write")
		}
	}
	e := newEnv(t, true)
	e.robot.updBody = `{"status":{"code":"OK"},"code":"SETTINGS_ACCEPTED"}`
	if r := e.call(t, "set_volume", map[string]any{"level": 1}); r.IsError {
		t.Fatalf("an accepted update must succeed: %s", r.Content[0].Text)
	}
}

func TestReleaseAcknowledgmentEndsTheWaitWithoutTheTimeout(t *testing.T) {
	e := newEnv(t, true)
	e.robot.holdOpen = true
	start := time.Now()
	if r := e.call(t, "say_text", map[string]any{"text": "hi"}); r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Fatalf("release was acknowledged but the call took %v", d)
	}
}

func TestGetSTTReportsKeyPresenceAndLastErrorButNeverTheKey(t *testing.T) {
	e := newEnv(t, false)
	const secret = "sk-test-secret-value-1234"
	t.Setenv("OPENAI_KEY", secret)
	os.MkdirAll(e.app.StateDir, 0o755)
	os.WriteFile(filepath.Join(e.app.StateDir, "stt-status.json"), []byte(`{"last_error":"openai non-200: status=401","errors":1,"ok":0}`), 0o600)
	r := e.call(t, "wirepod_get_stt", map[string]any{})
	if r.IsError {
		t.Fatalf("unexpected error: %s", r.Content[0].Text)
	}
	out := r.Content[0].Text
	for _, want := range []string{`"provider": "whisper"`, `"language": "pt-BR"`, `"openai_key_configured": true`, "status=401"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	if strings.Contains(out, secret) {
		t.Fatal("the key leaked into wirepod_get_stt")
	}
	t.Setenv("OPENAI_KEY", "")
	if out := e.call(t, "wirepod_get_stt", map[string]any{}).Content[0].Text; !strings.Contains(out, `"openai_key_configured": false`) {
		t.Errorf("empty key must report false: %s", out)
	}
}

func TestGetSTTReportsTTSModeVoiceAndLastEngineButNeverTheKey(t *testing.T) {
	e := newEnv(t, false)
	const secret = "sk-test-secret-value-1234"
	t.Setenv("OPENAI_KEY", secret)
	t.Setenv("AW_TTS_SERVICE", "auto")
	t.Setenv("AW_TTS_VOICE", "")
	os.MkdirAll(e.app.StateDir, 0o755)
	os.WriteFile(filepath.Join(e.app.StateDir, "tts-status.json"), []byte(`{"last_engine":"vector","last_error":"openai tts: status=401","fallbacks":1}`), 0o600)
	out := e.call(t, "wirepod_get_stt", map[string]any{}).Content[0].Text
	for _, want := range []string{`"tts"`, `"service": "auto"`, `"voice": "onyx"`, `"openai_key_configured": true`, "openai tts: status=401"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	if strings.Contains(out, secret) {
		t.Fatal("the key leaked into wirepod_get_stt")
	}
	t.Setenv("AW_TTS_SERVICE", "")
	os.Remove(filepath.Join(e.app.StateDir, "tts-status.json"))
	if out := e.call(t, "wirepod_get_stt", map[string]any{}).Content[0].Text; !strings.Contains(out, "unset (wire-pod default)") {
		t.Errorf("unset service must be reported as such: %s", out)
	}
}
