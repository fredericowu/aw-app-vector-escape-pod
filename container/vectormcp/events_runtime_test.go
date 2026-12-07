package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

// fakeAP is a minimal Agents Platform wake-grant API.
type fakeAP struct {
	mu       sync.Mutex
	events   []map[string]any
	grants   int
	eventErr int // answer events with this HTTP status (0 = 200)
	status   string
	srv      *httptest.Server
}

func newFakeAP(t *testing.T) *fakeAP {
	f := &fakeAP{status: "fired"}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer test-key" {
			http.Error(w, `{"detail":"bad key"}`, 401)
			return
		}
		b, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/session-wake-grants"):
			f.grants++
			json.NewEncoder(w).Encode(map[string]any{"grant_id": "g" + string(rune('0'+f.grants))})
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/events"):
			if f.eventErr != 0 {
				http.Error(w, `{"detail":"nope"}`, f.eventErr)
				return
			}
			var m map[string]any
			json.Unmarshal(b, &m)
			m["grant"] = strings.Split(r.URL.Path, "/")[2]
			f.events = append(f.events, m)
			json.NewEncoder(w).Encode(map[string]any{"status": "pending"})
		case r.Method == "GET":
			json.NewEncoder(w).Encode(map[string]any{"status": f.status})
		case r.Method == "DELETE":
			w.WriteHeader(204)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAP) got() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.events...)
}

func (f *fakeAP) setErr(c int) { f.mu.Lock(); f.eventErr = c; f.mu.Unlock() }

func wait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// fast makes the runtime run 100x faster than the wall clock so 2-minute rules take ~1 s.
func fast(rt *eventsRT) {
	base := time.Now()
	rt.now = func() time.Time { return base.Add(time.Since(base) * 100) }
	rt.tick, rt.loop, rt.silent = 15*time.Millisecond, 20*time.Millisecond, 3*time.Second
}

func (e *env_) apEnv(t *testing.T, ap *fakeAP) {
	t.Setenv("AW_KG_ENDPOINT", ap.srv.URL)
	t.Setenv("AW_EVENTS_API_KEY", "test-key")
	e.app.StateDir = t.TempDir()
	e.app.events = newEventsRT(e.app)
	fast(e.app.events)
}

func (e *env_) subscribe(t *testing.T, args map[string]any) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "subscribe_events", "arguments": args}})
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(string(body)))
	req.Header.Set("x-aw-caller-run-id", "run-abc")
	rec := httptest.NewRecorder()
	e.app.ServeHTTP(rec, req)
	return rec.Body.String()
}

func (e *env_) setStatus(bits uint32) { e.robot.mu.Lock(); e.robot.status = bits; e.robot.mu.Unlock() }

const (
	onCharger = uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_ON_CHARGER)
	pickedUp  = uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_PICKED_UP)
	animating = uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_ANIMATING)
)

func TestSubscribeNeedsACallerAndKnownEvents(t *testing.T) {
	e := newEnv(t, true)
	ap := newFakeAP(t)
	e.apEnv(t, ap)
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "subscribe_events", "arguments": map[string]any{"events": []any{"picked_up"}}}})
	rec := httptest.NewRecorder()
	e.app.ServeHTTP(rec, httptest.NewRequest("POST", "/mcp", strings.NewReader(string(body))))
	if !strings.Contains(rec.Body.String(), "cannot identify the calling session") {
		t.Fatalf("no caller must be refused: %s", rec.Body.String())
	}
	if out := e.subscribe(t, map[string]any{"events": []any{"nope"}}); !strings.Contains(out, "unknown event") {
		t.Fatalf("%s", out)
	}
	if out := e.subscribe(t, map[string]any{"events": []any{"battery_below"}}); !strings.Contains(out, "needs volts") {
		t.Fatalf("%s", out)
	}
	if ap.grants != 0 {
		t.Fatal("a refused subscription must not mint a grant")
	}
}

func TestPickedUpEventIsDeliveredOnceWithStableID(t *testing.T) {
	e := newEnv(t, true)
	ap := newFakeAP(t)
	e.apEnv(t, ap)
	e.robot.stream = true
	e.setStatus(onCharger)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.app.events.start(ctx)
	if out := e.subscribe(t, map[string]any{"events": []any{"picked_up"}, "label": "watch"}); !strings.Contains(out, "subscription_id") {
		t.Fatal(out)
	}
	time.Sleep(300 * time.Millisecond)
	e.setStatus(pickedUp)
	wait(t, "event delivery", func() bool { return len(ap.got()) == 1 })
	ev := ap.got()[0]
	p := ev["payload"].(map[string]any)
	if p["event"] != "picked_up" || p["robot_serial"] != "00e00000" || ev["grant"] != "g1" || !strings.HasSuffix(ev["event_id"].(string), "-1") {
		t.Fatalf("%v", ev)
	}
	time.Sleep(500 * time.Millisecond)
	if len(ap.got()) != 1 {
		t.Fatalf("one edge must give one event, got %v", ap.got())
	}
}

func TestPendingOutboxSurvivesRestartAndKeepsItsID(t *testing.T) {
	e := newEnv(t, true)
	ap := newFakeAP(t)
	e.apEnv(t, ap)
	st := e.app.events.st
	st.addSub(&Subscription{ID: "s1", Serial: "00e00000", GrantID: "g9", Events: []string{evPickedUp}, Enabled: true, CooldownS: 60})
	ap.setErr(503)
	rt := e.app.events
	st.mu.Lock()
	st.d.Outbox = append(st.d.Outbox, &OutEntry{EventID: "s1-7", SubID: "s1", GrantID: "g9", Serial: "00e00000", Type: evPickedUp,
		Payload: map[string]any{"event": evPickedUp}, CreatedAt: rt.now(), NextAt: rt.now(), Status: outPending})
	st.saveLocked()
	st.mu.Unlock()
	rt.deliverDue(context.Background())
	if o := rt.st.outbox(); o[0].Status != outPending || o[0].Attempts != 1 {
		t.Fatalf("a 503 must stay pending: %+v", o[0])
	}
	// "restart": a new runtime on the same state dir, API healthy again
	ap.setErr(0)
	rt2 := newEventsRT(e.app)
	fast(rt2)
	rt2.st.mu.Lock()
	rt2.st.d.Outbox[0].NextAt = rt2.now()
	rt2.st.mu.Unlock()
	rt2.deliverDue(context.Background())
	got := ap.got()
	if len(got) != 1 || got[0]["event_id"] != "s1-7" {
		t.Fatalf("the same id must be resent after restart: %v", got)
	}
}

func TestRevokedGrantRejectsSubscriptionAndIsReported(t *testing.T) {
	e := newEnv(t, true)
	ap := newFakeAP(t)
	e.apEnv(t, ap)
	rt := e.app.events
	rt.st.addSub(&Subscription{ID: "s1", Serial: "00e00000", GrantID: "g9", Events: []string{evPickedUp}, Enabled: true, CooldownS: 60})
	rt.st.mu.Lock()
	rt.st.d.Outbox = append(rt.st.d.Outbox, &OutEntry{EventID: "s1-1", SubID: "s1", GrantID: "g9", Type: evPickedUp, CreatedAt: rt.now(), NextAt: rt.now(), Status: outPending})
	rt.st.mu.Unlock()
	ap.setErr(410)
	rt.deliverDue(context.Background())
	if s := rt.st.sub("s1"); s.Rejected == "" {
		t.Fatal("a 410 must mark the subscription rejected")
	}
	if got := rt.st.outbox()[0].Status; got != outRejected {
		t.Fatalf("status %s", got)
	}
	sum, _ := json.Marshal(rt.summary())
	if !strings.Contains(string(sum), "rejected") {
		t.Fatalf("the summary must show it: %s", sum)
	}
	if len(rt.st.activeSerials()) != 0 {
		t.Fatal("a rejected subscription must not keep a robot connection open")
	}
}

func TestStaleLowBatteryEventExpiresInsteadOfDelivering(t *testing.T) {
	e := newEnv(t, true)
	ap := newFakeAP(t)
	e.apEnv(t, ap)
	rt := e.app.events
	rt.st.addSub(&Subscription{ID: "s1", Serial: "00e00000", GrantID: "g1", Events: []string{evLowBattery}, Enabled: true})
	rt.st.mu.Lock()
	rt.st.d.Outbox = append(rt.st.d.Outbox, &OutEntry{EventID: "s1-1", SubID: "s1", GrantID: "g1", Type: evLowBattery,
		CreatedAt: rt.now().Add(-time.Hour), NextAt: rt.now(), Status: outPending})
	rt.st.mu.Unlock()
	rt.deliverDue(context.Background())
	if len(ap.got()) != 0 || rt.st.outbox()[0].Status != outExpired {
		t.Fatalf("%v %+v", ap.got(), rt.st.outbox()[0])
	}
}

func TestNoMonitorWithoutSubscriptionsAndSilenceWatchdogReconnects(t *testing.T) {
	e := newEnv(t, true)
	ap := newFakeAP(t)
	e.apEnv(t, ap)
	e.robot.stream = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.app.events.start(ctx)
	time.Sleep(200 * time.Millisecond)
	if e.robot.stateCalls != 0 {
		t.Fatalf("no subscription must mean no robot connection, saw %d", e.robot.stateCalls)
	}
	e.app.events.silent = 400 * time.Millisecond
	e.subscribe(t, map[string]any{"events": []any{"picked_up"}})
	wait(t, "first stream", func() bool { e.robot.mu.Lock(); defer e.robot.mu.Unlock(); return e.robot.stateCalls >= 1 })
	e.robot.mu.Lock()
	e.robot.mute = true
	e.robot.mu.Unlock()
	wait(t, "reconnect after silence", func() bool { e.robot.mu.Lock(); defer e.robot.mu.Unlock(); return e.robot.stateCalls >= 2 })
}

// ---- D1: local low-battery fallback ----

func lowBatt() *vectorpb.BatteryStateResponse {
	return &vectorpb.BatteryStateResponse{BatteryLevel: vectorpb.BatteryLevel_BATTERY_LEVEL_LOW, BatteryVolts: 3.4}
}

func (e *env_) fallbackSetup(t *testing.T, status uint32, wake string) context.CancelFunc {
	ap := newFakeAP(t)
	ap.status = wake // what Agents Platform reports for the low_battery wake: error = nobody was woken
	e.apEnv(t, ap)
	e.robot.stream = true
	e.setStatus(status)
	e.setBattery(lowBatt(), false)
	e.app.events.st.addSub(&Subscription{ID: "s1", Serial: "00e00000", GrantID: "g1", Events: []string{evLowBattery}, Enabled: true, CooldownS: 60})
	ctx, cancel := context.WithCancel(context.Background())
	e.app.events.start(ctx)
	return cancel
}

func TestFallbackSpeaksThenDocksWhenNobodyWasWoken(t *testing.T) {
	e := newEnv(t, true)
	defer e.fallbackSetup(t, animating, "error")()
	wait(t, "robot to dock", func() bool { return e.robot.has("dock") })
	e.robot.mu.Lock()
	said := append([]string(nil), e.robot.said...)
	e.robot.mu.Unlock()
	if len(said) == 0 || !strings.Contains(said[0], "charger") {
		t.Fatalf("the prompt must be spoken before docking: %v", said)
	}
	wait(t, "docking result recorded", func() bool {
		return strings.HasPrefix(e.app.events.st.fallback("00e00000").LastResult, "auto go_to_charger")
	})
	if !e.robot.has("stop") {
		t.Fatal("docking must stop motors afterwards")
	}
}

func TestFallbackNeverDrivesWhenPickedUpOrAgentWasWoken(t *testing.T) {
	e := newEnv(t, true)
	defer e.fallbackSetup(t, pickedUp, "error")()
	wait(t, "prompt spoken", func() bool { e.robot.mu.Lock(); defer e.robot.mu.Unlock(); return len(e.robot.said) > 0 })
	wait(t, "skip recorded", func() bool { return strings.Contains(e.app.events.st.fallback("00e00000").LastResult, "skipped") })
	if e.robot.has("dock") {
		t.Fatal("must not dock a picked-up robot")
	}

	e2 := newEnv(t, true)
	cancel := e2.fallbackSetup(t, animating, "fired")
	defer cancel()
	// an agent was woken by a low_battery event for this episode
	e2.app.events.st.mu.Lock()
	e2.app.events.st.d.Outbox = append(e2.app.events.st.d.Outbox, &OutEntry{EventID: "s1-1", SubID: "s1", Serial: "00e00000", Type: evLowBattery,
		CreatedAt: e2.app.events.now(), Status: outSent, ApStatus: "fired"})
	e2.app.events.st.mu.Unlock()
	wait(t, "prompt spoken", func() bool { e2.robot.mu.Lock(); defer e2.robot.mu.Unlock(); return len(e2.robot.said) > 0 })
	time.Sleep(600 * time.Millisecond)
	if e2.robot.has("dock") {
		t.Fatal("must not auto-dock when an agent already handles it")
	}
}

func TestFallbackRespectsRetryCap(t *testing.T) {
	e := newEnv(t, true)
	defer e.fallbackSetup(t, animating, "error")()
	wait(t, "three tries", func() bool { return e.app.events.st.fallback("00e00000").DockTries >= dockMax })
	time.Sleep(4 * time.Second) // longer than one cooldown (5 min = 3 s at 100x): a 4th try would show
	if n := e.app.events.st.fallback("00e00000").DockTries; n != dockMax {
		t.Fatalf("retry cap broken: %d", n)
	}
}

func TestSelfCheckReportsRejectedDeliveriesAndFallbackResult(t *testing.T) {
	e := newEnv(t, true)
	ap := newFakeAP(t)
	e.apEnv(t, ap)
	if cs := e.app.eventChecks(); len(cs) != 0 {
		t.Fatalf("no subscriptions, no checks: %v", cs)
	}
	rt := e.app.events
	rt.st.addSub(&Subscription{ID: "s1", Serial: "00e00000", GrantID: "g1", Events: []string{evLowBattery}, Enabled: true, Rejected: "grant refused (HTTP 410)"})
	rt.st.setFallback("00e00000", Fallback{LastResult: "auto go_to_charger: on the charger platform", DockTries: 1})
	cs := e.app.eventChecks()
	var sub, del bool
	for _, c := range cs {
		sub = sub || (c.ID == "event_subscription" && c.Level == "fail")
		del = del || c.ID == "event_delivery"
	}
	if !sub || !del {
		t.Fatalf("%+v", cs)
	}
	rt.st.setFallback("00e00000", Fallback{LastResult: "auto go_to_charger: on the charger platform"})
	rt.st.addSub(&Subscription{ID: "s2", Serial: "00e00000", GrantID: "g2", Events: []string{evLowBattery}, Enabled: true})
	found := false
	for _, c := range e.app.eventChecks() {
		found = found || (c.ID == "low_battery_fallback" && strings.Contains(c.Detail, "charger platform"))
	}
	if !found {
		t.Fatal("the fallback result must appear in the self-check")
	}
}

func TestFallbackRechecksStateAfterThePromptBeforeDocking(t *testing.T) {
	e := newEnv(t, true)
	e.robot.mu.Lock()
	e.robot.onSay = func() { e.robot.mu.Lock(); e.robot.status = pickedUp; e.robot.mu.Unlock() } // lifted while he speaks
	e.robot.mu.Unlock()
	defer e.fallbackSetup(t, animating, "error")()
	wait(t, "skip recorded", func() bool { return strings.Contains(e.app.events.st.fallback("00e00000").LastResult, "skipped") })
	if e.robot.has("dock") {
		t.Fatal("must not dock a robot picked up during the prompt")
	}
}

func TestFallbackNeverActsOnAStaleSampleAfterFailedPolls(t *testing.T) {
	e := newEnv(t, true)
	defer e.fallbackSetup(t, animating, "error")()
	wait(t, "first battery read", func() bool { e.robot.mu.Lock(); defer e.robot.mu.Unlock(); return e.robot.batteryCalls >= 1 })
	e.robot.mu.Lock()
	e.robot.batteryErr = true
	e.robot.mu.Unlock()
	time.Sleep(2500 * time.Millisecond) // > 2 min of fallback time at 100x
	e.robot.mu.Lock()
	said := len(e.robot.said)
	e.robot.mu.Unlock()
	if e.robot.has("dock") || said > 0 {
		t.Fatalf("a cached low reading must not drive the fallback (dock=%v said=%d)", e.robot.has("dock"), said)
	}
}

func TestUnsavedOutboxEntriesAreNotDelivered(t *testing.T) {
	dir := t.TempDir()
	st := openEventStore(dir)
	st.path = dir + "/missing/\x00bad" // unwritable: every save fails
	st.d.Subs = []*Subscription{{ID: "s1", Serial: "r", GrantID: "g", Events: []string{evPickedUp}, Enabled: true, CooldownS: 60}}
	now := time.Now()
	st.step("r", Sample{HaveState: true}, now)
	st.step("r", Sample{HaveState: true}, now.Add(2*time.Second)) // baseline: not picked up
	st.step("r", Sample{HaveState: true, PickedUp: true}, now.Add(3*time.Second))
	if _, _, err := st.step("r", Sample{HaveState: true, PickedUp: true}, now.Add(5*time.Second)); err == nil {
		t.Fatal("test needs the save to fail")
	}
	if len(st.d.Outbox) == 0 {
		t.Fatal("test needs a produced entry")
	}
	if d := st.due(now.Add(time.Hour)); len(d) != 0 {
		t.Fatalf("unsaved entries must not be deliverable: %v", d)
	}
	st.path = dir + "/events.json"
	st.mu.Lock()
	err := st.saveLocked()
	st.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if d := st.due(now.Add(time.Hour)); len(d) == 0 {
		t.Fatal("entries must become deliverable once a save succeeds")
	}
}

func TestSelfCheckReportsFailedAndOverdueWakes(t *testing.T) {
	e := newEnv(t, true)
	e.apEnv(t, newFakeAP(t))
	rt := e.app.events
	rt.st.d.Subs = []*Subscription{{ID: "s1", Serial: "00e00000", Enabled: true}}
	rt.st.d.Outbox = []*OutEntry{{EventID: "s1-1", SubID: "s1", Status: outSent, ApStatus: "error", SentAt: rt.now()}}
	level := func() string {
		for _, c := range e.app.eventChecks() {
			if c.ID == "event_delivery" {
				return c.Level
			}
		}
		return ""
	}
	if level() == "ok" {
		t.Fatal("a wake that AP-MT reports as failed must not read healthy")
	}
	rt.st.d.Outbox = []*OutEntry{{EventID: "s1-2", SubID: "s1", Status: outSent, ApStatus: "pending", SentAt: rt.now().Add(-time.Hour)}}
	if level() == "ok" {
		t.Fatal("a wake still unresolved after the lifetime must not read healthy")
	}
}
