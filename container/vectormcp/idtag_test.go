package main

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The robot rejects an action request whose id_tag is outside the SDK range with "Invalid Action tag_id"
// (the proto default 0 is out of range). These fakes behave the same way and remember the tags they saw.
var (
	tagMu   sync.Mutex
	tagSeen = map[string][]int32{}
)

func (f *fakeRobot) actionFor(name string, tag int32) (*vectorpb.ActionResult, error) {
	tagMu.Lock()
	tagSeen[name] = append(tagSeen[name], tag)
	tagMu.Unlock()
	if tag < int32(vectorpb.ActionTagConstants_FIRST_SDK_TAG) || tag > int32(vectorpb.ActionTagConstants_LAST_SDK_TAG) {
		return nil, status.Error(codes.InvalidArgument, "Invalid Action tag_id")
	}
	return &vectorpb.ActionResult{Code: vectorpb.ActionResult_ACTION_RESULT_SUCCESS}, nil
}

func (f *fakeRobot) DriveStraight(_ context.Context, r *vectorpb.DriveStraightRequest) (*vectorpb.DriveStraightResponse, error) {
	f.rec("straight")
	res, err := f.actionFor("straight", r.IdTag)
	if err != nil {
		return nil, err
	}
	return &vectorpb.DriveStraightResponse{Result: res}, nil
}
func (f *fakeRobot) TurnInPlace(_ context.Context, r *vectorpb.TurnInPlaceRequest) (*vectorpb.TurnInPlaceResponse, error) {
	f.rec("turn")
	f.mu.Lock()
	ft := f.failTurn
	f.mu.Unlock()
	if ft {
		return &vectorpb.TurnInPlaceResponse{Result: &vectorpb.ActionResult{Code: vectorpb.ActionResult_ABORT}}, nil
	}
	res, err := f.actionFor("turn", r.IdTag)
	if err != nil {
		return nil, err
	}
	return &vectorpb.TurnInPlaceResponse{Result: res}, nil
}
func (f *fakeRobot) SetHeadAngle(_ context.Context, r *vectorpb.SetHeadAngleRequest) (*vectorpb.SetHeadAngleResponse, error) {
	f.rec("head")
	res, err := f.actionFor("head", r.IdTag)
	if err != nil {
		return nil, err
	}
	return &vectorpb.SetHeadAngleResponse{Result: res}, nil
}
func (f *fakeRobot) SetLiftHeight(_ context.Context, r *vectorpb.SetLiftHeightRequest) (*vectorpb.SetLiftHeightResponse, error) {
	f.rec("lift")
	res, err := f.actionFor("lift", r.IdTag)
	if err != nil {
		return nil, err
	}
	return &vectorpb.SetLiftHeightResponse{Result: res}, nil
}
func (f *fakeRobot) PickupObject(_ context.Context, r *vectorpb.PickupObjectRequest) (*vectorpb.PickupObjectResponse, error) {
	f.rec("pickup")
	res, err := f.actionFor("pickup", r.IdTag)
	if err != nil {
		return nil, err
	}
	return &vectorpb.PickupObjectResponse{Result: res}, nil
}
func (f *fakeRobot) PlaceObjectOnGroundHere(_ context.Context, r *vectorpb.PlaceObjectOnGroundHereRequest) (*vectorpb.PlaceObjectOnGroundHereResponse, error) {
	f.rec("place")
	res, err := f.actionFor("place", r.IdTag)
	if err != nil {
		return nil, err
	}
	return &vectorpb.PlaceObjectOnGroundHereResponse{Result: res}, nil
}

func TestIdTagBoundsMatchTheSDK(t *testing.T) {
	if idTagMin != int32(vectorpb.ActionTagConstants_FIRST_SDK_TAG) || idTagMax != int32(vectorpb.ActionTagConstants_LAST_SDK_TAG) {
		t.Fatalf("allocator range %d..%d differs from the SDK's %d..%d", idTagMin, idTagMax,
			vectorpb.ActionTagConstants_FIRST_SDK_TAG, vectorpb.ActionTagConstants_LAST_SDK_TAG)
	}
}

func TestNextIdTagStaysInSDKRangeAndWraps(t *testing.T) {
	seen := map[int32]bool{}
	for i := 0; i < 5; i++ {
		tag := nextIdTag()
		if tag < idTagMin || tag > idTagMax || seen[tag] {
			t.Fatalf("tag %d out of range or repeated", tag)
		}
		seen[tag] = true
	}
	// Force the sequence to the end of the range: it must wrap, never leave it.
	atomic.StoreUint32(&idTagSeq, idTagMax-idTagMin)
	if got := nextIdTag(); got != idTagMax {
		t.Fatalf("last tag = %d, want %d", got, idTagMax)
	}
	if got := nextIdTag(); got != idTagMin {
		t.Fatalf("wrapped tag = %d, want %d", got, idTagMin)
	}
}

func TestEverySDKActionRequestCarriesAValidIdTag(t *testing.T) {
	e := newEnv(t, true)
	cases := []struct {
		tool, key string
		args      map[string]any
	}{
		{"drive_straight", "straight", map[string]any{"distance_mm": 50}},
		{"turn_in_place", "turn", map[string]any{"degrees": 45}},
		{"set_head_angle", "head", map[string]any{"degrees": 10}},
		{"set_lift_height", "lift", map[string]any{"height_mm": 60}},
		{"do_behavior", "wheelie", map[string]any{"name": "wheelie", "confirm": true}},
		{"do_behavior", "pickup", map[string]any{"name": "pickup_cube", "confirm": true}},
		{"do_behavior", "place", map[string]any{"name": "place_cube", "confirm": true}},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			tagMu.Lock()
			delete(tagSeen, tc.key)
			tagMu.Unlock()
			r := e.call(t, tc.tool, tc.args)
			if r.IsError || !strings.Contains(r.Content[0].Text, "ACTION_RESULT_SUCCESS") {
				t.Fatalf("robot rejected the request: %+v", r)
			}
			tagMu.Lock()
			tags := tagSeen[tc.key]
			tagMu.Unlock()
			if len(tags) != 1 || tags[0] < int32(vectorpb.ActionTagConstants_FIRST_SDK_TAG) || tags[0] > int32(vectorpb.ActionTagConstants_LAST_SDK_TAG) {
				t.Fatalf("%s sent id_tag %v, want one tag in the SDK range", tc.key, tags)
			}
		})
	}
}
