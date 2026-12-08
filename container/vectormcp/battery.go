package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

// Battery awareness. Every robot-facing tool result carries a compact "battery" block so the calling LLM
// can keep an eye on the charge, and motion tools are refused while the battery is low and not charging.
// The reading is cached for a short time and a failed read never fails (or delays for long) the tool.

const (
	batteryTTL          = 30 * time.Second // how long a good reading is reused
	batteryRetryAfter   = 10 * time.Second // after a failed read, do not dial again for this long
	batteryReadTimeout  = 3 * time.Second
	defaultLowVolts     = 3.6 // at or below this (and not charging) the guard refuses motion
	defaultOffDockLimit = 20 * time.Minute
)

// batteryCache holds the last reading per robot serial plus when the robot was last seen off the charger.
type batteryCache struct {
	mu   sync.Mutex
	last map[string]*batteryEntry
}

type batteryEntry struct {
	at         time.Time // last read attempt
	ok         bool
	level      string
	volts      float64
	charging   bool
	onPlatform bool
	offSince   time.Time // zero while on the charger platform
}

func newBatteryCache() *batteryCache { return &batteryCache{last: map[string]*batteryEntry{}} }

// batteryConfig is read from the environment on every use so tests (and operators) can change it live.
type batteryConfig struct {
	guard      bool
	lowVolts   float64
	offDockMax time.Duration
}

func loadBatteryConfig() batteryConfig {
	c := batteryConfig{guard: true, lowVolts: defaultLowVolts, offDockMax: defaultOffDockLimit}
	if v := strings.ToLower(env("VECTORMCP_LOW_BATTERY_GUARD", "on")); v == "off" || v == "0" || v == "false" {
		c.guard = false
	}
	if v, err := strconv.ParseFloat(env("VECTORMCP_LOW_BATTERY_VOLTS", ""), 64); err == nil && v >= 0 {
		c.lowVolts = v // 0 disables the voltage threshold; the robot's own LOW level still applies
	}
	if v, err := strconv.Atoi(env("VECTORMCP_OFF_DOCK_WARN_MIN", "")); err == nil && v > 0 {
		c.offDockMax = time.Duration(v) * time.Minute
	}
	return c
}

func levelName(l vectorpb.BatteryLevel) string {
	return strings.ToLower(strings.TrimPrefix(l.String(), "BATTERY_LEVEL_"))
}

// reading returns the cached or freshly read battery state for the robot the args target. ok=false means
// no usable reading (no robot, unreachable): callers must treat that as "unknown", never as an error.
func (a *App) reading(ctx context.Context, args Args, fresh bool) (string, batteryEntry, bool) {
	r, err := a.pick(args.Str("serial"))
	if err != nil {
		return "", batteryEntry{}, false
	}
	bc := a.battery
	bc.mu.Lock()
	e := bc.last[r.Esn]
	if e != nil {
		age := time.Since(e.at)
		if (e.ok && age < batteryTTL && !(fresh && (e.charging || e.onPlatform))) || (!e.ok && age < batteryRetryAfter) {
			cp := *e
			bc.mu.Unlock()
			return r.Esn, cp, e.ok
		}
	}
	bc.mu.Unlock()

	rctx, cancel := context.WithTimeout(ctx, batteryReadTimeout)
	defer cancel()
	var b *vectorpb.BatteryStateResponse
	c, err := a.dial(rctx, r.Esn)
	if err == nil {
		b, err = c.BatteryState(rctx, &vectorpb.BatteryStateRequest{})
		c.Close()
	}

	ne, ok := bc.store(r.Esn, b, err)
	return r.Esn, ne, ok
}

// store records one battery read (or its failure) for a robot and returns the resulting entry. The event
// monitor feeds the same cache, so tool calls reuse its reading instead of dialing the robot again.
func (bc *batteryCache) store(esn string, b *vectorpb.BatteryStateResponse, err error) (batteryEntry, bool) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	n := &batteryEntry{at: time.Now()}
	if old := bc.last[esn]; old != nil {
		n.offSince = old.offSince
	}
	if err != nil || b == nil {
		// keep the old off-dock clock and old values for context, but mark the reading unusable
		if old := bc.last[esn]; old != nil {
			n.level, n.volts, n.charging, n.onPlatform = old.level, old.volts, old.charging, old.onPlatform
		}
		bc.last[esn] = n
		return *n, false
	}
	n.ok, n.level, n.volts, n.charging, n.onPlatform = true, levelName(b.BatteryLevel), float64(b.BatteryVolts), b.IsCharging, b.IsOnChargerPlatform
	switch {
	case n.onPlatform:
		n.offSince = time.Time{}
	case n.offSince.IsZero():
		n.offSince = n.at
	}
	bc.last[esn] = n
	return *n, true
}

// isLow reports whether the reading counts as low and not charging.
func (e batteryEntry) isLow(cfg batteryConfig) bool {
	if e.charging {
		return false
	}
	return e.level == "low" || (cfg.lowVolts > 0 && e.volts > 0 && float32(e.volts) <= float32(cfg.lowVolts))
}

// block renders the compact battery block shown on every robot-facing result.
func (e batteryEntry) block(cfg batteryConfig) map[string]any {
	m := map[string]any{"level": e.level, "volts": round2(e.volts), "charging": e.charging, "on_charger_platform": e.onPlatform}
	switch {
	case e.isLow(cfg):
		if cfg.guard {
			m["warning"] = fmt.Sprintf("Battery LOW (%.2f V) and not charging. Motion tools are refused until he charges: call go_to_charger now.", e.volts)
		} else {
			m["warning"] = fmt.Sprintf("Battery LOW (%.2f V) and not charging. Call go_to_charger soon.", e.volts)
		}
	case !e.onPlatform && !e.offSince.IsZero() && time.Since(e.offSince) >= cfg.offDockMax:
		m["warning"] = fmt.Sprintf("Off the charger for %d min; consider go_to_charger before the battery runs low.", int(time.Since(e.offSince).Minutes()))
	}
	return m
}

func round2(f float64) float64 { return float64(int(f*100+0.5)) / 100 }

// hasSerial reports whether the tool targets one robot (its schema carries the serial property).
func (t Tool) hasSerial() bool {
	p, _ := t.Schema["properties"].(map[string]any)
	_, ok := p["serial"]
	return ok
}

// batteryExempt tools already report the battery themselves, or must never wait on an extra robot dial.
var batteryExempt = map[string]bool{"get_battery": true, "get_status": true, "stop": true, "stop_behavior": true,
	"subscribe_events": true, "unsubscribe_events": true, "list_event_subscriptions": true, "vector_presence": true}

// motionGuarded reports whether the call moves the robot's body: the tools below and every non-safe behavior
// except docking. go_to_charger, stop, get_status and take_photo are never guarded.
func motionGuarded(t Tool, args Args) bool {
	switch t.Name {
	case "drive_wheels", "drive_straight", "turn_in_place", "leave_charger":
		return true
	case "step_and_look":
		s, err := parseStep(args)
		return err != nil || s.moves() // a pure look never moves; a bad argument is rejected by the tool itself
	case "do_behavior":
		b, ok := findBehavior(args.Str("name"))
		return ok && b.Risk != riskSafe && b.Name != "go_to_charger"
	}
	return false
}

// invalidate makes the cached reading stale so the next read dials the robot, keeping the off-dock clock.
func (bc *batteryCache) invalidate(esn string) {
	bc.mu.Lock()
	if e := bc.last[esn]; e != nil {
		e.at = time.Time{}
	}
	bc.mu.Unlock()
}

// withBattery runs the battery guard before a tool and appends the battery block to its result after.
func (a *App) withBattery(ctx context.Context, t Tool, args Args, run func() *Result) *Result {
	if !t.hasSerial() || batteryExempt[t.Name] {
		return run()
	}
	cfg := loadBatteryConfig()
	if cfg.guard && motionGuarded(t, args) {
		if _, e, ok := a.reading(ctx, args, true); ok && e.isLow(cfg) {
			res := fail("%s refused: battery is low (%s, %.2f V) and Vector is not charging, so moving risks him dying off the charger. Call go_to_charger first, wait for him to charge, then retry.", t.Name, e.level, e.volts)
			return attachBattery(res, e.block(cfg))
		}
	}
	res := run()
	// Re-read (cached) after the tool: the block describes the robot now, not before the action.
	if _, e, ok := a.reading(ctx, args, false); ok {
		return attachBattery(res, e.block(cfg))
	}
	return res
}

// attachBattery adds the block without breaking existing readers: a lone JSON-object text result gets a
// "battery" key; anything else (images, plain text, errors) gets one extra trailing text block.
func attachBattery(res *Result, block map[string]any) *Result {
	if res == nil {
		return res
	}
	if len(res.Content) == 1 && res.Content[0].Type == "text" && !res.IsError {
		var obj map[string]any
		if json.Unmarshal([]byte(res.Content[0].Text), &obj) == nil && obj != nil {
			if _, has := obj["battery"]; !has {
				obj["battery"] = block
				if b, err := json.MarshalIndent(obj, "", "  "); err == nil {
					res.Content[0].Text = string(b)
					return res
				}
			}
		}
	}
	b, err := json.Marshal(map[string]any{"battery": block})
	if err != nil {
		return res
	}
	res.Content = append(res.Content, Content{Type: "text", Text: string(b)})
	return res
}
