package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

// Runtime for event subscriptions (card 42f5bf3b): per-robot monitor (one long-lived connection while at least
// one subscription exists, none otherwise), outbox delivery to AP-MT, and the local low-battery fallback (D1).

const (
	monitorTick      = time.Second
	batterySampleGap = 15 * time.Second
	streamSilence    = 10 * time.Second
	fallbackAfter    = 2 * time.Minute
	promptEvery      = 10 * time.Minute
	promptMax        = 3
	dockEvery        = 5 * time.Minute
	dockMax          = 3
	fallbackPrompt   = "My battery is low. Please put me on my charger."
)

type eventsRT struct {
	a      *App
	st     *eventStore
	mu     sync.Mutex
	mons   map[string]context.CancelFunc
	now    func() time.Time
	tick   time.Duration
	silent time.Duration
	busy   atomic.Bool // a fallback action is running
	seq    map[string]int
	loop   time.Duration
}

func newEventsRT(a *App) *eventsRT {
	return &eventsRT{a: a, st: openEventStore(a.StateDir), mons: map[string]context.CancelFunc{}, now: time.Now,
		tick: monitorTick, silent: streamSilence, seq: map[string]int{}, loop: 2 * time.Second}
}

// start runs the worker loop until ctx ends.
func (rt *eventsRT) start(ctx context.Context) {
	go func() {
		t := time.NewTicker(rt.loop)
		defer t.Stop()
		for {
			rt.ensureMonitors(ctx)
			rt.deliverDue(ctx)
			rt.trackStatuses(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// ensureMonitors starts a monitor for every robot with an active subscription and stops the others.
func (rt *eventsRT) ensureMonitors(ctx context.Context) {
	want := map[string]bool{}
	for _, s := range rt.st.activeSerials() {
		want[s] = true
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for s := range want {
		if _, ok := rt.mons[s]; !ok {
			mctx, cancel := context.WithCancel(ctx)
			rt.mons[s] = cancel
			go rt.monitor(mctx, s)
		}
	}
	for s, cancel := range rt.mons {
		if !want[s] {
			cancel()
			delete(rt.mons, s)
		}
	}
}

func (rt *eventsRT) monitoring() []string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var out []string
	for s := range rt.mons {
		out = append(out, s)
	}
	return out
}

func needsBattery(subs []*Subscription) bool {
	for _, s := range subs {
		for _, e := range s.Events {
			if e == evLowBattery || e == evBatteryAbove || e == evBatteryBelow || e == evChargingDone {
				return true
			}
		}
	}
	return false
}

func (rt *eventsRT) monitor(ctx context.Context, serial string) {
	backoff := 2 * time.Second
	for ctx.Err() == nil {
		started := rt.now()
		err := rt.runConn(ctx, serial)
		if ctx.Err() != nil {
			return
		}
		log.Printf("events: monitor %s: %v (reconnecting in %s)", serial, err, backoff)
		if rt.now().Sub(started) > time.Minute {
			backoff = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > time.Minute {
			backoff = time.Minute
		}
	}
}

func (rt *eventsRT) runConn(ctx context.Context, serial string) error {
	c, err := rt.a.dial(ctx, serial)
	if err != nil {
		return err
	}
	defer c.Close()
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.EventStream(sctx, &vectorpb.EventRequest{ListType: &vectorpb.EventRequest_WhiteList{
		WhiteList: &vectorpb.FilterList{List: []string{"robot_state"}}}})
	if err != nil {
		return err
	}
	var (
		mu      sync.Mutex
		last    *vectorpb.RobotState
		lastAt  = rt.now()
		recvErr = make(chan error, 1)
	)
	go func() {
		for {
			ev, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			if rs := ev.GetEvent().GetRobotState(); rs != nil {
				mu.Lock()
				last, lastAt = rs, rt.now()
				mu.Unlock()
				if rt.a.presence != nil {
					rt.a.presence.noteSeen(serial, lastAt)
				}
			}
		}
	}()
	var (
		battAt   time.Time
		battSeq  = rt.getSeq(serial)
		batt     batteryEntry
		haveBatt bool
		force    bool
	)
	t := time.NewTicker(rt.tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-recvErr:
			return fmt.Errorf("event stream ended: %v", err)
		case <-t.C:
		}
		now := rt.now()
		mu.Lock()
		rs, seenAt := last, lastAt
		mu.Unlock()
		if now.Sub(seenAt) > rt.silent {
			return fmt.Errorf("no robot_state for %s", rt.silent) // silence watchdog
		}
		subs := rt.st.activeFor(serial)
		if len(subs) == 0 {
			return nil
		}
		cfg := loadBatteryConfig()
		if (needsBattery(subs) || rt.fallbackOn()) && (force || now.Sub(battAt) >= batterySampleGap) {
			battAt, force = now, false
			rctx, rc := context.WithTimeout(ctx, batteryReadTimeout)
			b, berr := c.BatteryState(rctx, &vectorpb.BatteryStateRequest{})
			rc()
			e, ok := rt.a.battery.store(c.Robot.Esn, b, berr)
			haveBatt = ok // a failed poll invalidates the sample: cached data must never drive the fallback
			if ok {
				batt = e
				battSeq++
				rt.setSeq(serial, battSeq)
			}
		}
		if rs == nil {
			continue
		}
		bits := statusBits(rs.Status)
		smp := Sample{At: now, HaveState: true, OnCharger: bits["on_charger"], Charging: bits["charging"],
			PickedUp: bits["picked_up"] || bits["being_held"], Cliff: bits["cliff_detected"]}
		if haveBatt {
			smp.HaveBattery, smp.BatterySeq, smp.BatteryAt = true, battSeq, battAt
			smp.Level, smp.Volts, smp.BattCharge, smp.OnPlatform = batt.level, batt.volts, batt.charging, batt.onPlatform
			smp.Low, smp.LowVolts = batt.isLow(cfg), cfg.lowVolts
		}
		want, _, err := rt.st.step(serial, smp, now)
		if err != nil {
			log.Printf("events: cannot persist state: %v", err)
		}
		force = force || want
		rt.fallbackTick(ctx, serial, smp, now)
	}
}

func (rt *eventsRT) getSeq(serial string) int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.seq[serial]
}

func (rt *eventsRT) setSeq(serial string, n int) {
	rt.mu.Lock()
	rt.seq[serial] = n
	rt.mu.Unlock()
}

func (rt *eventsRT) fallbackOn() bool {
	v := strings.ToLower(env("VECTORMCP_LOW_FALLBACK", "on"))
	return !(v == "off" || v == "0" || v == "false")
}

func (rt *eventsRT) autoDockOn() bool {
	v := strings.ToLower(env("VECTORMCP_AUTODOCK", "on"))
	return !(v == "off" || v == "0" || v == "false")
}

// fallbackTick is the local low-battery fallback (owner decision D1 = option c): low AND off the charger for
// 2 minutes -> end any agent-started behaviour and speak a prompt (max 3, 10 min apart); and, only when no
// agent was woken by this low episode, drive onto the charger (max 3 tries, 5 min apart), never while the robot
// is picked up or at a cliff. It acts on fresh readings only; stale data never moves the robot.
func (rt *eventsRT) fallbackTick(ctx context.Context, serial string, smp Sample, now time.Time) {
	if !rt.fallbackOn() || !smp.HaveBattery || now.Sub(smp.BatteryAt) > 3*batterySampleGap {
		return
	}
	f := rt.st.fallback(serial)
	low := smp.Low && !smp.OnPlatform && !smp.OnCharger
	if !low {
		if !f.LowSince.IsZero() {
			f.LowSince, f.Prompts, f.DockTries = time.Time{}, 0, 0
			rt.st.setFallback(serial, f)
		}
		return
	}
	if f.LowSince.IsZero() {
		f.LowSince = now
		rt.st.setFallback(serial, f)
		return
	}
	if now.Sub(f.LowSince) < fallbackAfter || !rt.busy.CompareAndSwap(false, true) {
		return
	}
	doPrompt := f.Prompts < promptMax && (f.LastPromptAt.IsZero() || now.Sub(f.LastPromptAt) >= promptEvery)
	doDock := rt.autoDockOn() && f.DockTries < dockMax && (f.LastDockAt.IsZero() || now.Sub(f.LastDockAt) >= dockEvery) &&
		!rt.st.agentWoken(serial, f.LowSince)
	if !doPrompt && !doDock {
		rt.busy.Store(false)
		return
	}
	safe := !smp.PickedUp && !smp.Cliff
	go func() {
		defer rt.busy.Store(false)
		actx, cancel := context.WithTimeout(ctx, 100*time.Second)
		defer cancel()
		args := Args{"serial": serial}
		if doPrompt {
			_, err := rt.a.withControl(actx, args, func(ctx context.Context, c *Conn) (*Result, error) {
				resp, err := c.SayText(ctx, &vectorpb.SayTextRequest{Text: fallbackPrompt, UseVectorVoice: true, DurationScalar: 1})
				if err == nil {
					err = c.checkStatus("say_text", resp.Status)
				}
				return nil, err
			})
			f.Prompts++
			f.LastPromptAt = rt.now()
			f.LastResult = "prompt spoken"
			if err != nil {
				f.LastResult = "prompt failed: " + scrub(err.Error())
			}
			f.LastResultAt = rt.now()
			rt.st.setFallback(serial, f)
		}
		if doDock {
			f.DockTries++
			f.LastDockAt = rt.now()
			switch {
			case !safe:
				f.LastResult = "auto go_to_charger skipped: robot is picked up or at a cliff"
			default:
				_, err := rt.a.withControl(actx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					defer c.stopMotors()
					// fresh state after control was acquired: the robot may have been lifted during the prompt
					rs, serr := robotState(ctx, c)
					if serr != nil {
						return nil, errDockUnsafe
					}
					if b := statusBits(rs.Status); b["picked_up"] || b["being_held"] || b["cliff_detected"] {
						return nil, errDockUnsafe
					}
					_, err := c.DriveOnCharger(ctx, &vectorpb.DriveOnChargerRequest{})
					return nil, err
				})
				_, e, ok := rt.a.reading(actx, args, true)
				switch {
				case err == errDockUnsafe:
					f.LastResult = "auto go_to_charger skipped: robot is picked up, at a cliff, or its state is unavailable"
				case err != nil:
					f.LastResult = "auto go_to_charger failed: " + scrub(err.Error())
				case ok && e.onPlatform:
					f.LastResult = "auto go_to_charger: on the charger platform"
				default:
					f.LastResult = "auto go_to_charger: not confirmed on the charger platform"
				}
			}
			f.LastResultAt = rt.now()
			rt.st.setFallback(serial, f)
		}
	}()
}

var errDockUnsafe = errors.New("unsafe to dock")

// ---- AP-MT client ----

func (a *App) apBase() string {
	return strings.TrimRight(firstNonEmpty(os.Getenv("AW_KG_ENDPOINT"), "https://agents-platform.aw.tekflox.com/v1"), "/")
}

func (a *App) apKey() string {
	return firstNonEmpty(os.Getenv("AW_EVENTS_API_KEY"), os.Getenv("AW_KG_API_KEY"))
}

func (a *App) apDo(ctx context.Context, method, path string, body any) (int, []byte, error) {
	key := a.apKey()
	if key == "" {
		return 0, nil, fmt.Errorf("no events API key: set events_api_key (or agent_api_key) in the app config")
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.apBase()+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s", scrub(err.Error()))
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b, nil
}

func apDetail(b []byte) string {
	var v struct {
		Detail any `json:"detail"`
	}
	if json.Unmarshal(b, &v) == nil && v.Detail != nil {
		return scrub(fmt.Sprint(v.Detail))
	}
	if len(b) > 200 {
		b = b[:200]
	}
	return scrub(string(b))
}

func (a *App) registerGrant(ctx context.Context, runID, label string) (string, error) {
	code, b, err := a.apDo(ctx, http.MethodPost, "/session-wake-grants", map[string]any{"caller_run_id": runID, "source": "vector", "label": label})
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("Agents Platform refused the subscription (HTTP %d): %s", code, apDetail(b))
	}
	var g struct {
		GrantID string `json:"grant_id"`
	}
	if json.Unmarshal(b, &g) != nil || g.GrantID == "" {
		return "", fmt.Errorf("Agents Platform answered without a grant id")
	}
	return g.GrantID, nil
}

func (a *App) revokeGrant(ctx context.Context, grant string) error {
	code, b, err := a.apDo(ctx, http.MethodDelete, "/session-wake-grants/"+url.PathEscape(grant), nil)
	if err != nil {
		return err
	}
	if code >= 300 && code != http.StatusNotFound {
		return fmt.Errorf("HTTP %d: %s", code, apDetail(b))
	}
	return nil
}

// ---- outbox delivery ----

var retryBackoff = []time.Duration{5 * time.Second, 15 * time.Second, 60 * time.Second, 5 * time.Minute}

func (rt *eventsRT) deliverDue(ctx context.Context) {
	for _, e := range rt.st.due(rt.now()) {
		rt.deliverOne(ctx, e)
	}
}

func (rt *eventsRT) deliverOne(ctx context.Context, e *OutEntry) {
	now := rt.now()
	if sub := rt.st.sub(e.SubID); sub == nil || sub.Rejected != "" || !sub.Enabled {
		reason := "subscription ended"
		if sub != nil && sub.Rejected != "" {
			reason = sub.Rejected
		}
		rt.st.settle(e.EventID, outRejected, reason, now, "", now)
		return
	}
	if now.Sub(e.CreatedAt) > outboxLifetime {
		rt.st.settle(e.EventID, outExpired, "not delivered within "+outboxLifetime.String()+"; dropped as stale", now, "", now)
		return
	}
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	code, b, err := rt.a.apDo(dctx, http.MethodPost, "/session-wake-grants/"+url.PathEscape(e.GrantID)+"/events",
		map[string]any{"event_id": e.EventID, "payload": e.Payload})
	retry := func(why string) {
		i := e.Attempts
		if i >= len(retryBackoff) {
			i = len(retryBackoff) - 1
		}
		rt.st.settle(e.EventID, outPending, why, now.Add(retryBackoff[i]), "", now)
	}
	switch {
	case err != nil:
		retry(err.Error())
	case code >= 200 && code < 300:
		rt.st.settle(e.EventID, outSent, "", now, "", now)
	case code == 404 || code == 410 || code == 403:
		reason := fmt.Sprintf("grant refused (HTTP %d): %s", code, apDetail(b))
		rt.st.settle(e.EventID, outRejected, reason, now, reason, now)
	case code == 400 || code == 409 || code == 413 || code == 429:
		rt.st.settle(e.EventID, outRejected, fmt.Sprintf("refused (HTTP %d): %s", code, apDetail(b)), now, "", now)
	default:
		retry(fmt.Sprintf("HTTP %d: %s", code, apDetail(b)))
	}
}

// trackStatuses polls AP-MT for sent events until the wake settles (pending, firing, fired, error...).
func (rt *eventsRT) trackStatuses(ctx context.Context) {
	for _, e := range rt.st.toCheck(rt.now()) {
		dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		code, b, err := rt.a.apDo(dctx, http.MethodGet, "/session-wake-grants/"+url.PathEscape(e.GrantID)+"/events/"+url.PathEscape(e.EventID), nil)
		cancel()
		if err != nil || code != http.StatusOK {
			rt.st.setApStatus(e.EventID, e.ApStatus, rt.now())
			continue
		}
		var v struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(b, &v) == nil && v.Status != "" {
			rt.st.setApStatus(e.EventID, v.Status, rt.now())
		}
	}
}

// eventChecks feeds the self-check: undelivered, rejected or expired wakes, rejected subscriptions and what the
// local low-battery fallback did. Nothing is reported while there are no subscriptions.
func (a *App) eventChecks() []Check {
	if a.events == nil {
		return nil
	}
	rt := a.events
	var cs []Check
	subs := rt.st.subs()
	if len(subs) == 0 {
		return nil
	}
	pending, rejected, expired, wakeFailed, overdue := 0, 0, 0, 0, 0
	var lastErr string
	nowT := rt.now()
	for _, e := range rt.st.outbox() {
		if e.Status == outSent {
			switch e.ApStatus {
			case "error", "cancelled", "failed":
				wakeFailed++
				lastErr = "wake " + e.EventID + " ended " + e.ApStatus
			case "pending", "firing":
				if nowT.Sub(e.SentAt) > outboxLifetime {
					overdue++
				}
			}
		}
		switch e.Status {
		case outPending:
			pending++
			if e.LastError != "" {
				lastErr = e.LastError
			}
		case outRejected:
			rejected++
			lastErr = e.LastError
		case outExpired:
			expired++
		}
	}
	for _, s := range subs {
		if s.Rejected != "" {
			cs = append(cs, bad("event_subscription", "subscription "+s.ID+" was rejected by Agents Platform: "+scrub(s.Rejected),
				"subscribe again from the agent session (the grant was revoked or its session cannot be woken)"))
		}
	}
	switch {
	case pending+rejected+expired+wakeFailed+overdue == 0:
		cs = append(cs, pass("event_delivery", "no pending, rejected or expired event deliveries"))
	default:
		cs = append(cs, warn("event_delivery", fmt.Sprintf("%d pending, %d rejected, %d expired, %d failed wakes, %d unresolved wakes (over %s); last error: %s", pending, rejected, expired, wakeFailed, overdue, outboxLifetime, scrub(lastErr)),
			"check events_api_key / agent_api_key and that the Agents Platform URL is reachable from the pod"))
	}
	for _, serial := range rt.st.activeSerials() {
		if f := rt.st.fallback(serial); f.LastResult != "" {
			cs = append(cs, pass("low_battery_fallback", fmt.Sprintf("robot %s: %s (prompts %d, dock tries %d)", serial, f.LastResult, f.Prompts, f.DockTries)))
		}
	}
	return cs
}
