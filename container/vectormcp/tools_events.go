package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type ctxKey string

const callerRunKey ctxKey = "caller-run-id"

func callerRun(ctx context.Context) string {
	s, _ := ctx.Value(callerRunKey).(string)
	return strings.TrimSpace(s)
}

func eventTools() []Tool {
	evList := []string{evOnCharger, evOffCharger, evChargingStarted, evChargingDone, evPickedUp, evCliff, evLowBattery, evBatteryAbove, evBatteryBelow, evRobotOffline, evRobotOnline}
	return []Tool{
		{"subscribe_events", "Subscribe THIS session to Vector events: when one happens the Agents Platform wakes this session with the event (edges only, 60 s default cooldown, 12 events/hour). Events: " + strings.Join(evList, ", ") +
			". battery_above/battery_below need a threshold (volts or level). robot_offline fires once when the robot has been unreachable longer than the threshold (default 5 min; re-alert at most hourly), robot_online on recovery. Low battery is also handled locally if no agent answers. Example: {\"events\":[\"low_battery\",\"picked_up\"],\"label\":\"watch\"}.",
			schema(true, []string{"events"}, map[string]any{
				"events":       map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": evList}, "description": "Events to be woken for"},
				"label":        str("Short label shown in the wake prompt, default 'vector'"),
				"cooldown_s":   intg("Minimum seconds between the same event, default 60, minimum 10"),
				"volts":        num("Threshold in volts for battery_above / battery_below"),
				"level":        enum("Threshold level for battery_above / battery_below (instead of volts)", "low", "nominal", "full"),
				"qualifier":    enum("Only count samples while charging / discharging, default any", "charging", "discharging", "any"),
				"hysteresis_v": num("Re-arm band in volts for a volts threshold, default 0.05, minimum 0.02"),
			}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				run := callerRun(ctx)
				if run == "" {
					return nil, fmt.Errorf("cannot identify the calling session (no x-aw-caller-run-id): subscribe_events works only from an agent run")
				}
				raw, _ := args["events"].([]any)
				if len(raw) == 0 {
					return nil, fmt.Errorf("events is required (one or more of: %s)", strings.Join(evList, ", "))
				}
				var evs []string
				seen := map[string]bool{}
				for _, v := range raw {
					e := strings.TrimSpace(fmt.Sprint(v))
					if !eventTypes[e] {
						return nil, fmt.Errorf("unknown event %q (valid: %s)", e, strings.Join(evList, ", "))
					}
					if !seen[e] {
						seen[e] = true
						evs = append(evs, e)
					}
				}
				var thr []Threshold
				for _, e := range evs {
					if e != evBatteryAbove && e != evBatteryBelow {
						continue
					}
					t := Threshold{Event: e, Level: args.Str("level"), Qualifier: args.Str("qualifier")}
					v, err := args.Range("volts", 0, 0, 5)
					if err != nil {
						return nil, err
					}
					h, err := args.Range("hysteresis_v", 0, 0, 1)
					if err != nil {
						return nil, err
					}
					t.Volts, t.Hysteresis = v, h
					if t.Volts == 0 && levelRank(t.Level) < 0 {
						return nil, fmt.Errorf("%s needs volts (e.g. 3.7) or level (low, nominal, full)", e)
					}
					thr = append(thr, t)
				}
				cd, err := args.Range("cooldown_s", defaultCooldown.Seconds(), minCooldown.Seconds(), 86400)
				if err != nil {
					return nil, err
				}
				r, err := a.pick(args.Str("serial"))
				if err != nil {
					return nil, err
				}
				label := args.Str("label")
				if label == "" {
					label = "vector"
				}
				if len(label) > 80 {
					label = label[:80]
				}
				grant, err := a.registerGrant(ctx, run, label)
				if err != nil {
					return nil, err
				}
				s := &Subscription{ID: newID(), Serial: r.Esn, Label: label, GrantID: grant, Events: evs, Thresholds: thr,
					CooldownS: int(cd), Enabled: true, CreatedAt: time.Now()}
				if err := a.events.st.addSub(s); err != nil {
					a.revokeGrant(ctx, grant)
					return nil, fmt.Errorf("cannot persist the subscription: %v", err)
				}
				return jsonResult(map[string]any{"ok": true, "subscription_id": s.ID, "robot": r.Esn, "events": evs, "cooldown_s": s.CooldownS,
					"note": "this session is woken when an event happens; unsubscribe_events ends it"}), nil
			}},
		{"unsubscribe_events", "End an event subscription (revokes its wake grant). Example: {\"subscription_id\":\"ab12cd34ef\"}.",
			schema(false, []string{"subscription_id"}, map[string]any{"subscription_id": str("Id from subscribe_events or list_event_subscriptions")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				s := a.events.st.sub(args.Str("subscription_id"))
				if s == nil {
					return nil, fmt.Errorf("no subscription %q", args.Str("subscription_id"))
				}
				note := "grant revoked"
				if err := a.revokeGrant(ctx, s.GrantID); err != nil {
					note = "subscription ended locally; revoking the grant failed: " + scrub(err.Error())
				}
				a.events.st.disable(s.ID)
				return jsonResult(map[string]any{"ok": true, "subscription_id": s.ID, "note": note}), nil
			}},
		{"list_event_subscriptions", "List event subscriptions and the recent delivery state (pending, sent, rejected, expired) plus the local low-battery fallback. Example: {}.",
			schema(false, nil, nil),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				return jsonResult(a.events.summary()), nil
			}},
	}
}

func (rt *eventsRT) summary() map[string]any {
	var subs []map[string]any
	for _, s := range rt.st.subs() {
		state := "active"
		switch {
		case s.Rejected != "":
			state = "rejected: " + s.Rejected
		case !s.Enabled:
			state = "ended"
		}
		subs = append(subs, map[string]any{"subscription_id": s.ID, "robot": s.Serial, "label": s.Label, "events": s.Events, "cooldown_s": s.CooldownS, "state": state})
	}
	var out []map[string]any
	for _, e := range rt.st.outbox() {
		m := map[string]any{"event_id": e.EventID, "event": e.Type, "status": e.Status, "attempts": e.Attempts, "created_at": e.CreatedAt.UTC().Format(time.RFC3339)}
		if e.LastError != "" {
			m["error"] = e.LastError
		}
		if e.ApStatus != "" {
			m["wake"] = e.ApStatus
		}
		out = append(out, m)
	}
	fb := map[string]any{}
	for _, s := range rt.st.activeSerials() {
		f := rt.st.fallback(s)
		fb[s] = map[string]any{"prompts": f.Prompts, "dock_tries": f.DockTries, "last_result": f.LastResult}
	}
	return map[string]any{"subscriptions": subs, "recent_events": out, "low_battery_fallback": fb, "monitoring": rt.monitoring()}
}
