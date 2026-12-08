package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

func (f *fakeRobot) DriveOffCharger(context.Context, *vectorpb.DriveOffChargerRequest) (*vectorpb.DriveOffChargerResponse, error) {
	f.rec("undock")
	return &vectorpb.DriveOffChargerResponse{Result: vectorpb.BehaviorResults_BEHAVIOR_COMPLETE_STATE}, nil
}

func (f *fakeRobot) count(s string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == s {
			n++
		}
	}
	return n
}

func countImages(r struct {
	Content []Content `json:"content"`
	IsError bool      `json:"isError"`
}) (n int) {
	for _, c := range r.Content {
		if c.Type == "image" {
			n++
		}
	}
	return
}

func offDock(volts float64) *vectorpb.BatteryStateResponse {
	return &vectorpb.BatteryStateResponse{BatteryLevel: vectorpb.BatteryLevel_BATTERY_LEVEL_NOMINAL, BatteryVolts: float32(volts)}
}

func TestCameraBurstDefaultsAndCap(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "camera_burst", map[string]any{"interval_ms": 0})
	if r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	if n := countImages(r); n != 5 {
		t.Fatalf("default is 5 frames, got %d", n)
	}
	var o map[string]any
	json.Unmarshal([]byte(r.Content[0].Text), &o)
	if o["captured"] != float64(5) || len(o["frames"].([]any)) != 5 {
		t.Fatalf("meta: %v", o)
	}
	for _, f := range o["frames"].([]any) {
		p := f.(map[string]any)["saved"].(string)
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("frame not saved: %v", err)
		}
	}
	files, _ := filepath.Glob(filepath.Join(e.images, "vector-burst-*.jpg"))
	if len(files) != 5 {
		t.Fatalf("5 distinct files expected, got %d", len(files))
	}
	last := r.Content[len(r.Content)-1]
	if last.Type != "text" {
		t.Fatalf("battery block must trail the images: %+v", last)
	}
	batteryOf(t, last.Text)
	if r := e.call(t, "camera_burst", map[string]any{"frames": 11}); !r.IsError {
		t.Fatal("frames above the cap must be rejected")
	}
	if r := e.call(t, "camera_burst", map[string]any{"frames": 10, "interval_ms": 0}); r.IsError || countImages(r) != 10 {
		t.Fatalf("10 frames allowed: %+v", r)
	}
}

func TestCameraBurstIsNotBatteryGuarded(t *testing.T) {
	e := newEnv(t, true)
	e.setBattery(lowOffDock(), false)
	if r := e.call(t, "camera_burst", map[string]any{"frames": 2, "interval_ms": 0}); r.IsError || countImages(r) != 2 {
		t.Fatalf("a burst does not move the robot: %+v", r)
	}
}

func TestStepAndLookMovesThenLooks(t *testing.T) {
	e := newEnv(t, true)
	e.setBattery(offDock(3.9), false)
	e.robot.mu.Lock()
	e.robot.status = uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_MOVING) // off the charger, not picked up
	e.robot.mu.Unlock()
	r := e.call(t, "step_and_look", map[string]any{"distance_mm": 100, "turn_degrees": 30, "settle_ms": 0})
	if r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	if countImages(r) != 1 {
		t.Fatalf("one photo expected: %+v", r.Content)
	}
	var o map[string]any
	json.Unmarshal([]byte(r.Content[0].Text), &o)
	if o["ok"] != true || len(o["steps"].([]any)) != 3 {
		t.Fatalf("steps: %v", o)
	}
	if e.robot.count("turn") != 1 || e.robot.count("straight") != 1 || e.robot.count("head") != 1 {
		t.Fatalf("calls: %v", e.robot.calls)
	}
	batteryOf(t, r.Content[len(r.Content)-1].Text)
}

func TestStepAndLookRefusedWhenBatteryLow(t *testing.T) {
	e := newEnv(t, true)
	e.setBattery(offDock(3.5), false)
	r := e.call(t, "step_and_look", map[string]any{"distance_mm": 50})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "battery is low") {
		t.Fatalf("expected the low-battery refusal: %+v", r)
	}
	if e.robot.count("straight") != 0 || e.robot.count("head") != 0 {
		t.Fatalf("no motion expected: %v", e.robot.calls)
	}
	// exactly the 3.6 V default boundary is low (isLow is inclusive)
	e.setBattery(offDock(3.6), false)
	if r := e.call(t, "step_and_look", map[string]any{"turn_degrees": 10}); !r.IsError {
		t.Fatal("3.6 V and not charging must refuse")
	}
	// a pure look is not motion
	e.setBattery(lowOffDock(), false)
	if r := e.call(t, "step_and_look", map[string]any{"settle_ms": 0}); r.IsError || countImages(r) != 1 {
		t.Fatalf("a look with no motion must work on a low battery: %+v", r)
	}
	// but leave_charger is motion
	if r := e.call(t, "step_and_look", map[string]any{"leave_charger": true}); !r.IsError {
		t.Fatal("leaving the charger is motion")
	}
}

func TestStepAndLookLeaveChargerResendsHead(t *testing.T) {
	e := newEnv(t, true) // fake default status: on charger
	r := e.call(t, "step_and_look", map[string]any{"leave_charger": true, "head_angle_deg": 15, "settle_ms": 0})
	if r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	e.robot.mu.Lock()
	calls := append([]string{}, e.robot.calls...)
	e.robot.mu.Unlock()
	iu, ih := -1, -1
	for i, c := range calls {
		if c == "undock" {
			iu = i
		}
		if c == "head" {
			ih = i
		}
	}
	if iu < 0 || ih < iu {
		t.Fatalf("head angle must be re-sent after leaving the charger: %v", calls)
	}
}

func TestStepAndLookRefusedWhenPickedUp(t *testing.T) {
	e := newEnv(t, true)
	e.setBattery(offDock(3.9), false)
	e.robot.mu.Lock()
	e.robot.status = uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_PICKED_UP)
	e.robot.mu.Unlock()
	r := e.call(t, "step_and_look", map[string]any{"distance_mm": 50})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "picked up") || e.robot.count("straight") != 0 {
		t.Fatalf("%+v %v", r, e.robot.calls)
	}
	if r := e.call(t, "step_and_look", map[string]any{"distance_mm": 5000}); !r.IsError {
		t.Fatal("distance above the cap must be rejected")
	}
}

func TestGoToChargerRefusesWhenChargerNotInView(t *testing.T) {
	e := newEnv(t, true)
	e.setBattery(offDock(3.9), false)
	e.robot.mu.Lock()
	e.robot.status = uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_MOVING)
	e.robot.mu.Unlock()
	r := e.call(t, "go_to_charger", nil)
	if !r.IsError || !strings.Contains(r.Content[0].Text, "not in Vector's view") || e.robot.count("dock") != 0 {
		t.Fatalf("%+v %v", r, e.robot.calls)
	}
	r = e.call(t, "go_to_charger", map[string]any{"force": true})
	if e.robot.count("dock") != 1 {
		t.Fatalf("force skips the visibility check: %+v", r)
	}
}

func TestGoToChargerDocksAndConfirmsPlatform(t *testing.T) {
	e := newEnv(t, true)
	e.robot.mu.Lock()
	e.robot.status = uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_MOVING)
	e.robot.chargerSeen = true
	e.robot.mu.Unlock()
	e.setBattery(offDock(3.9), false)
	// after the dock the robot reports it is on the platform
	e.robot.onDock = func() {
		e.robot.mu.Lock()
		e.robot.battery = &vectorpb.BatteryStateResponse{BatteryVolts: 4.0, IsOnChargerPlatform: true, IsCharging: true}
		e.robot.mu.Unlock()
	}
	r := e.call(t, "go_to_charger", nil)
	if r.IsError {
		t.Fatal(r.Content[0].Text)
	}
	var o map[string]any
	json.Unmarshal([]byte(r.Content[0].Text), &o)
	if o["ok"] != true || o["on_charger_platform"] != true {
		t.Fatalf("%v", o)
	}
}

func TestGoToChargerReportsUnconfirmedDock(t *testing.T) {
	e := newEnv(t, true)
	e.robot.mu.Lock()
	e.robot.status = uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_MOVING)
	e.robot.chargerSeen = true
	e.robot.dockResult = vectorpb.BehaviorResults_BEHAVIOR_WONT_ACTIVATE_STATE
	e.robot.mu.Unlock()
	e.setBattery(offDock(3.9), false)
	r := e.call(t, "go_to_charger", nil)
	if !r.IsError || !strings.Contains(r.Content[0].Text, `"ok": false`) {
		t.Fatalf("a dock that does not end on the platform is a failure: %+v", r)
	}
}

func TestGoToChargerAlreadyOnChargerAndSafety(t *testing.T) {
	e := newEnv(t, true) // on charger by default
	r := e.call(t, "go_to_charger", nil)
	if r.IsError || !strings.Contains(r.Content[0].Text, "already_on_charger") || e.robot.count("dock") != 0 {
		t.Fatalf("%+v", r)
	}
	e.robot.mu.Lock()
	e.robot.status = uint32(vectorpb.RobotStatus_ROBOT_STATUS_CLIFF_DETECTED)
	e.robot.mu.Unlock()
	if r := e.call(t, "go_to_charger", map[string]any{"force": true}); !r.IsError || e.robot.count("dock") != 0 {
		t.Fatalf("cliff must refuse: %+v", r)
	}
}

func TestGoToChargerDeadlineIsReportedAndMotorsStopped(t *testing.T) {
	e := newEnv(t, true)
	e.robot.mu.Lock()
	e.robot.status = uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_MOVING)
	e.robot.dockDelay = time.Minute
	e.robot.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	r := e.app.call(ctx, e.app.tools["go_to_charger"], Args{"force": true})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "did not finish") {
		t.Fatalf("expected the clear deadline failure: %+v", r)
	}
	if time.Since(t0) > 10*time.Second {
		t.Fatal("did not give up")
	}
}

func TestGoToChargerRefusesWhenStateUnreadable(t *testing.T) {
	e := newEnv(t, true)
	e.robot.mu.Lock()
	e.robot.failState = 100
	e.robot.chargerSeen = true
	e.robot.mu.Unlock()
	for _, force := range []bool{false, true} {
		r := e.call(t, "go_to_charger", map[string]any{"force": force})
		if !r.IsError || !strings.Contains(r.Content[0].Text, "cannot read the robot state") || e.robot.count("dock") != 0 {
			t.Fatalf("force=%v: %+v %v", force, r, e.robot.calls)
		}
	}
}

func TestGoToChargerRejectsBadTimeoutBeforeMoving(t *testing.T) {
	e := newEnv(t, true)
	e.robot.mu.Lock()
	e.robot.status = uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_MOVING)
	e.robot.mu.Unlock()
	for _, v := range []any{5.0, 5000.0, "soon"} {
		r := e.call(t, "go_to_charger", map[string]any{"force": true, "timeout_s": v})
		if !r.IsError || e.robot.count("dock") != 0 {
			t.Fatalf("timeout_s=%v must be rejected without docking: %+v %v", v, r, e.robot.calls)
		}
	}
}

func TestStepAndLookStopsMotionAfterFailedStep(t *testing.T) {
	e := newEnv(t, true)
	e.setBattery(offDock(3.9), false)
	e.robot.mu.Lock()
	e.robot.status = uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_MOVING)
	e.robot.failTurn = true
	e.robot.mu.Unlock()
	e.call(t, "step_and_look", map[string]any{"turn_degrees": 90, "distance_mm": 100, "settle_ms": 0})
	if e.robot.count("turn") != 1 || e.robot.count("straight") != 0 {
		t.Fatalf("no drive may follow a failed turn: %v", e.robot.calls)
	}
}

func TestDockFailureKeepsOffDockClock(t *testing.T) {
	bc := newBatteryCache()
	old := time.Now().Add(-25 * time.Minute)
	bc.last["x"] = &batteryEntry{at: time.Now(), ok: true, volts: 3.9, offSince: old}
	bc.invalidate("x")
	if !bc.last["x"].offSince.Equal(old) || time.Since(bc.last["x"].at) < time.Hour {
		t.Fatalf("invalidate must keep offSince and force a re-read: %+v", bc.last["x"])
	}
	n, _ := bc.store("x", &vectorpb.BatteryStateResponse{BatteryVolts: 3.9}, nil)
	if !n.offSince.Equal(old) {
		t.Fatalf("a still-off-platform re-read keeps the clock: %+v", n)
	}
}

func TestToolTimeouts(t *testing.T) {
	a := NewApp()
	if d := toolTimeout(a.tools["go_to_charger"], Args{}); d < 180*time.Second {
		t.Fatalf("dock needs at least 180 s: %v", d)
	}
	if d := toolTimeout(a.tools["do_behavior"], Args{"name": "go_to_charger"}); d < 180*time.Second {
		t.Fatalf("do_behavior go_to_charger needs the dock deadline: %v", d)
	}
	if d := toolTimeout(a.tools["take_photo"], Args{}); d != 90*time.Second {
		t.Fatalf("others keep 90 s: %v", d)
	}
}
