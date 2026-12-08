package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Persisted subscriptions, detector state and outbox (card 42f5bf3b). One JSON file under StateDir
// (/data/vectormcp, on the app's persistent volume), written atomically (temp file + rename). The event id
// counter and the outbox entry are written in the SAME save, BEFORE the first delivery attempt, so a crash
// between detect and send resends the same id instead of minting a new one.

const (
	outPending  = "pending"
	outSent     = "sent"
	outRejected = "rejected"
	outExpired  = "expired"

	outboxKeep     = 60               // terminal entries kept for list/self-check
	wakeTrackFor   = 24 * time.Hour   // AP-MT retries a wake up to 24 h; keep polling its status that long
	outboxLifetime = 30 * time.Minute // a low-battery wake older than this is stale: expire, do not deliver
)

// Subscription is one agent's request: its own grant on AP-MT and its own detector state.
type Subscription struct {
	ID         string      `json:"id"`
	Serial     string      `json:"serial"`
	Label      string      `json:"label"`
	GrantID    string      `json:"grant_id"`
	Events     []string    `json:"events"`
	Thresholds []Threshold `json:"thresholds,omitempty"`
	CooldownS  int         `json:"cooldown_s"`
	Counter    int         `json:"counter"`
	Enabled    bool        `json:"enabled"`
	Rejected   string      `json:"rejected,omitempty"` // grant revoked/unknown: stays visible, never retried
	CreatedAt  time.Time   `json:"created_at"`
	Det        DetState    `json:"det"`
}

func (s *Subscription) cfg() subCfg {
	c := subCfg{Events: map[string]bool{}, Thresholds: s.Thresholds, Cooldown: time.Duration(s.CooldownS) * time.Second}
	for _, e := range s.Events {
		c.Events[e] = true
	}
	return c
}

// OutEntry is one event waiting for, or settled by, delivery.
type OutEntry struct {
	EventID   string         `json:"event_id"`
	SubID     string         `json:"sub_id"`
	GrantID   string         `json:"grant_id"`
	Serial    string         `json:"serial"`
	Type      string         `json:"type"`
	Payload   map[string]any `json:"payload"`
	CreatedAt time.Time      `json:"created_at"`
	NextAt    time.Time      `json:"next_at"`
	Attempts  int            `json:"attempts"`
	Status    string         `json:"status"`
	LastError string         `json:"last_error,omitempty"`
	SentAt    time.Time      `json:"sent_at,omitempty"`
	ApStatus  string         `json:"ap_status,omitempty"` // pending|firing|fired|error|cancelled as AP-MT reports it
	ApCheckAt time.Time      `json:"ap_check_at,omitempty"`
	staged    bool           // not yet persisted: never delivered until a save succeeds
}

// Fallback is the persisted local low-battery fallback state per robot (D1).
type Fallback struct {
	LowSince     time.Time `json:"low_since"`
	Prompts      int       `json:"prompts"`
	LastPromptAt time.Time `json:"last_prompt_at"`
	DockTries    int       `json:"dock_tries"`
	LastDockAt   time.Time `json:"last_dock_at"`
	LastResult   string    `json:"last_result,omitempty"`
	LastResultAt time.Time `json:"last_result_at,omitempty"`
}

type eventsFile struct {
	Subs     []*Subscription      `json:"subs"`
	Outbox   []*OutEntry          `json:"outbox"`
	Fallback map[string]*Fallback `json:"fallback"`
}

type eventStore struct {
	mu   sync.Mutex
	path string
	d    eventsFile
}

func openEventStore(dir string) *eventStore {
	st := &eventStore{path: filepath.Join(dir, "events.json")}
	if b, err := os.ReadFile(st.path); err == nil {
		json.Unmarshal(b, &st.d)
	}
	if st.d.Fallback == nil {
		st.d.Fallback = map[string]*Fallback{}
	}
	return st
}

// saveLocked must be called with st.mu held.
func (st *eventStore) saveLocked() error {
	b, err := json.MarshalIndent(&st.d, "", " ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(st.path), 0o755); err != nil {
		return err
	}
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, st.path); err != nil {
		return err
	}
	for _, e := range st.d.Outbox {
		e.staged = false
	}
	return nil
}

func newID() string {
	b := make([]byte, 5)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (st *eventStore) addSub(s *Subscription) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.d.Subs = append(st.d.Subs, s)
	return st.saveLocked()
}

func (st *eventStore) subs() []*Subscription {
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]*Subscription(nil), st.d.Subs...)
}

func (st *eventStore) sub(id string) *Subscription {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, s := range st.d.Subs {
		if s.ID == id {
			return s
		}
	}
	return nil
}

// activeSerials lists robots that need a monitor: at least one enabled, non-rejected subscription with an event
// that comes from the robot_state stream (a presence-only subscription must never open it, or the local
// low-battery fallback could speak and drive for a subscriber who only asked about reachability).
func (st *eventStore) activeSerials() []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	seen := map[string]bool{}
	for _, s := range st.d.Subs {
		if s.Enabled && s.Rejected == "" && s.needsStream() {
			seen[s.Serial] = true
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// activeFor returns the enabled subscriptions of one robot.
func (st *eventStore) activeFor(serial string) []*Subscription {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []*Subscription
	for _, s := range st.d.Subs {
		if s.Enabled && s.Rejected == "" && s.Serial == serial && s.needsStream() {
			out = append(out, s)
		}
	}
	return out
}

// step runs the detector of every active subscription of the robot under the lock, persists the new
// detector state and enqueues the produced events in one save.
func (st *eventStore) step(serial string, smp Sample, now time.Time) (wantBattery bool, produced []*OutEntry, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, s := range st.d.Subs {
		if !s.Enabled || s.Rejected != "" || s.Serial != serial {
			continue
		}
		evs, want := s.Det.Step(s.cfg(), smp, now)
		wantBattery = wantBattery || want
		for _, ev := range evs {
			s.Counter++
			e := &OutEntry{EventID: fmt.Sprintf("%s-%d", s.ID, s.Counter), SubID: s.ID, GrantID: s.GrantID, Serial: serial,
				Type: ev.Type, CreatedAt: now, NextAt: now, Status: outPending, staged: true, Payload: eventPayload(s, serial, ev, smp)}
			st.d.Outbox = append(st.d.Outbox, e)
			produced = append(produced, e)
		}
	}
	return wantBattery, produced, st.saveLocked()
}

func eventPayload(s *Subscription, serial string, ev Event, smp Sample) map[string]any {
	p := map[string]any{"robot_serial": serial, "event": ev.Type, "observed_at": ev.Observed.UTC().Format(time.RFC3339),
		"subscription": s.Label, "on_charger": smp.OnCharger, "picked_up": smp.PickedUp, "cliff": smp.Cliff}
	if smp.HaveBattery {
		p["battery"] = map[string]any{"level": smp.Level, "volts": round2(smp.Volts), "charging": smp.BattCharge, "on_charger_platform": smp.OnPlatform}
	}
	for k, v := range ev.Detail {
		p[k] = v
	}
	if ev.Type == evLowBattery {
		p["instructions"] = lowBatteryInstructions
	}
	return p
}

// lowBatteryInstructions is fixed here, not chosen by the subscriber (design section 6).
const lowBatteryInstructions = "Read the current battery state first; this event may be stale. If Vector is still low and not on the charger platform, call go_to_charger, then read get_battery and confirm on_charger_platform is true. If it is not confirmed after one retry, tell the operator in this session naming the robot, and do not start any other motion."

func (st *eventStore) due(now time.Time) []*OutEntry {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []*OutEntry
	for _, e := range st.d.Outbox {
		if e.Status == outPending && !e.staged && !e.NextAt.After(now) {
			c := *e
			out = append(out, &c)
		}
	}
	return out
}

// settle records a delivery outcome on the entry with this id (and marks a subscription rejected when the
// grant is gone).
func (st *eventStore) settle(eventID, status, errText string, retryAt time.Time, rejectSub string, now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, e := range st.d.Outbox {
		if e.EventID != eventID {
			continue
		}
		e.Attempts++
		e.LastError = errText
		switch status {
		case outPending:
			e.NextAt = retryAt
		case outSent:
			e.Status, e.SentAt, e.ApStatus, e.LastError = outSent, now, "pending", ""
		default:
			e.Status = status
		}
		if rejectSub != "" {
			for _, s := range st.d.Subs {
				if s.ID == e.SubID {
					s.Rejected = rejectSub
				}
			}
		}
	}
	// trim settled history
	var keep []*OutEntry
	settled := 0
	for i := len(st.d.Outbox) - 1; i >= 0; i-- {
		e := st.d.Outbox[i]
		if e.Status != outPending {
			if settled++; settled > outboxKeep {
				continue
			}
		}
		keep = append([]*OutEntry{e}, keep...)
	}
	st.d.Outbox = keep
	st.saveLocked()
}

func (st *eventStore) setApStatus(eventID, ap string, now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, e := range st.d.Outbox {
		if e.EventID == eventID {
			e.ApStatus, e.ApCheckAt = ap, now
		}
	}
	st.saveLocked()
}

// toCheck lists sent entries whose AP-MT status is not terminal yet.
func (st *eventStore) toCheck(now time.Time) []*OutEntry {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []*OutEntry
	for _, e := range st.d.Outbox {
		if e.Status == outSent && (e.ApStatus == "pending" || e.ApStatus == "firing") &&
			now.Sub(e.SentAt) < wakeTrackFor && now.Sub(e.ApCheckAt) >= 20*time.Second {
			c := *e
			out = append(out, &c)
		}
	}
	return out
}

func (st *eventStore) outbox() []*OutEntry {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]*OutEntry, len(st.d.Outbox))
	for i, e := range st.d.Outbox {
		c := *e
		out[i] = &c
	}
	return out
}

// agentWoken reports whether a low_battery event of this robot reached a session (sent and AP-MT firing/fired)
// after `since`.
func (st *eventStore) agentWoken(serial string, since time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, e := range st.d.Outbox {
		if e.Serial == serial && e.Type == evLowBattery && e.Status == outSent && !e.CreatedAt.Before(since) &&
			(e.ApStatus == "fired" || e.ApStatus == "firing") {
			return true
		}
	}
	return false
}

func (st *eventStore) fallback(serial string) Fallback {
	st.mu.Lock()
	defer st.mu.Unlock()
	if f := st.d.Fallback[serial]; f != nil {
		return *f
	}
	return Fallback{}
}

func (st *eventStore) setFallback(serial string, f Fallback) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.d.Fallback[serial] = &f
	st.saveLocked()
}

func (st *eventStore) disable(id string) *Subscription {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, s := range st.d.Subs {
		if s.ID == id {
			s.Enabled = false
			st.saveLocked()
			return s
		}
	}
	return nil
}

// emitPresence queues one robot_offline / robot_online event for every active subscription of the robot that
// asked for it, in one save (the id counters and the entries together, like step). Presence events are not
// cooldown-gated: the presence monitor owns their rate limit.
func (st *eventStore) emitPresence(serial, typ string, detail map[string]any, now time.Time) ([]*OutEntry, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	var produced []*OutEntry
	keep := len(st.d.Outbox)
	var bumped []*Subscription
	for _, s := range st.d.Subs {
		if !s.Enabled || s.Rejected != "" || s.Serial != serial || !hasEvent(s.Events, typ) {
			continue
		}
		s.Counter++
		bumped = append(bumped, s)
		p := map[string]any{"robot_serial": serial, "event": typ, "observed_at": now.UTC().Format(time.RFC3339), "subscription": s.Label}
		for k, v := range detail {
			p[k] = v
		}
		e := &OutEntry{EventID: fmt.Sprintf("%s-%d", s.ID, s.Counter), SubID: s.ID, GrantID: s.GrantID, Serial: serial,
			Type: typ, CreatedAt: now, NextAt: now, Status: outPending, staged: true, Payload: p}
		st.d.Outbox = append(st.d.Outbox, e)
		produced = append(produced, e)
	}
	if len(produced) == 0 {
		return nil, nil
	}
	if err := st.saveLocked(); err != nil {
		// Nothing was persisted: undo, so a retry does not queue the same alert twice.
		st.d.Outbox = st.d.Outbox[:keep]
		for _, s := range bumped {
			s.Counter--
		}
		return nil, err
	}
	return produced, nil
}

// wantsPresence reports whether any active subscription of the robot asked for this presence event.
func (st *eventStore) wantsPresence(serial, typ string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, s := range st.d.Subs {
		if s.Enabled && s.Rejected == "" && s.Serial == serial && hasEvent(s.Events, typ) {
			return true
		}
	}
	return false
}

func hasEvent(evs []string, t string) bool {
	for _, e := range evs {
		if e == t {
			return true
		}
	}
	return false
}

// needsStream reports whether the subscription has an event detected from the robot_state stream.
func (s *Subscription) needsStream() bool {
	for _, e := range s.Events {
		if e != evRobotOffline && e != evRobotOnline {
			return true
		}
	}
	return false
}
