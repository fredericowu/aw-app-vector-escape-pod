package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

func (e *env_) setBattery(b *vectorpb.BatteryStateResponse, fail bool) {
	e.robot.mu.Lock()
	e.robot.battery, e.robot.batteryErr = b, fail
	e.robot.mu.Unlock()
	e.app.battery = newBatteryCache() // drop the cached reading
}

func lowOffDock() *vectorpb.BatteryStateResponse {
	return &vectorpb.BatteryStateResponse{BatteryLevel: vectorpb.BatteryLevel_BATTERY_LEVEL_LOW, BatteryVolts: 3.5}
}

func batteryOf(t *testing.T, text string) map[string]any {
	t.Helper()
	var o map[string]any
	if err := json.Unmarshal([]byte(text), &o); err != nil {
		t.Fatalf("not JSON: %v: %s", err, text)
	}
	b, _ := o["battery"].(map[string]any)
	if b == nil {
		t.Fatalf("no battery block: %s", text)
	}
	return b
}

func TestBatteryBlockOnRobotResults(t *testing.T) {
	e := newEnv(t, true)
	e.setBattery(&vectorpb.BatteryStateResponse{BatteryLevel: vectorpb.BatteryLevel_BATTERY_LEVEL_NOMINAL, BatteryVolts: 3.97, IsOnChargerPlatform: true, IsCharging: true}, false)
	r := e.call(t, "say_text", map[string]any{"text": "hi"})
	if r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	if len(r.Content) != 1 {
		t.Fatalf("JSON result must stay one block: %+v", r.Content)
	}
	var o map[string]any
	json.Unmarshal([]byte(r.Content[0].Text), &o)
	if o["ok"] != true {
		t.Fatalf("original fields lost: %v", o)
	}
	b := batteryOf(t, r.Content[0].Text)
	if b["level"] != "nominal" || b["volts"] != 3.97 || b["charging"] != true || b["on_charger_platform"] != true {
		t.Fatalf("block: %v", b)
	}
	if _, w := b["warning"]; w {
		t.Fatalf("unexpected warning: %v", b)
	}
}

func TestBatteryBlockAppendedToNonJSONResult(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "take_photo", nil)
	if r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	last := r.Content[len(r.Content)-1]
	if last.Type != "text" {
		t.Fatalf("last block %+v", last)
	}
	batteryOf(t, last.Text)
	hasImage := false
	for _, c := range r.Content[:len(r.Content)-1] {
		hasImage = hasImage || c.Type == "image"
	}
	if !hasImage {
		t.Fatalf("image block must be preserved: %+v", r.Content)
	}
}

func TestBatteryNotOnPodOrExemptTools(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "pod_health", nil)
	if strings.Contains(r.Content[0].Text, `"battery"`) {
		t.Fatal("pod_health is not robot-facing")
	}
	e.robot.mu.Lock()
	e.robot.batteryCalls = 0
	e.robot.mu.Unlock()
	r = e.call(t, "get_battery", nil)
	if strings.Count(r.Content[0].Text, `"level"`) != 1 {
		t.Fatalf("get_battery must not be wrapped: %s", r.Content[0].Text)
	}
}

func TestBatteryReadNeverFailsTool(t *testing.T) {
	e := newEnv(t, true)
	e.setBattery(nil, true)
	r := e.call(t, "say_text", map[string]any{"text": "hi"})
	if r.IsError || strings.Contains(r.Content[0].Text, "battery") {
		t.Fatalf("tool must succeed without a block: %+v", r)
	}
	// motion must not be blocked by an unreadable battery either
	if r := e.call(t, "drive_wheels", map[string]any{"left_mmps": 50, "right_mmps": 50, "duration_s": 0.1}); r.IsError {
		t.Fatalf("fail-open expected: %s", r.Content[0].Text)
	}
}

func TestBatteryReadIsCached(t *testing.T) {
	e := newEnv(t, true)
	e.setBattery(nil, false)
	for i := 0; i < 4; i++ {
		e.call(t, "say_text", map[string]any{"text": "hi"})
	}
	e.robot.mu.Lock()
	n := e.robot.batteryCalls
	e.robot.mu.Unlock()
	if n != 1 {
		t.Fatalf("expected one battery read within the TTL, got %d", n)
	}
}

func TestLowBatteryRefusesMotionButNotDockStopStatusPhoto(t *testing.T) {
	e := newEnv(t, true)
	e.setBattery(lowOffDock(), false)
	motion := []struct {
		tool string
		args map[string]any
	}{
		{"drive_wheels", map[string]any{"left_mmps": 50, "right_mmps": 50, "duration_s": 0.1}},
		{"drive_straight", map[string]any{"distance_mm": 50}},
		{"turn_in_place", map[string]any{"degrees": 10}},
		{"leave_charger", nil},
		{"do_behavior", map[string]any{"name": "backflip", "confirm": true}},
		{"do_behavior", map[string]any{"name": "explore", "confirm": true}},
	}
	e.robot.mu.Lock()
	e.robot.calls = nil
	e.robot.mu.Unlock()
	for _, m := range motion {
		r := e.call(t, m.tool, m.args)
		txt := r.Content[0].Text
		if !r.IsError || !strings.Contains(txt, "go_to_charger") || !strings.Contains(txt, "low") {
			t.Errorf("%s must be refused on low battery: %+v", m.tool, r)
		}
		if b := batteryOf(t, r.Content[len(r.Content)-1].Text); b["warning"] == nil {
			t.Errorf("%s: refusal must carry the warning", m.tool)
		}
	}
	for _, c := range []string{"drive", "straight", "turn", "undock"} {
		if e.robot.has(c) {
			t.Errorf("robot received motion call %q despite the guard", c)
		}
	}
	for _, ok := range []struct {
		tool string
		args map[string]any
	}{{"go_to_charger", nil}, {"stop", nil}, {"get_status", nil}, {"take_photo", nil}, {"say_text", map[string]any{"text": "hi"}}, {"do_behavior", map[string]any{"name": "go_to_charger", "confirm": true}}, {"do_behavior", map[string]any{"name": "happy"}}} {
		if r := e.call(t, ok.tool, ok.args); r.IsError && strings.Contains(r.Content[0].Text, "battery is low") {
			t.Errorf("%s must stay allowed on low battery: %s", ok.tool, r.Content[0].Text)
		}
	}
	// the block on an allowed tool carries the warning too
	r := e.call(t, "say_text", map[string]any{"text": "hi"})
	if w, _ := batteryOf(t, r.Content[0].Text)["warning"].(string); !strings.Contains(w, "go_to_charger") {
		t.Fatalf("warning: %q", w)
	}
}

func TestStaleChargingReadingIsRefreshedBeforeMotion(t *testing.T) {
	e := newEnv(t, true)
	charging := lowOffDock()
	charging.IsCharging, charging.IsOnChargerPlatform = true, true
	e.setBattery(charging, false)
	e.call(t, "say_text", map[string]any{"text": "prime cache"}) // cache now says charging
	e.robot.mu.Lock()
	e.robot.battery = lowOffDock() // left the dock; cache is NOT reset
	e.robot.mu.Unlock()
	r := e.call(t, "drive_straight", map[string]any{"distance_mm": 50})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "battery is low") {
		t.Fatalf("stale charging exception must not allow motion: %+v", r)
	}
}

func TestStopBehaviorDoesNotReadBattery(t *testing.T) {
	e := newEnv(t, true)
	e.setBattery(nil, false)
	e.call(t, "stop_behavior", nil)
	e.robot.mu.Lock()
	n := e.robot.batteryCalls
	e.robot.mu.Unlock()
	if n != 0 {
		t.Fatalf("stop_behavior read the battery %d times", n)
	}
}

func TestVoltsCutoffComparedAtFloat32Precision(t *testing.T) {
	cfg := batteryConfig{guard: true, lowVolts: 3.7}
	if !(batteryEntry{level: "nominal", volts: float64(float32(3.7))}).isLow(cfg) {
		t.Fatal("3.7 V on the wire must count as at the 3.7 cutoff")
	}
}

func TestWarningTextFollowsGuardSetting(t *testing.T) {
	cfg := batteryConfig{guard: false, lowVolts: 3.6}
	w, _ := batteryEntry{level: "low", volts: 3.5}.block(cfg)["warning"].(string)
	if strings.Contains(w, "refused") || !strings.Contains(w, "go_to_charger") {
		t.Fatalf("guard off warning: %q", w)
	}
}

func TestLowBatteryWhileChargingAllowsMotion(t *testing.T) {
	e := newEnv(t, true)
	b := lowOffDock()
	b.IsCharging, b.IsOnChargerPlatform = true, true
	e.setBattery(b, false)
	if r := e.call(t, "drive_straight", map[string]any{"distance_mm": 50}); r.IsError {
		t.Fatalf("charging robot may move: %s", r.Content[0].Text)
	}
}

func TestLowVoltsThresholdConfigurable(t *testing.T) {
	e := newEnv(t, true)
	nominal := &vectorpb.BatteryStateResponse{BatteryLevel: vectorpb.BatteryLevel_BATTERY_LEVEL_NOMINAL, BatteryVolts: 3.55}
	e.setBattery(nominal, false)
	if r := e.call(t, "turn_in_place", map[string]any{"degrees": 5}); !r.IsError { // 3.55 V <= default 3.6
		t.Fatal("default volts threshold should refuse at 3.55 V")
	}
	t.Setenv("VECTORMCP_LOW_BATTERY_VOLTS", "3.4")
	e.setBattery(nominal, false)
	if r := e.call(t, "turn_in_place", map[string]any{"degrees": 5}); r.IsError {
		t.Fatalf("3.4 V threshold should allow 3.55 V: %s", r.Content[0].Text)
	}
	t.Setenv("VECTORMCP_LOW_BATTERY_GUARD", "off")
	e.setBattery(lowOffDock(), false)
	if r := e.call(t, "turn_in_place", map[string]any{"degrees": 5}); r.IsError {
		t.Fatalf("guard off must allow: %s", r.Content[0].Text)
	}
	if w := batteryOf(t, e.call(t, "say_text", map[string]any{"text": "x"}).Content[0].Text)["warning"]; w == nil {
		t.Fatal("warning still shown with the guard off")
	}
}

func TestOffDockTooLongWarns(t *testing.T) {
	e := newEnv(t, true)
	e.setBattery(&vectorpb.BatteryStateResponse{BatteryLevel: vectorpb.BatteryLevel_BATTERY_LEVEL_NOMINAL, BatteryVolts: 3.9}, false)
	r := e.call(t, "say_text", map[string]any{"text": "x"})
	if batteryOf(t, r.Content[0].Text)["warning"] != nil {
		t.Fatal("no warning right after leaving the dock")
	}
	e.app.battery.mu.Lock()
	for _, en := range e.app.battery.last {
		en.offSince = time.Now().Add(-30 * time.Minute)
		en.at = time.Time{} // force a re-read that keeps the off-dock clock
	}
	e.app.battery.mu.Unlock()
	r = e.call(t, "say_text", map[string]any{"text": "x"})
	if w, _ := batteryOf(t, r.Content[0].Text)["warning"].(string); !strings.Contains(w, "Off the charger") {
		t.Fatalf("expected off-dock warning, got %q", w)
	}
}
