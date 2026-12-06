package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

func (f *fakeRobot) ListAnimations(context.Context, *vectorpb.ListAnimationsRequest) (*vectorpb.ListAnimationsResponse, error) {
	return &vectorpb.ListAnimationsResponse{AnimationNames: []*vectorpb.Animation{{Name: "anim_hello"}, {Name: "anim_sneeze_01"}, {Name: "anim_trick_backflip_02"}, {Name: "anim_trick_backflip_01"}, {Name: "anim_eyepose_sad"}}}, nil
}
func (f *fakeRobot) PlayAnimation(_ context.Context, r *vectorpb.PlayAnimationRequest) (*vectorpb.PlayAnimationResponse, error) {
	f.rec("anim:" + r.Animation.Name)
	res := vectorpb.BehaviorResults_BEHAVIOR_COMPLETE_STATE
	if strings.Contains(r.Animation.Name, "sneeze") {
		res = vectorpb.BehaviorResults_BEHAVIOR_WONT_ACTIVATE_STATE
	}
	return &vectorpb.PlayAnimationResponse{Result: res}, nil
}
func (f *fakeRobot) PopAWheelie(context.Context, *vectorpb.PopAWheelieRequest) (*vectorpb.PopAWheelieResponse, error) {
	f.rec("wheelie")
	return &vectorpb.PopAWheelieResponse{Result: &vectorpb.ActionResult{}}, nil
}
func (f *fakeRobot) RollBlock(context.Context, *vectorpb.RollBlockRequest) (*vectorpb.RollBlockResponse, error) {
	f.rec("roll")
	return &vectorpb.RollBlockResponse{Result: vectorpb.BehaviorResults_BEHAVIOR_WONT_ACTIVATE_STATE}, nil
}

func TestListBehaviors(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "list_behaviors", map[string]any{"category": "game"})
	if r.IsError || !strings.Contains(r.Content[0].Text, "blackjack") || strings.Contains(r.Content[0].Text, "backflip") {
		t.Fatalf("category filter: %+v", r)
	}
	r = e.call(t, "list_behaviors", map[string]any{"filter": "wheelie", "check": true})
	if r.IsError || !strings.Contains(r.Content[0].Text, "on_charger") {
		t.Fatalf("check must include readiness: %+v", r)
	}
}

func TestDoBehaviorNeedsConfirmAndResolvesAlias(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "do_behavior", map[string]any{"name": "Fist Bump"})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "confirm=true") {
		t.Fatalf("motion behavior without confirm must be refused: %+v", r)
	}
	if contains(e.wp.paths(), "/api-sdk/cloud_intent") {
		t.Fatal("nothing may be sent without confirm")
	}
	r = e.call(t, "do_behavior", map[string]any{"name": "fist bump", "confirm": true})
	if r.IsError || !contains(e.wp.paths(), "/api-sdk/cloud_intent") || !strings.Contains(r.Content[0].Text, "delivery_confirmed") {
		t.Fatalf("confirmed intent must go to wire-pod and say delivery is unconfirmed: %+v %v", r, e.wp.paths())
	}
	r = e.call(t, "do_behavior", map[string]any{"name": "blackjack"})
	if r.IsError {
		t.Fatalf("safe game needs no confirm: %+v", r)
	}
	if r = e.call(t, "do_behavior", map[string]any{"name": "cartwheel"}); !r.IsError || !strings.Contains(r.Content[0].Text, "list_behaviors") {
		t.Fatalf("unknown name: %+v", r)
	}
}

func TestDoBehaviorAnimationAndActions(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "do_behavior", map[string]any{"name": "backflip", "confirm": true})
	if r.IsError || !e.robot.has("anim:anim_trick_backflip_01") || !e.robot.has("stop") {
		t.Fatalf("backflip must play the first matching animation and zero motors: %+v %v", r, e.robot.calls)
	}
	r = e.call(t, "do_behavior", map[string]any{"name": "wheelie", "confirm": true})
	if r.IsError || !e.robot.has("wheelie") {
		t.Fatalf("wheelie: %+v", r)
	}
	r = e.call(t, "do_behavior", map[string]any{"name": "roll_cube", "confirm": true})
	if r.IsError || !strings.Contains(r.Content[0].Text, "WONT_ACTIVATE") || !strings.Contains(r.Content[0].Text, `"ok":false`) && !strings.Contains(r.Content[0].Text, `"ok": false`) {
		t.Fatalf("a failed action must not report ok: %+v", r)
	}
}

func TestDoBehaviorMissingAnimationAndSafetyGate(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "do_behavior", map[string]any{"name": "pounce", "confirm": true})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "no animation matching") {
		t.Fatalf("missing animation must say so: %+v", r)
	}
	r = e.call(t, "do_behavior", map[string]any{"name": "sneeze"})
	if r.IsError || strings.Contains(r.Content[0].Text, `"ok":true`) || strings.Contains(r.Content[0].Text, `"ok": true`) || !strings.Contains(r.Content[0].Text, "WONT_ACTIVATE") {
		t.Fatalf("an animation the robot would not activate must not report ok: %+v", r)
	}
	e.robot.status = uint32(vectorpb.RobotStatus_ROBOT_STATUS_CLIFF_DETECTED)
	r = e.call(t, "do_behavior", map[string]any{"name": "wheelie", "confirm": true})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "cliff") || e.robot.has("wheelie") {
		t.Fatalf("cliff must block a driving behavior before any RPC: %+v", r)
	}
	e.robot.status = uint32(vectorpb.RobotStatus_ROBOT_STATUS_IS_PICKED_UP)
	r = e.call(t, "do_behavior", map[string]any{"name": "backflip", "confirm": true})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "picked up") || e.robot.has("anim:anim_trick_backflip_01") {
		t.Fatalf("picked-up must block a trick: %+v", r)
	}
	e.robot.status = uint32(vectorpb.RobotStatus_ROBOT_STATUS_CLIFF_DETECTED)
	r = e.call(t, "do_behavior", map[string]any{"name": "fist_bump", "confirm": true})
	if r.IsError {
		t.Fatalf("cliff only blocks driving behaviors: %+v", r)
	}
}

func TestResolveAnimPrefersFragmentOrder(t *testing.T) {
	got, ok := resolveAnim([]string{"x_flip_1", "x_backflip_9"}, []string{"backflip", "flip"})
	if !ok || got != "x_backflip_9" {
		t.Fatalf("got %q %v", got, ok)
	}
	if _, ok := resolveAnim([]string{"a"}, []string{"zzz"}); ok {
		t.Fatal("no match must be false")
	}
}

func TestStopBehaviorRejectedStatusIsAnError(t *testing.T) {
	e := newEnv(t, true)
	e.robot.stopForbidden = true
	r := e.call(t, "stop_behavior", nil)
	if !r.IsError {
		t.Fatalf("a FORBIDDEN stop must not report stopped: %+v", r)
	}
}

func TestStopBehaviorReleasesControl(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "stop_behavior", nil)
	if r.IsError || !e.robot.has("stop") || !e.robot.released {
		t.Fatalf("%+v %v", r, e.robot.calls)
	}
}

func TestEmotionBehaviors(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "list_behaviors", map[string]any{"category": "emotion"})
	if r.IsError || !strings.Contains(r.Content[0].Text, `"sad"`) || strings.Contains(r.Content[0].Text, "backflip") {
		t.Fatalf("emotion category: %+v", r)
	}
	r = e.call(t, "do_behavior", map[string]any{"name": "sad"})
	if r.IsError || !strings.Contains(r.Content[0].Text, "anim_eyepose_sad") {
		t.Fatalf("emotions are safe (no confirm) and play the first matching animation: %+v", r)
	}
	r = e.call(t, "do_behavior", map[string]any{"name": "angry"})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "no animation matching") {
		t.Fatalf("a robot without the animation must say so: %+v", r)
	}
}

func TestHappyPrefersAHappyAnimationOverAnUnhappyOne(t *testing.T) {
	names := []string{"anim_eyepose_unhappy", "anim_greeting_happy_01"}
	b, _ := findBehavior("happy")
	got, ok := resolveAnim(names, b.Anim)
	if !ok || got != "anim_greeting_happy_01" {
		t.Fatalf("happy picked %q (ok=%v), want anim_greeting_happy_01", got, ok)
	}
}

func TestGetLocationGeocodesTheConfiguredCity(t *testing.T) {
	var q string
	gs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q = r.URL.Query().Get("name")
		io.WriteString(w, `{"results":[{"name":"Berlin","country":"United States","country_code":"US","latitude":44.4,"longitude":-71.2,"timezone":"America/New_York"},{"name":"Berlin","country":"Germany","country_code":"DE","latitude":52.52,"longitude":13.41,"timezone":"Europe/Berlin"}]}`)
	}))
	defer gs.Close()
	t.Setenv("VECTORMCP_GEOCODE_URL", gs.URL)
	e := newEnv(t, true)
	e.wp.settings["default_location"] = "Berlin, Germany"
	r := e.call(t, "get_location", nil)
	if r.IsError || q != "Berlin" || !strings.Contains(r.Content[0].Text, "52.52") || !strings.Contains(r.Content[0].Text, "Europe/Berlin") {
		t.Fatalf("q=%q %+v", q, r)
	}
}
