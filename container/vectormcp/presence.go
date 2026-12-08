package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

// Presence log and offline alert (reconnect watchdog). Vector sometimes drops off wifi for hours and never
// rejoins until rebooted; the pod cannot fix the robot's wifi client, but it can make the drop visible.
// Every presenceEvery the pod probes each paired robot with a plain TCP connect to its SDK port (never a
// gRPC call, never any motion), logs up/down transitions to <state>/presence.json (last presenceKeep), and
// raises one robot_offline event once a robot has been down longer than the threshold (and robot_online on
// recovery) through the existing event-subscription outbox. It never rewrites the robot_ip config: while a
// robot is down it only scans the /24 for a robot whose certificate names its serial and reports the
// candidate address in the alert.

const (
	evRobotOffline = "robot_offline"
	evRobotOnline  = "robot_online"

	presenceEvery          = 30 * time.Second
	presenceDialTimeout    = 3 * time.Second
	presenceKeep           = 200
	presenceDownAfterFails = 2                // consecutive failed probes before a robot counts as down (flap guard)
	presenceHeardFresh     = 90 * time.Second // a robot_state frame this recent proves he is up without a probe
	defaultOfflineAfter    = 5 * time.Minute
	defaultRealertEvery    = 60 * time.Minute
)

// offlineInstructions is fixed here, not chosen by the subscriber (same rule as lowBatteryInstructions).
const offlineInstructions = "Vector is unreachable on the network and the pod cannot fix his wifi. Do not try to drive or speak to him. Tell the operator in this session naming the robot and how long he has been offline: power-cycle him (lift him off the charger and put him back, or hold the back button) and check the wifi. If candidate_ip is present, a robot answering to this serial was found there: the operator can set the app's robot_ip config to it. Never change any config yourself."

// PresenceBattery is the last battery reading seen while the robot was reachable.
type PresenceBattery struct {
	Level string    `json:"level"`
	Volts float64   `json:"volts"`
	At    time.Time `json:"at"`
}

// Presence is the persisted per-robot state.
type Presence struct {
	Serial           string           `json:"serial"`
	IP               string           `json:"ip"`
	Known            bool             `json:"known"`
	Up               bool             `json:"up"`
	Fails            int              `json:"fails,omitempty"`
	FailSince        time.Time        `json:"fail_since,omitempty"`
	LastSeen         time.Time        `json:"last_seen,omitempty"`
	DownSince        time.Time        `json:"down_since,omitempty"`
	Battery          *PresenceBattery `json:"battery,omitempty"`
	OfflineAlertedAt time.Time        `json:"offline_alerted_at,omitempty"` // last robot_offline raised, kept across episodes (flap guard)
	EpisodeAlerted   bool             `json:"episode_alerted,omitempty"`    // robot_offline raised for the current outage
	Candidate        string           `json:"candidate_ip,omitempty"`
	CandidateAt      time.Time        `json:"candidate_at,omitempty"`
}

// Transition is one line of the presence log.
type Transition struct {
	At       time.Time        `json:"at"`
	Serial   string           `json:"serial"`
	State    string           `json:"state"` // up | down
	IP       string           `json:"ip"`
	OfflineS int              `json:"offline_s,omitempty"` // up: how long the outage lasted
	Battery  *PresenceBattery `json:"battery_at_last_sighting,omitempty"`
}

type presenceFile struct {
	Robots      map[string]*Presence `json:"robots"`
	Transitions []*Transition        `json:"transitions"`
}

type presenceStore struct {
	mu   sync.Mutex
	path string
	d    presenceFile
}

func openPresenceStore(dir string) *presenceStore {
	st := &presenceStore{path: filepath.Join(dir, "presence.json")}
	if b, err := os.ReadFile(st.path); err == nil {
		json.Unmarshal(b, &st.d)
	}
	if st.d.Robots == nil {
		st.d.Robots = map[string]*Presence{}
	}
	return st
}

func (st *presenceStore) saveLocked() error {
	if n := len(st.d.Transitions); n > presenceKeep {
		st.d.Transitions = append([]*Transition(nil), st.d.Transitions[n-presenceKeep:]...)
	}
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
	return os.Rename(tmp, st.path)
}

// observation is what one probe changed.
type observation struct {
	Trans     *Transition
	Recovered bool          // went from down to up
	Alerted   bool          // robot_offline had been raised for the outage that just ended
	DownFor   time.Duration // length of that outage
	DownSince time.Time
}

// observe records one probe result. A robot needs presenceDownAfterFails failed probes in a row to count as
// down, so one dropped packet never makes a transition. A robot first seen down is logged down at once.
func (st *presenceStore) observe(serial, ip string, up bool, batt *PresenceBattery, now time.Time) (observation, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	p := st.d.Robots[serial]
	if p == nil {
		p = &Presence{Serial: serial}
		st.d.Robots[serial] = p
	}
	p.IP = ip
	var o observation
	switch {
	case up:
		p.Fails, p.FailSince = 0, time.Time{}
		p.LastSeen = now
		if batt != nil {
			b := *batt
			p.Battery = &b
		}
		if !p.Known || !p.Up {
			t := &Transition{At: now, Serial: serial, State: "up", IP: ip}
			if p.Known && !p.DownSince.IsZero() {
				o.Recovered, o.Alerted, o.DownSince = true, p.EpisodeAlerted, p.DownSince
				o.DownFor = now.Sub(p.DownSince)
				t.OfflineS = int(o.DownFor.Seconds())
			}
			p.Known, p.Up = true, true
			p.DownSince, p.EpisodeAlerted = time.Time{}, false
			p.Candidate, p.CandidateAt = "", time.Time{}
			o.Trans = t
		}
	case !p.Known:
		p.Known, p.Up, p.Fails, p.FailSince, p.DownSince = true, false, 1, now, now
		o.Trans = &Transition{At: now, Serial: serial, State: "down", IP: ip, Battery: p.Battery}
	case p.Up:
		if p.Fails == 0 {
			p.FailSince = now
		}
		if p.Fails++; p.Fails >= presenceDownAfterFails {
			p.Up, p.DownSince = false, p.FailSince
			o.Trans = &Transition{At: now, Serial: serial, State: "down", IP: ip, Battery: p.Battery}
		}
	}
	if o.Trans != nil {
		st.d.Transitions = append(st.d.Transitions, o.Trans)
	}
	return o, st.saveLocked()
}

// alertDue reports whether robot_offline should be raised now: down longer than the threshold, and no
// robot_offline raised for this robot within the re-alert gap (the gap also spans outages, so a robot that
// flaps cannot spam).
func (st *presenceStore) alertDue(serial string, now time.Time, after, every time.Duration) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	p := st.d.Robots[serial]
	if p == nil || !p.Known || p.Up || now.Sub(p.DownSince) < after {
		return false
	}
	return p.OfflineAlertedAt.IsZero() || now.Sub(p.OfflineAlertedAt) >= every
}

func (st *presenceStore) markAlerted(serial string, now time.Time) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if p := st.d.Robots[serial]; p != nil {
		p.OfflineAlertedAt, p.EpisodeAlerted = now, true
	}
	return st.saveLocked()
}

func (st *presenceStore) setCandidate(serial, ip string, now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if p := st.d.Robots[serial]; p != nil {
		p.Candidate, p.CandidateAt = ip, now
		st.saveLocked()
	}
}

func (st *presenceStore) robot(serial string) (Presence, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if p := st.d.Robots[serial]; p != nil {
		return *p, true
	}
	return Presence{}, false
}

// transitions returns the last n transitions (of one robot when serial is set), oldest first.
func (st *presenceStore) transitions(serial string, n int) []*Transition {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []*Transition
	for _, t := range st.d.Transitions {
		if serial == "" || t.Serial == serial {
			c := *t
			out = append(out, &c)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// ---- runtime ----

type presenceRT struct {
	a     *App
	st    *presenceStore
	now   func() time.Time
	every time.Duration
	probe func(ctx context.Context, ip, port string) bool
	// verify proves the thing answering on the port is THIS robot: on a bridged install with no robot_ip the
	// recorded address can be the pod itself, which listens on 443 whether or not the robot is on.
	verify func(ctx context.Context, serial string) bool
	scan   func(ctx context.Context, ip, port string, names ...string) string
	mu     sync.Mutex
	heard  map[string]time.Time
}

func newPresenceRT(a *App) *presenceRT {
	return &presenceRT{a: a, st: openPresenceStore(a.StateDir), now: time.Now, every: presenceEvery,
		probe: tcpProbe, verify: a.robotAnswers, scan: scanForRobot, heard: map[string]time.Time{}}
}

func (p *presenceRT) enabled() bool {
	v := strings.ToLower(env("VECTORMCP_PRESENCE", "on"))
	return !(v == "off" || v == "0" || v == "false")
}

func minutesEnv(k string, def time.Duration) time.Duration {
	if n, err := strconv.Atoi(env(k, "")); err == nil && n > 0 {
		return time.Duration(n) * time.Minute
	}
	return def
}

func offlineAfter() time.Duration {
	return minutesEnv("VECTORMCP_OFFLINE_ALERT_MIN", defaultOfflineAfter)
}
func realertEvery() time.Duration {
	return minutesEnv("VECTORMCP_OFFLINE_REALERT_MIN", defaultRealertEvery)
}

// noteSeen is called by the event monitor for every robot_state frame it receives.
func (p *presenceRT) noteSeen(serial string, at time.Time) {
	p.mu.Lock()
	p.heard[serial] = at
	p.mu.Unlock()
}

func (p *presenceRT) heardRecently(serial string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.heard[serial]
	return ok && now.Sub(t) <= presenceHeardFresh
}

func (p *presenceRT) start(ctx context.Context) {
	go func() {
		t := time.NewTicker(p.every)
		defer t.Stop()
		for {
			if p.enabled() {
				p.tick(ctx)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// tick probes every paired robot once.
func (p *presenceRT) tick(ctx context.Context) {
	rs, err := p.a.robots()
	if err != nil {
		return // nothing paired yet: nothing to watch
	}
	for _, r := range rs {
		p.check(ctx, r)
	}
}

func (p *presenceRT) check(ctx context.Context, r Robot) {
	now := p.now()
	up := p.heardRecently(r.Esn, now)
	if !up {
		pctx, cancel := context.WithTimeout(ctx, presenceDialTimeout+time.Second)
		up = p.probe(pctx, r.IP, p.a.RobotPort)
		cancel()
		if up && p.verify != nil {
			vctx, vcancel := context.WithTimeout(ctx, 10*time.Second)
			up = p.verify(vctx, r.Esn)
			vcancel()
		}
	}
	var batt *PresenceBattery
	if up {
		batt = p.a.battery.peek(r.Esn)
	}
	o, err := p.st.observe(r.Esn, r.IP, up, batt, now)
	if err != nil {
		log.Printf("presence: cannot persist: %v", err)
	}
	if o.Recovered && o.Alerted {
		detail := map[string]any{"robot_ip": r.IP, "down_since": o.DownSince.UTC().Format(time.RFC3339), "offline_seconds": int(o.DownFor.Seconds()),
			"instructions": "Vector is reachable again. Read get_status before acting; this event may be stale."}
		if _, err := p.a.events.st.emitPresence(r.Esn, evRobotOnline, detail, now); err != nil {
			log.Printf("presence: cannot queue %s: %v", evRobotOnline, err)
		}
	}
	if up || !p.st.alertDue(r.Esn, now, offlineAfter(), realertEvery()) {
		return
	}
	// With nobody subscribed there is nothing to queue: leave the alert window open so the first session that
	// subscribes during this outage is told on the next probe, not up to an hour later.
	if !p.a.events.st.wantsPresence(r.Esn, evRobotOffline) {
		return
	}
	// About to alert: look for the robot at another address first, so the alert can name a candidate.
	cand := ""
	if p.scan != nil {
		sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		cand = p.scan(sctx, r.IP, p.a.RobotPort, r.Esn, r.Name)
		cancel()
	}
	if cand == r.IP {
		cand = ""
	}
	p.st.setCandidate(r.Esn, cand, now)
	cur, _ := p.st.robot(r.Esn)
	detail := map[string]any{"robot_ip": r.IP, "down_since": cur.DownSince.UTC().Format(time.RFC3339), "offline_seconds": int(now.Sub(cur.DownSince).Seconds()),
		"instructions": offlineInstructions}
	if !cur.LastSeen.IsZero() {
		detail["last_seen"] = cur.LastSeen.UTC().Format(time.RFC3339)
	}
	if cur.Battery != nil {
		detail["battery_at_last_sighting"] = cur.Battery
	}
	if cand != "" {
		detail["candidate_ip"] = cand
	}
	// Queue first, then record: a crash in between repeats the alert once instead of losing it.
	queued, err := p.a.events.st.emitPresence(r.Esn, evRobotOffline, detail, now)
	if err != nil || len(queued) == 0 {
		log.Printf("presence: %s not queued (%v); will retry on the next probe", evRobotOffline, err)
		return // the alert window only advances once an alert is durably queued
	}
	p.st.markAlerted(r.Esn, now)
}

// peek returns the last good battery reading without any robot call.
func (bc *batteryCache) peek(esn string) *PresenceBattery {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if e := bc.last[esn]; e != nil && e.ok {
		return &PresenceBattery{Level: e.level, Volts: round2(e.volts), At: e.at}
	}
	return nil
}

// ---- probe and rediscovery ----

// tcpProbe is a bare TCP connect: no TLS, no gRPC, so it cannot wake, move or speak the robot.
func tcpProbe(ctx context.Context, ip, port string) bool {
	d := net.Dialer{Timeout: presenceDialTimeout}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, port))
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// robotAnswers makes one read-only, authenticated gRPC call (VersionState, the same call get_status uses) with
// the paired robot's own token. wire-pod or any other listener on the port fails it.
func (a *App) robotAnswers(ctx context.Context, serial string) bool {
	c, err := a.dial(ctx, serial)
	if err != nil {
		return false
	}
	defer c.Close()
	_, err = c.VersionState(ctx, &vectorpb.VersionStateRequest{})
	return err == nil
}

// scanForRobot looks through the /24 of the configured address for a host whose SDK-port certificate names
// the robot (its serial or its paired name; Vector's SDK certificate carries the name) and returns its address ("" when none or when the configured address is not a private
// IPv4). Read-only: a TLS handshake, no request is sent.
func scanForRobot(ctx context.Context, ip, port string, names ...string) string {
	base := net.ParseIP(ip).To4()
	if base == nil || !(base.IsPrivate() || base.IsLoopback()) || !anyName(names) {
		return ""
	}
	var (
		mu    sync.Mutex
		found []string
		wg    sync.WaitGroup
		sem   = make(chan struct{}, 64)
	)
	for h := 1; h <= 254; h++ {
		cand := net.IPv4(base[0], base[1], base[2], byte(h)).String()
		if cand == ip {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() == nil && certNamesRobot(ctx, cand, port, names) {
				mu.Lock()
				found = append(found, cand)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(found) == 0 {
		return ""
	}
	// Two hosts that both look like the robot: report none rather than send the operator to the wrong one.
	if len(found) != 1 {
		return ""
	}
	return found[0]
}

func anyName(names []string) bool {
	for _, n := range names {
		if strings.TrimSpace(n) != "" {
			return true
		}
	}
	return false
}

func certNamesRobot(ctx context.Context, ip, port string, names []string) bool {
	d := net.Dialer{Timeout: 600 * time.Millisecond}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, port))
	if err != nil {
		return false
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	tc := tls.Client(c, &tls.Config{InsecureSkipVerify: true})
	if tc.HandshakeContext(ctx) != nil {
		return false
	}
	certs := tc.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return false
	}
	ids := append([]string{certs[0].Subject.CommonName}, certs[0].DNSNames...)
	for i, n := range names {
		n = strings.ToLower(strings.TrimSpace(n))
		if n == "" {
			continue
		}
		for _, id := range ids {
			id = strings.ToLower(strings.TrimSpace(id))
			// names[0] is the serial, distinctive enough to sit inside a longer identity ("Vector-00E00000");
			// the robot name must be the whole identity so "Vector-A1B2-backup" is not "Vector-A1B2".
			if id == n || (i == 0 && strings.Contains(id, n)) {
				return true
			}
		}
	}
	return false
}

// ---- tool and self-check ----

func presenceTools() []Tool {
	return []Tool{
		{"vector_presence", "Is Vector reachable, and for how long has he not been? Read-only history kept by the pod (it probes TCP 443 every 30 s and never moves or speaks to the robot): state up/down, last seen, offline duration, battery at the last sighting, a candidate IP if a robot answering to his serial was found on the /24 while he was down, and the last N up/down transitions. Subscribe to robot_offline / robot_online with subscribe_events to be woken. Example: {\"limit\":10}.",
			schema(true, nil, map[string]any{"limit": intg("How many recent transitions to return, default 20, max 200")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				n, err := args.Range("limit", 20, 1, presenceKeep)
				if err != nil {
					return nil, err
				}
				rs, err := a.robots()
				if err != nil {
					return nil, err
				}
				serial := ""
				if s := args.Str("serial"); s != "" {
					r, err := a.pick(s)
					if err != nil {
						return nil, err
					}
					serial = r.Esn
				}
				return jsonResult(a.presence.summary(rs, serial, int(n))), nil
			}},
	}
}

func (p *presenceRT) summary(rs []Robot, serial string, n int) map[string]any {
	now := p.now()
	var robots []map[string]any
	for _, r := range rs {
		if serial != "" && r.Esn != serial {
			continue
		}
		m := map[string]any{"serial": r.Esn, "robot_ip": r.IP, "state": "unknown"}
		if cur, ok := p.st.robot(r.Esn); ok && cur.Known {
			m["state"] = "down"
			if cur.Up {
				m["state"] = "up"
			}
			if !cur.LastSeen.IsZero() {
				m["last_seen"] = cur.LastSeen.UTC().Format(time.RFC3339)
				m["last_seen_ago_s"] = int(now.Sub(cur.LastSeen).Seconds())
			}
			if !cur.Up {
				m["down_since"] = cur.DownSince.UTC().Format(time.RFC3339)
				m["offline_s"] = int(now.Sub(cur.DownSince).Seconds())
				m["offline_alert_sent"] = cur.EpisodeAlerted
			}
			if cur.Battery != nil {
				m["battery_at_last_sighting"] = cur.Battery
			}
			if cur.Candidate != "" {
				m["candidate_ip"] = cur.Candidate
			}
		}
		robots = append(robots, m)
	}
	return map[string]any{"robots": robots, "transitions": p.st.transitions(serial, n),
		"monitoring": p.enabled(), "probe_every_s": int(p.every.Seconds()),
		"offline_alert_after_min": int(offlineAfter().Minutes()), "realert_every_min": int(realertEvery().Minutes())}
}

// presenceChecks feeds the self-check: a robot that is down reads as a warning with how long and why it matters.
func (a *App) presenceChecks() []Check {
	if a.presence == nil || !a.presence.enabled() {
		return nil
	}
	rs, err := a.robots()
	if err != nil {
		return nil
	}
	var cs []Check
	now := a.presence.now()
	for _, r := range rs {
		cur, ok := a.presence.st.robot(r.Esn)
		switch {
		case !ok || !cur.Known:
			continue
		case cur.Up:
			cs = append(cs, pass("robot_presence", fmt.Sprintf("robot %s reachable (last seen %s ago)", r.Esn, now.Sub(cur.LastSeen).Round(time.Second))))
		default:
			d := fmt.Sprintf("robot %s unreachable for %s", r.Esn, now.Sub(cur.DownSince).Round(time.Second))
			if cur.Candidate != "" {
				d += "; a robot answering to this serial was found at " + cur.Candidate
			}
			cs = append(cs, warn("robot_presence", d, "power-cycle Vector and check his wifi; if his address changed set robot_ip"))
		}
	}
	return cs
}
