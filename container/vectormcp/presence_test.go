package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"math/big"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// presenceHarness drives the presence monitor with a fake robot (a switch) and a fake clock. It never dials a
// robot: probe and scan are replaced.
type presenceHarness struct {
	t     *testing.T
	e     *env_
	p     *presenceRT
	up    bool
	cand  string
	scans int
	clk   time.Time
}

func newPresenceHarness(t *testing.T) *presenceHarness {
	e := newEnv(t, true)
	h := &presenceHarness{t: t, e: e, p: e.app.presence, up: true, clk: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
	h.p.now = func() time.Time { return h.clk }
	h.p.probe = func(context.Context, string, string) bool { return h.up }
	h.p.verify = func(context.Context, string) bool { return true }
	h.p.scan = func(context.Context, string, string, ...string) string { h.scans++; return h.cand }
	e.app.events.now = h.p.now
	e.app.events.st.d.Subs = []*Subscription{{ID: "s1", Serial: "00e00000", GrantID: "g1", Enabled: true, CooldownS: 60,
		Events: []string{evRobotOffline, evRobotOnline}}}
	return h
}

// step advances the clock one probe interval and probes once.
func (h *presenceHarness) step() { h.clk = h.clk.Add(30 * time.Second); h.p.tick(context.Background()) }

func (h *presenceHarness) stepFor(d time.Duration) {
	for end := h.clk.Add(d); h.clk.Before(end); {
		h.step()
	}
}

func (h *presenceHarness) events(typ string) []*OutEntry {
	var out []*OutEntry
	for _, e := range h.e.app.events.st.outbox() {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func (h *presenceHarness) states() string {
	var s []string
	for _, tr := range h.p.st.transitions("", 500) {
		s = append(s, tr.State)
	}
	return strings.Join(s, ",")
}

func TestPresenceLogsDownAndUpTransitionsAndPersistsThem(t *testing.T) {
	h := newPresenceHarness(t)
	h.step()
	h.up = false
	h.stepFor(2 * time.Minute)
	h.up = true
	h.stepFor(time.Minute)
	if got := h.states(); got != "up,down,up" {
		t.Fatalf("transitions %q", got)
	}
	tr := h.p.st.transitions("", 10)
	if tr[2].OfflineS < 90 || tr[2].OfflineS > 180 {
		t.Fatalf("offline duration %d", tr[2].OfflineS)
	}
	re := openPresenceStore(h.e.app.StateDir)
	if got := len(re.transitions("", 10)); got != 3 {
		t.Fatalf("reloaded %d transitions", got)
	}
	if !strings.HasSuffix(re.path, "/presence.json") {
		t.Fatal(re.path)
	}
}

func TestPresenceOneMissedProbeIsNotATransition(t *testing.T) {
	h := newPresenceHarness(t)
	h.step()
	h.up = false
	h.step()
	h.up = true
	h.step()
	if got := h.states(); got != "up" {
		t.Fatalf("a single failed probe made transitions %q", got)
	}
}

func TestPresenceAlertsOnceAfterThresholdNotBefore(t *testing.T) {
	h := newPresenceHarness(t)
	h.step()
	h.up = false
	h.stepFor(4 * time.Minute)
	if n := len(h.events(evRobotOffline)); n != 0 {
		t.Fatalf("alerted before the threshold: %d", n)
	}
	h.stepFor(2 * time.Minute)
	got := h.events(evRobotOffline)
	if len(got) != 1 {
		t.Fatalf("want one robot_offline, got %d", len(got))
	}
	p := got[0].Payload
	if p["robot_serial"] != "00e00000" || p["event"] != evRobotOffline || p["down_since"] == nil || p["instructions"] == nil || p["robot_ip"] == nil {
		t.Fatalf("payload %v", p)
	}
	// no spam: 50 more minutes down, still one
	h.stepFor(50 * time.Minute)
	if n := len(h.events(evRobotOffline)); n != 1 {
		t.Fatalf("alert repeated inside the re-alert window: %d", n)
	}
	// past 60 minutes since the alert: exactly one more
	h.stepFor(15 * time.Minute)
	if n := len(h.events(evRobotOffline)); n != 2 {
		t.Fatalf("want a re-alert after an hour, got %d", n)
	}
	h.stepFor(20 * time.Minute)
	if n := len(h.events(evRobotOffline)); n != 2 {
		t.Fatalf("re-alert spammed: %d", n)
	}
}

func TestPresenceRecoveryRaisesOnlineOnlyAfterAnOfflineAlert(t *testing.T) {
	h := newPresenceHarness(t)
	h.step()
	// short outage, no alert -> no online event
	h.up = false
	h.stepFor(2 * time.Minute)
	h.up = true
	h.stepFor(time.Minute)
	if len(h.events(evRobotOffline))+len(h.events(evRobotOnline)) != 0 {
		t.Fatalf("short outage raised events: %v", h.e.app.events.st.outbox())
	}
	// long outage -> offline then online
	h.up = false
	h.stepFor(10 * time.Minute)
	h.up = true
	h.stepFor(time.Minute)
	if len(h.events(evRobotOffline)) != 1 || len(h.events(evRobotOnline)) != 1 {
		t.Fatalf("offline=%d online=%d", len(h.events(evRobotOffline)), len(h.events(evRobotOnline)))
	}
	on := h.events(evRobotOnline)[0].Payload
	if s, _ := on["offline_seconds"].(int); s < 600 {
		t.Fatalf("online payload %v", on)
	}
	h.stepFor(10 * time.Minute)
	if len(h.events(evRobotOnline)) != 1 {
		t.Fatal("online repeated")
	}
}

func TestPresenceFlappingDoesNotSpamAlerts(t *testing.T) {
	h := newPresenceHarness(t)
	h.step()
	for i := 0; i < 6; i++ { // 6 outages of 6 minutes, 1 minute apart, all inside one hour
		h.up = false
		h.stepFor(6 * time.Minute)
		h.up = true
		h.stepFor(time.Minute)
	}
	if n := len(h.events(evRobotOffline)); n != 1 {
		t.Fatalf("flapping robot raised %d offline alerts, want 1", n)
	}
	if n := len(h.events(evRobotOnline)); n != 1 {
		t.Fatalf("flapping robot raised %d online events, want 1", n)
	}
}

func TestPresenceOnlyDeliversToSubscriptionsThatAskedForIt(t *testing.T) {
	h := newPresenceHarness(t)
	h.e.app.events.st.d.Subs = append(h.e.app.events.st.d.Subs,
		&Subscription{ID: "s2", Serial: "00e00000", GrantID: "g2", Enabled: true, Events: []string{evPickedUp}},
		&Subscription{ID: "s3", Serial: "00e00000", GrantID: "g3", Enabled: false, Events: []string{evRobotOffline}})
	h.step()
	h.up = false
	h.stepFor(7 * time.Minute)
	got := h.events(evRobotOffline)
	if len(got) != 1 || got[0].SubID != "s1" {
		t.Fatalf("%+v", got)
	}
}

func TestPresenceMonitorRunsWithoutSubscriptionsAndLogsOnly(t *testing.T) {
	h := newPresenceHarness(t)
	h.e.app.events.st.d.Subs = nil
	h.step()
	h.up = false
	h.stepFor(7 * time.Minute)
	if h.states() != "up,down" || len(h.e.app.events.st.outbox()) != 0 {
		t.Fatalf("%q %v", h.states(), h.e.app.events.st.outbox())
	}
}

func TestPresenceAlertCarriesCandidateAndBatteryAtLastSighting(t *testing.T) {
	h := newPresenceHarness(t)
	h.cand = "10.9.9.77"
	h.e.app.battery.store("00e00000", lowBatt(), nil)
	h.step()
	h.up = false
	h.stepFor(7 * time.Minute)
	p := h.events(evRobotOffline)[0].Payload
	if p["candidate_ip"] != "10.9.9.77" || p["battery_at_last_sighting"] == nil || p["last_seen"] == nil {
		t.Fatalf("payload %v", p)
	}
	if h.scans != 1 {
		t.Fatalf("scanned %d times, want once per alert", h.scans)
	}
	// the config is never rewritten: the effective IP is still the configured one
	if r, _ := h.e.app.pick(""); r.IP != "127.0.0.1" {
		t.Fatalf("robot ip changed to %s", r.IP)
	}
}

func TestPresenceCandidateEqualToConfiguredIPIsDropped(t *testing.T) {
	h := newPresenceHarness(t)
	h.cand = "127.0.0.1"
	h.step()
	h.up = false
	h.stepFor(7 * time.Minute)
	if _, ok := h.events(evRobotOffline)[0].Payload["candidate_ip"]; ok {
		t.Fatal("candidate must differ from the configured address")
	}
}

func TestPresenceRobotStateStreamCountsAsUpWithoutProbing(t *testing.T) {
	h := newPresenceHarness(t)
	probes := 0
	h.p.probe = func(context.Context, string, string) bool { probes++; return false }
	h.p.noteSeen("00e00000", h.clk.Add(30*time.Second))
	h.step()
	if probes != 0 {
		t.Fatal("a fresh robot_state frame must make the probe unnecessary")
	}
	if cur, _ := h.p.st.robot("00e00000"); !cur.Up {
		t.Fatal("robot should be up")
	}
	h.stepFor(5 * time.Minute) // frames stopped: probes run and fail
	if probes == 0 {
		t.Fatal("stale stream must fall back to the probe")
	}
	if cur, _ := h.p.st.robot("00e00000"); cur.Up {
		t.Fatal("robot should be down once the stream is stale and the probe fails")
	}
}

func TestPresenceKeepsOnlyTheLast200Transitions(t *testing.T) {
	st := openPresenceStore(t.TempDir())
	now := time.Now()
	for i := 0; i < 450; i++ {
		st.observe("r", "1.2.3.4", i%2 == 0, nil, now.Add(time.Duration(i)*time.Minute))
		st.observe("r", "1.2.3.4", i%2 == 0, nil, now.Add(time.Duration(i)*time.Minute+time.Second)) // second miss confirms down
	}
	b := openPresenceStore(filepath.Dir(st.path))
	if n := len(b.d.Transitions); n != presenceKeep {
		t.Fatalf("kept %d transitions", n)
	}
}

func TestVectorPresenceToolReportsStateDurationBatteryAndHistory(t *testing.T) {
	h := newPresenceHarness(t)
	h.e.app.battery.store("00e00000", lowBatt(), nil)
	h.step()
	h.up = false
	h.stepFor(3 * time.Minute)
	res := h.e.app.call(context.Background(), h.e.app.tools["vector_presence"], Args{"limit": float64(5)})
	if res.IsError {
		t.Fatal(res.Content[0].Text)
	}
	var out struct {
		Robots []struct {
			State      string `json:"state"`
			OfflineS   int    `json:"offline_s"`
			LastSeen   string `json:"last_seen"`
			Battery    any    `json:"battery_at_last_sighting"`
			AlertAfter int    `json:"-"`
		} `json:"robots"`
		Transitions []Transition `json:"transitions"`
		After       int          `json:"offline_alert_after_min"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Robots) != 1 || out.Robots[0].State != "down" || out.Robots[0].OfflineS < 90 || out.Robots[0].LastSeen == "" || out.Robots[0].Battery == nil {
		t.Fatalf("%s", res.Content[0].Text)
	}
	if len(out.Transitions) != 2 || out.Transitions[1].State != "down" || out.Transitions[1].Battery == nil || out.After != 5 {
		t.Fatalf("%s", res.Content[0].Text)
	}
	if bad := h.e.app.call(context.Background(), h.e.app.tools["vector_presence"], Args{"limit": float64(9999)}); !bad.IsError {
		t.Fatal("limit above the cap must be refused")
	}
}

func TestOfflineThresholdIsConfigurable(t *testing.T) {
	h := newPresenceHarness(t)
	t.Setenv("VECTORMCP_OFFLINE_ALERT_MIN", "1")
	h.step()
	h.up = false
	h.stepFor(2 * time.Minute)
	if n := len(h.events(evRobotOffline)); n != 1 {
		t.Fatalf("want an alert after 1 minute, got %d", n)
	}
}

func TestSubscribeEventsAcceptsPresenceEvents(t *testing.T) {
	e := newEnv(t, true)
	e.apEnv(t, newFakeAP(t))
	body := e.subscribe(t, map[string]any{"events": []any{evRobotOffline, evRobotOnline}})
	if strings.Contains(body, "isError") || !strings.Contains(body, "subscription_id") {
		t.Fatalf("presence events must be subscribable: %s", body)
	}
	if subs := e.app.events.st.subs(); len(subs) != 1 || !hasEvent(subs[0].Events, evRobotOffline) {
		t.Fatalf("%+v", subs)
	}
}

func TestSelfCheckWarnsWhileTheRobotIsDown(t *testing.T) {
	h := newPresenceHarness(t)
	h.step()
	if cs := h.e.app.presenceChecks(); len(cs) != 1 || cs[0].Level != "ok" {
		t.Fatalf("%+v", cs)
	}
	h.up = false
	h.stepFor(3 * time.Minute)
	if cs := h.e.app.presenceChecks(); len(cs) != 1 || cs[0].Level != "warn" {
		t.Fatalf("%+v", cs)
	}
}

func TestTCPProbeIsAPlainConnect(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(lis.Addr().String())
	if !tcpProbe(context.Background(), "127.0.0.1", port) {
		t.Fatal("listening port must read as up")
	}
	lis.Close()
	if tcpProbe(context.Background(), "127.0.0.1", port) {
		t.Fatal("closed port must read as down")
	}
}

func certFor(t *testing.T, cn string) tls.Certificate {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
}

func serveTLS(t *testing.T, host, port, cn string) {
	lis, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		t.Skipf("cannot bind %s: %v", host, err)
	}
	t.Cleanup(func() { lis.Close() })
	tl := tls.NewListener(lis, &tls.Config{Certificates: []tls.Certificate{certFor(t, cn)}})
	go func() {
		for {
			c, err := tl.Accept()
			if err != nil {
				return
			}
			go func() { c.(*tls.Conn).Handshake(); c.Close() }()
		}
	}()
}

func TestScanFindsTheHostWhoseCertNamesTheSerialAndOnlyThat(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(lis.Addr().String())
	lis.Close()
	serveTLS(t, "127.0.0.9", port, "Vector-00E00000")
	serveTLS(t, "127.0.0.10", port, "Vector-DEADBEEF")
	if got := scanForRobot(context.Background(), "127.0.0.1", port, "00e00000"); got != "127.0.0.9" {
		t.Fatalf("candidate %q", got)
	}
	serveTLS(t, "127.0.0.11", port, "Vector-A1B2")
	if got := scanForRobot(context.Background(), "127.0.0.1", port, "12345678", "Vector-A1B2"); got != "127.0.0.11" {
		t.Fatalf("the paired robot name must match even when the serial is not in the cert, got %q", got)
	}
	serveTLS(t, "127.0.0.12", port, "Vector-A1B2-backup")
	if got := scanForRobot(context.Background(), "127.0.0.1", port, "12345678", "Vector-A1B2"); got != "127.0.0.11" {
		t.Fatalf("a longer name is not the paired name, got %q", got)
	}
	if got := scanForRobot(context.Background(), "127.0.0.1", port, "00e00000", "Vector-A1B2"); got != "" {
		t.Fatalf("two different hosts match: report none, got %q", got)
	}
	if got := scanForRobot(context.Background(), "127.0.0.1", port, "12345678", ""); got != "" {
		t.Fatalf("an empty name must not match everything, got %q", got)
	}
	if got := scanForRobot(context.Background(), "127.0.0.1", port, "12345678"); got != "" {
		t.Fatalf("no host names that serial, got %q", got)
	}
	if got := scanForRobot(context.Background(), "8.8.8.8", port, "00e00000"); got != "" {
		t.Fatalf("a public address must never be scanned, got %q", got)
	}
	if got := scanForRobot(context.Background(), "robot.local", port, "00e00000"); got != "" {
		t.Fatalf("a hostname is not scanned, got %q", got)
	}
}

func TestPresenceOpenPortThatIsNotTheRobotDoesNotCountAsUp(t *testing.T) {
	h := newPresenceHarness(t)
	h.step()
	h.p.verify = func(context.Context, string) bool { return false } // port open (the pod itself), robot silent
	h.stepFor(7 * time.Minute)
	if h.states() != "up,down" || len(h.events(evRobotOffline)) != 1 {
		t.Fatalf("%q offline=%d", h.states(), len(h.events(evRobotOffline)))
	}
}

func TestRobotAnswersTellsTheRobotFromAnotherListener(t *testing.T) {
	e := newEnv(t, true)
	if !e.app.robotAnswers(context.Background(), "00e00000") {
		t.Fatal("the fake robot must answer")
	}
	// a plain TLS listener on the port (the pod's own 443) answers TCP but is not the robot
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(lis.Addr().String())
	lis.Close()
	serveTLS(t, "127.0.0.1", port, "pod")
	e.app.RobotPort = port
	if !tcpProbe(context.Background(), "127.0.0.1", port) {
		t.Fatal("test needs the port open")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if e.app.robotAnswers(ctx, "00e00000") {
		t.Fatal("a listener that is not the robot must not read as up")
	}
}

func TestPresenceOutageWithNobodySubscribedDoesNotConsumeTheAlertWindow(t *testing.T) {
	h := newPresenceHarness(t)
	subs := h.e.app.events.st.d.Subs
	h.e.app.events.st.d.Subs = nil
	h.step()
	h.up = false
	h.stepFor(8 * time.Minute) // past the threshold with no subscriber
	if cur, _ := h.p.st.robot("00e00000"); cur.EpisodeAlerted || !cur.OfflineAlertedAt.IsZero() {
		t.Fatal("nothing was queued, so the alert window must stay open")
	}
	h.e.app.events.st.d.Subs = subs // a session subscribes mid-outage
	h.step()
	if n := len(h.events(evRobotOffline)); n != 1 {
		t.Fatalf("the late subscriber must be told on the next probe, got %d", n)
	}
}

func TestPresenceFailedSaveQueuesNothingAndRetriesWithoutDuplicates(t *testing.T) {
	h := newPresenceHarness(t)
	st := h.e.app.events.st
	good := st.path
	h.step()
	h.up = false
	st.path = filepath.Dir(good) + "/missing/\x00bad" // every outbox save fails
	h.stepFor(8 * time.Minute)
	if cur, _ := h.p.st.robot("00e00000"); !cur.OfflineAlertedAt.IsZero() || len(st.d.Outbox) != 0 || st.d.Subs[0].Counter != 0 {
		t.Fatalf("failed save must leave no trace: %+v outbox=%d counter=%d", cur, len(st.d.Outbox), st.d.Subs[0].Counter)
	}
	st.path = good
	h.step()
	h.step()
	if n := len(h.events(evRobotOffline)); n != 1 {
		t.Fatalf("want exactly one alert after the save recovers, got %d", n)
	}
}

func TestPresenceOnlySubscriptionNeverStartsTheRobotStateMonitorOrFallback(t *testing.T) {
	e := newEnv(t, true)
	e.apEnv(t, newFakeAP(t))
	rt := e.app.events
	rt.st.d.Subs = []*Subscription{{ID: "s1", Serial: "00e00000", GrantID: "g1", Enabled: true, Events: []string{evRobotOffline, evRobotOnline}}}
	if got := rt.st.activeSerials(); len(got) != 0 {
		t.Fatalf("presence-only subscription must not need a monitor: %v", got)
	}
	if got := rt.st.activeFor("00e00000"); len(got) != 0 {
		t.Fatalf("%v", got)
	}
	rt.ensureMonitors(context.Background())
	if m := rt.monitoring(); len(m) != 0 {
		t.Fatalf("monitoring %v", m)
	}
	rt.st.d.Subs[0].Events = append(rt.st.d.Subs[0].Events, evPickedUp)
	if got := rt.st.activeSerials(); len(got) != 1 {
		t.Fatalf("a subscription with a stream event still needs the monitor: %v", got)
	}
	// and a presence-only subscription still receives presence events
	rt.st.d.Subs[0].Events = []string{evRobotOffline}
	if q, err := rt.st.emitPresence("00e00000", evRobotOffline, nil, time.Now()); err != nil || len(q) != 1 {
		t.Fatalf("%v %v", q, err)
	}
}
