package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Camera burst, step-and-look and the hardened dock. Shared helpers live here; the tool entries sit in
// tools_admin.go (camera_burst) and tools_robot.go (step_and_look, go_to_charger).

const (
	defaultToolTimeout  = 90 * time.Second
	defaultDockTimeout  = 180 * time.Second // the robot gave up with DeadlineExceeded at 90 s when the charger was out of view
	maxDockTimeout      = 240 * time.Second
	dockTimeoutMargin   = 15 * time.Second // setup + verification around the dock call itself
	frameTimeout        = 20 * time.Second
	chargerLookTimeout  = 6 * time.Second
	maxBurstFrames      = 10
	defaultBurstFrames  = 5
	defaultStepHeadDeg  = 10.0 // leave_charger raises the head; step_and_look sets it back before every look
	maxStepMM           = 300.0
	maxStepTurnDeg      = 180.0
	defaultStepSpeed    = 60.0
	defaultStepSettleMS = 500.0
)

// toolTimeout is how long one call of a tool may run. Everything gets 90 s except docking.
func toolTimeout(t Tool, args Args) time.Duration {
	switch t.Name {
	case "go_to_charger":
		d, err := dockTimeout(args)
		if err != nil {
			d = defaultDockTimeout // the handler rejects the bad value before any motion
		}
		return d + dockTimeoutMargin
	case "do_behavior":
		if b, ok := findBehavior(args.Str("name")); ok && b.Name == "go_to_charger" {
			return defaultDockTimeout + dockTimeoutMargin
		}
	}
	return defaultToolTimeout
}

func dockTimeout(args Args) (time.Duration, error) {
	s, err := args.Range("timeout_s", defaultDockTimeout.Seconds(), 30, maxDockTimeout.Seconds())
	if err != nil {
		return 0, err
	}
	return time.Duration(s * float64(time.Second)), nil
}

// captureFrame grabs one camera frame and saves it under the images dir as name. A save failure is not an error.
func (a *App) captureFrame(ctx context.Context, c *Conn, hi bool, name string) (data []byte, enc, saved string, err error) {
	resp, err := c.CaptureSingleImage(ctx, &vectorpb.CaptureSingleImageRequest{EnableHighResolution: hi})
	if err != nil {
		return nil, "", "", fmt.Errorf("camera capture failed: %v", err)
	}
	if !isJPEG(resp.Data) {
		return nil, "", "", fmt.Errorf("robot returned a non-JPEG frame (encoding %s, %d bytes)", resp.ImageEncoding, len(resp.Data))
	}
	if os.MkdirAll(a.ImagesDir, 0o755) == nil {
		p := filepath.Join(a.ImagesDir, name)
		if os.WriteFile(p, resp.Data, 0o644) == nil {
			saved = p
		}
	}
	return resp.Data, resp.ImageEncoding.String(), saved, nil
}

func cameraBurst(ctx context.Context, a *App, args Args) (*Result, error) {
	n, err := args.Range("frames", defaultBurstFrames, 1, maxBurstFrames)
	if err != nil {
		return nil, err
	}
	gap, err := args.Range("interval_ms", 400, 0, 5000)
	if err != nil {
		return nil, err
	}
	hi := args.Bool("high_resolution")
	frames := int(n)
	return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
		stamp := time.Now().UTC().Format("20060102-150405") + "-" + randHex(3)
		var images [][]byte
		var meta []map[string]any
		var stopped string
		for i := 0; i < frames; i++ {
			if i > 0 && gap > 0 {
				select {
				case <-time.After(time.Duration(gap * float64(time.Millisecond))):
				case <-ctx.Done():
				}
			}
			fctx, cancel := context.WithTimeout(ctx, frameTimeout)
			data, enc, saved, err := a.captureFrame(fctx, c, hi, fmt.Sprintf("vector-burst-%s-%02d.jpg", stamp, i+1))
			cancel()
			if err != nil {
				stopped = fmt.Sprintf("frame %d: %v", i+1, err)
				break
			}
			images = append(images, data)
			m := map[string]any{"index": i + 1, "bytes": len(data), "encoding": enc}
			if saved != "" {
				m["saved"] = saved
			}
			meta = append(meta, m)
		}
		if len(images) == 0 {
			return nil, fmt.Errorf("camera_burst captured nothing: %s", stopped)
		}
		note := map[string]any{"ok": stopped == "", "requested": frames, "captured": len(images), "frames": meta}
		if stopped != "" {
			note["stopped_early"] = stopped
		}
		r := jsonResult(note)
		for _, b := range images {
			r.Content = append(r.Content, imageContent(b))
		}
		return r, nil
	})
}

// stepRequest reads and range-checks the step_and_look motion arguments.
type stepRequest struct {
	dist, turn, speed, head, settle float64
	leave, hi                       bool
}

func parseStep(args Args) (stepRequest, error) {
	var s stepRequest
	var err error
	if s.dist, err = args.Range("distance_mm", 0, -maxStepMM, maxStepMM); err != nil {
		return s, err
	}
	if s.turn, err = args.Range("turn_degrees", 0, -maxStepTurnDeg, maxStepTurnDeg); err != nil {
		return s, err
	}
	if s.speed, err = args.Range("speed_mmps", defaultStepSpeed, 1, 100); err != nil {
		return s, err
	}
	if s.head, err = args.Range("head_angle_deg", defaultStepHeadDeg, -22, 45); err != nil {
		return s, err
	}
	if s.settle, err = args.Range("settle_ms", defaultStepSettleMS, 0, 3000); err != nil {
		return s, err
	}
	s.leave, s.hi = args.Bool("leave_charger"), args.Bool("high_resolution")
	return s, nil
}

// moves reports whether the call drives the robot at all (a pure look is never battery-guarded).
func (s stepRequest) moves() bool { return s.dist != 0 || s.turn != 0 || s.leave }

func stepAndLook(ctx context.Context, a *App, args Args) (*Result, error) {
	s, err := parseStep(args)
	if err != nil {
		return nil, err
	}
	return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
		defer c.stopMotors()
		steps := []map[string]any{}
		okAll := true
		halted := false // a failed motion step cancels the motion that follows, but not the head angle and the photo
		step := func(name string, res string, err error) {
			m := map[string]any{"step": name}
			switch {
			case err != nil:
				m["ok"], m["error"] = false, scrub(err.Error())
			default:
				m["ok"], m["result"] = res == "ACTION_RESULT_SUCCESS" || strings.HasSuffix(res, "COMPLETE_STATE"), res
			}
			okAll = okAll && m["ok"] == true
			halted = halted || m["ok"] != true
			steps = append(steps, m)
		}
		var rs *vectorpb.RobotState
		if s.moves() {
			// Same safety stance as the auto-dock: unreadable state or a lifted robot means no motion.
			rs, err = robotState(ctx, c)
			if err != nil {
				return nil, fmt.Errorf("step_and_look refused: cannot read the robot state, so cannot tell it is safe to move: %v", err)
			}
			if b := statusBits(rs.Status); b["picked_up"] || b["being_held"] || b["cliff_detected"] {
				return nil, fmt.Errorf("step_and_look refused: Vector is picked up, held or at a cliff")
			}
		}
		if s.leave && rs != nil && statusBits(rs.Status)["on_charger"] {
			r, err := c.DriveOffCharger(ctx, &vectorpb.DriveOffChargerRequest{})
			res := ""
			if err == nil {
				res = r.Result.String()
			}
			step("leave_charger", res, err)
		}
		if s.turn != 0 && !halted && ctx.Err() == nil {
			r, err := c.TurnInPlace(ctx, &vectorpb.TurnInPlaceRequest{IdTag: nextIdTag(), AngleRad: float32(s.turn * math.Pi / 180), SpeedRadPerSec: float32(90 * math.Pi / 180), AccelRadPerSec2: 10, TolRad: 0.05})
			res := ""
			if err == nil {
				res = actionResult(r.Result)
			}
			step("turn", res, err)
		}
		if s.dist != 0 && !halted && ctx.Err() == nil {
			r, err := c.DriveStraight(ctx, &vectorpb.DriveStraightRequest{IdTag: nextIdTag(), SpeedMmps: float32(s.speed), DistMm: float32(s.dist)})
			res := ""
			if err == nil {
				res = actionResult(r.Result)
			}
			step("drive", res, err)
		}
		// Always re-send the head angle: leave_charger (and some motion) raises it.
		r, err := c.SetHeadAngle(ctx, &vectorpb.SetHeadAngleRequest{IdTag: nextIdTag(), AngleRad: float32(s.head * math.Pi / 180), MaxSpeedRadPerSec: 10, AccelRadPerSec2: 10})
		res := ""
		if err == nil {
			res = actionResult(r.Result)
		}
		step("head_angle", res, err)
		if s.settle > 0 {
			select {
			case <-time.After(time.Duration(s.settle * float64(time.Millisecond))):
			case <-ctx.Done():
			}
		}
		fctx, cancel := context.WithTimeout(ctx, frameTimeout)
		defer cancel()
		data, enc, saved, err := a.captureFrame(fctx, c, s.hi, fmt.Sprintf("vector-step-%s.jpg", time.Now().UTC().Format("20060102-150405.000")))
		if err != nil {
			return nil, fmt.Errorf("%v (motion steps done: %v)", err, steps)
		}
		note := map[string]any{"ok": okAll, "steps": steps, "bytes": len(data), "encoding": enc}
		if saved != "" {
			note["saved"] = saved
		}
		return imageResult(data, note), nil
	})
}

// chargerInView listens to the robot's object events for a short while and reports whether the charger was observed.
func chargerInView(ctx context.Context, c *Conn) bool {
	sctx, cancel := context.WithTimeout(ctx, chargerLookTimeout)
	defer cancel()
	st, err := c.EventStream(sctx, &vectorpb.EventRequest{ListType: &vectorpb.EventRequest_WhiteList{
		WhiteList: &vectorpb.FilterList{List: []string{"object_event"}}}})
	if err != nil {
		return false
	}
	for {
		ev, err := st.Recv()
		if err != nil {
			return false
		}
		if o := ev.GetEvent().GetObjectEvent().GetRobotObservedObject(); o != nil && o.ObjectType == vectorpb.ObjectType_CHARGER_BASIC {
			return true
		}
	}
}

func goToCharger(ctx context.Context, a *App, args Args) (*Result, error) {
	limit, err := dockTimeout(args)
	if err != nil {
		return nil, err
	}
	return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
		defer c.stopMotors()
		rs, err := robotState(ctx, c)
		if err != nil {
			return nil, fmt.Errorf("go_to_charger refused: cannot read the robot state, so cannot tell it is safe to drive: %v", err)
		}
		b := statusBits(rs.Status)
		if b["picked_up"] || b["being_held"] || b["cliff_detected"] {
			return nil, fmt.Errorf("go_to_charger refused: Vector is picked up, held or at a cliff")
		}
		if b["on_charger"] {
			return jsonResult(map[string]any{"ok": true, "already_on_charger": true}), nil
		}
		if !args.Bool("force") && !chargerInView(ctx, c) {
			return nil, fmt.Errorf("go_to_charger refused: the charger is not in Vector's view, and docking blind ran until the robot's own %d s deadline before. Turn him toward the charger (turn_in_place, or step_and_look to check) and retry, or pass force=true to try anyway", int(defaultToolTimeout.Seconds()))
		}
		dctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		st, err := c.DriveOnCharger(dctx, &vectorpb.DriveOnChargerRequest{})
		if err != nil {
			if dctx.Err() == context.DeadlineExceeded || status.Code(err) == codes.DeadlineExceeded {
				return nil, fmt.Errorf("go_to_charger failed: docking did not finish within %d s (motors stopped). The charger is probably out of view or blocked; reposition Vector facing it and retry", int(limit.Seconds()))
			}
			return nil, fmt.Errorf("go_to_charger failed: %v (motors stopped)", err)
		}
		out := map[string]any{"result": st.Result.String()}
		docked := false
		if r, err := a.pick(args.Str("serial")); err == nil {
			a.battery.invalidate(r.Esn) // a cached off-dock reading would hide a successful dock
		}
		if _, e, ok := a.reading(ctx, args, true); ok {
			docked = e.onPlatform
		}
		out["on_charger_platform"] = docked
		out["ok"] = st.Result == vectorpb.BehaviorResults_BEHAVIOR_COMPLETE_STATE && docked
		if out["ok"] != true {
			out["error"] = "docking did not end on the charger platform; check get_battery and retry once with the charger in view"
			r := jsonResult(out)
			r.IsError = true
			return r, nil
		}
		return jsonResult(out), nil
	})
}
