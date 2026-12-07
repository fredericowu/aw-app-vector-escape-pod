package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (f *fakeRobot) ListAnimations(context.Context, *vectorpb.ListAnimationsRequest) (*vectorpb.ListAnimationsResponse, error) {
	f.mu.Lock()
	f.listCalls++
	fail := f.failList > 0
	if fail {
		f.failList--
	}
	f.mu.Unlock()
	if fail {
		if f.onList != nil {
			f.onList()
		}
		return nil, status.Error(codes.DeadlineExceeded, "ListAnimations request timed out")
	}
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
func (f *fakeRobot) PopAWheelie(_ context.Context, r *vectorpb.PopAWheelieRequest) (*vectorpb.PopAWheelieResponse, error) {
	f.rec("wheelie")
	res, err := f.actionFor("wheelie", r.IdTag)
	if err != nil {
		return nil, err
	}
	return &vectorpb.PopAWheelieResponse{Result: res}, nil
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

func TestBackflipRetriesSlowListAnimationsThenServesFromCache(t *testing.T) {
	e := newEnv(t, true)
	e.robot.failList = 2
	r := e.call(t, "do_behavior", map[string]any{"name": "backflip", "confirm": true})
	if r.IsError || !e.robot.has("anim:anim_trick_backflip_01") || e.robot.listCalls != 3 {
		t.Fatalf("must retry the slow ListAnimations then play: %+v calls=%d", r, e.robot.listCalls)
	}
	e.robot.failList = 99 // robot now never answers the list: the cache must carry it
	r = e.call(t, "do_behavior", map[string]any{"name": "backflip", "confirm": true})
	if r.IsError || e.robot.listCalls != 3 {
		t.Fatalf("second backflip must not call ListAnimations: %+v calls=%d", r, e.robot.listCalls)
	}
	if _, err := os.Stat(e.app.animCachePath("00e00000")); err != nil {
		t.Fatalf("cache must be persisted: %v", err)
	}
}

func TestAnimationCacheSurvivesRestart(t *testing.T) {
	e := newEnv(t, true)
	if r := e.call(t, "list_animations", map[string]any{"filter": "backflip"}); r.IsError {
		t.Fatalf("%+v", r)
	}
	e.robot.failList = 99
	app2 := NewApp() // a fresh process reads the persisted file
	if n := app2.cachedAnimations("00e00000"); len(n) != 5 {
		t.Fatalf("persisted list not reloaded: %v", n)
	}
}

func TestListAnimationsFailureIsExplained(t *testing.T) {
	e := newEnv(t, true)
	e.robot.failList = 99
	r := e.call(t, "do_behavior", map[string]any{"name": "backflip", "confirm": true})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "animation list") || e.robot.has("anim:anim_trick_backflip_01") {
		t.Fatalf("no list and no cache must fail clearly without playing: %+v", r)
	}
}

func TestDanceRetriesRobotState(t *testing.T) {
	e := newEnv(t, true)
	e.robot.failState = 2
	r := e.call(t, "do_behavior", map[string]any{"name": "dance", "confirm": true})
	if r.IsError || !contains(e.wp.paths(), "/api-sdk/cloud_intent") {
		t.Fatalf("dance must survive two empty robot_state reads: %+v", r)
	}
	e.robot.failState = 99
	e.wp.mu.Lock()
	e.wp.log = nil
	e.wp.mu.Unlock()
	r = e.call(t, "do_behavior", map[string]any{"name": "dance", "confirm": true})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "after 3 tries") || contains(e.wp.paths(), "/api-sdk/cloud_intent") {
		t.Fatalf("with no robot_state the gate stays closed and nothing is sent: %+v", r)
	}
}

func TestColdCacheTrickRechecksSafetyBeforePlaying(t *testing.T) {
	e := newEnv(t, true)
	e.robot.mu.Lock()
	e.robot.stateCalls = 0
	e.robot.mu.Unlock()
	if r := e.call(t, "do_behavior", map[string]any{"name": "backflip", "confirm": true}); r.IsError {
		t.Fatalf("%+v", r)
	}
	e.robot.mu.Lock()
	n := e.robot.stateCalls
	e.robot.mu.Unlock()
	if n != 2 {
		t.Fatalf("cold cache must gate before and after the live lookup, got %d robot_state reads", n)
	}
	e.robot.mu.Lock()
	e.robot.stateCalls = 0
	e.robot.mu.Unlock()
	e.call(t, "do_behavior", map[string]any{"name": "backflip", "confirm": true})
	e.robot.mu.Lock()
	n = e.robot.stateCalls
	e.robot.mu.Unlock()
	if n != 1 {
		t.Fatalf("warm cache needs a single gate, got %d", n)
	}
}

func TestListAnimationsRefreshBypassesCache(t *testing.T) {
	e := newEnv(t, true)
	e.call(t, "list_animations", nil)
	e.call(t, "list_animations", map[string]any{"refresh": true})
	if e.robot.listCalls != 2 {
		t.Fatalf("refresh must re-read from the robot, got %d list calls", e.robot.listCalls)
	}
}

func TestRefreshSurfacesLiveFailure(t *testing.T) {
	e := newEnv(t, true)
	e.call(t, "list_animations", nil) // fill cache
	e.robot.failList = 99
	r := e.call(t, "list_animations", map[string]any{"refresh": true})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "animation list") {
		t.Fatalf("explicit refresh must surface the live failure: %+v", r)
	}
	if r = e.call(t, "list_animations", nil); r.IsError {
		t.Fatalf("a plain read still serves the cache: %+v", r)
	}
}

func TestFailedLiveLookupFallingBackToCacheStillRechecksSafety(t *testing.T) {
	e := newEnv(t, true)
	e.robot.failList = 99
	// the background warmer fills the cache while the foreground lookup is retrying
	e.robot.onList = func() { e.app.storeAnimations("00e00000", []string{"anim_trick_backflip_01"}) }
	e.robot.mu.Lock()
	e.robot.stateCalls = 0
	e.robot.mu.Unlock()
	r := e.call(t, "do_behavior", map[string]any{"name": "backflip", "confirm": true})
	e.robot.mu.Lock()
	n := e.robot.stateCalls
	e.robot.mu.Unlock()
	if r.IsError || n != 2 {
		t.Fatalf("a live lookup that fell back to the cache must re-gate before playing: %+v gates=%d", r, n)
	}
}

func TestListBehaviorsReportsAnimationAvailability(t *testing.T) {
	e := newEnv(t, true)
	// no cached list: unknown, behavior still advertised
	r := e.call(t, "list_behaviors", map[string]any{"filter": "backflip"})
	if r.IsError || !strings.Contains(compact(r.Content[0].Text), `"availability":"unknown"`) {
		t.Fatalf("no cache must be unknown: %+v", r)
	}
	// firmware with a matching asset: available
	e.app.storeAnimations("00e00000", []string{"anim_trick_backflip_01", "anim_greeting_happy_01"})
	r = e.call(t, "list_behaviors", map[string]any{"filter": "backflip"})
	if !strings.Contains(compact(r.Content[0].Text), `"availability":"available"`) || !strings.Contains(compact(r.Content[0].Text), "anim_trick_backflip_01") {
		t.Fatalf("matching asset must be available: %+v", r)
	}
	// firmware without one: unavailable, and do_behavior agrees
	e.app.storeAnimations("00e00000", []string{"anim_greeting_happy_01"})
	r = e.call(t, "list_behaviors", map[string]any{"filter": "backflip"})
	if !strings.Contains(compact(r.Content[0].Text), `"availability":"unavailable"`) {
		t.Fatalf("no matching asset must be unavailable: %+v", r)
	}
	// the cache is stale (robot now has a flip): the note says to refresh and do_behavior still plays it
	if !strings.Contains(compact(r.Content[0].Text), "refresh") {
		t.Fatalf("unavailable must point at a refresh: %+v", r)
	}
	if d := e.call(t, "do_behavior", map[string]any{"name": "backflip", "confirm": true}); d.IsError || !e.robot.has("anim:anim_trick_backflip_01") {
		t.Fatalf("do_behavior must refresh a stale cache and play: %+v", d)
	}
	// non-animation entries carry no availability
	r = e.call(t, "list_behaviors", map[string]any{"category": "game"})
	if strings.Contains(compact(r.Content[0].Text), "availability") {
		t.Fatalf("intent/action behaviors must not claim availability: %+v", r)
	}
}

func compact(s string) string { return strings.Join(strings.Fields(s), "") }

func TestListBehaviorsSurfacesRobotSelectionError(t *testing.T) {
	e := newEnv(t, true)
	r := e.call(t, "list_behaviors", map[string]any{"filter": "backflip", "serial": "nope"})
	if r.IsError || !strings.Contains(r.Content[0].Text, "not paired") {
		t.Fatalf("selection error must be surfaced, catalog kept: %+v", r)
	}
}
