package main

import (
	"strings"
	"time"
)

// Event detection for subscriptions (card 42f5bf3b, ARCHITECT DESIGN v1 section 5). Everything here is a pure
// function of (persisted state, sample, clock): no robot, no I/O, no goroutines, so every rule (debounce,
// hysteresis, cooldown, rearm) is table-testable. Events are EDGES only.

const (
	evOnCharger       = "on_charger"
	evOffCharger      = "off_charger"
	evChargingStarted = "charging_started"
	evChargingDone    = "charging_finished"
	evPickedUp        = "picked_up"
	evCliff           = "cliff_detected"
	evLowBattery      = "low_battery"
	evBatteryAbove    = "battery_above"
	evBatteryBelow    = "battery_below"
)

var eventTypes = map[string]bool{evOnCharger: true, evOffCharger: true, evChargingStarted: true, evChargingDone: true,
	evPickedUp: true, evCliff: true, evLowBattery: true, evBatteryAbove: true, evBatteryBelow: true,
	evRobotOffline: true, evRobotOnline: true}

const (
	defaultCooldown   = 60 * time.Second
	minCooldown       = 10 * time.Second
	defaultHysteresis = 0.05
	minHysteresis     = 0.02
	confirmSamples    = 2
)

// Threshold is one battery_above / battery_below trigger on volts or on the three-value level.
type Threshold struct {
	Event      string  `json:"event"`               // battery_above | battery_below
	Volts      float64 `json:"volts,omitempty"`     // continuous threshold (0 = use Level)
	Level      string  `json:"level,omitempty"`     // low | nominal | full
	Qualifier  string  `json:"qualifier,omitempty"` // charging | discharging | any
	Hysteresis float64 `json:"hysteresis,omitempty"`
}

// Sample is one observation: the latest robot_state flags plus the latest battery reading.
type Sample struct {
	At        time.Time
	HaveState bool
	OnCharger bool
	Charging  bool // status flag
	PickedUp  bool // picked up or held
	Cliff     bool
	// battery, from BatteryState
	HaveBattery bool
	BatterySeq  int // increments on every NEW battery reading
	BatteryAt   time.Time
	Level       string
	Volts       float64
	BattCharge  bool
	OnPlatform  bool
	Low         bool // the same isLow() decision the motion guard uses
	LowVolts    float64
}

// Event is one detected edge.
type Event struct {
	Type     string
	Observed time.Time
	Detail   map[string]any
}

// deb is a debounced boolean: it only changes after the raw value held for `hold`.
type deb struct {
	Known bool      `json:"known"`
	Value bool      `json:"value"`
	Cand  bool      `json:"cand"`
	Since time.Time `json:"since"`
}

// step reports a change of the stable value. The first stable observation only sets the baseline.
func (d *deb) step(raw bool, now time.Time, hold time.Duration) (changed bool) {
	if d.Known && raw == d.Value {
		d.Cand, d.Since = raw, time.Time{}
		return false
	}
	if d.Since.IsZero() || raw != d.Cand {
		d.Cand, d.Since = raw, now
	}
	if now.Sub(d.Since) < hold {
		return false
	}
	was := d.Known
	d.Value, d.Known, d.Since = d.Cand, true, time.Time{}
	return was
}

type thrState struct {
	Armed   bool `json:"armed"`
	Init    bool `json:"init"`
	Count   int  `json:"count"`    // consecutive samples satisfying the condition (while armed)
	ReCount int  `json:"re_count"` // consecutive samples beyond the hysteresis band (while disarmed)
	LastSeq int  `json:"last_seq"`
}

// DetState is the per-subscription detector state; it is persisted so a restart neither replays nor loses edges.
type DetState struct {
	OnCharger deb `json:"on_charger"`
	Charging  deb `json:"charging"`
	PickedUp  deb `json:"picked_up"`

	CliffArmed    bool      `json:"cliff_armed"`
	CliffInit     bool      `json:"cliff_init"`
	CliffClearAt  time.Time `json:"cliff_clear_at"`
	DoneThisDock  bool      `json:"done_this_dock"`
	PendingFinish time.Time `json:"pending_finish"` // charging fell while docked at this time

	LowArmed   bool `json:"low_armed"`
	LowInit    bool `json:"low_init"`
	LowCount   int  `json:"low_count"`
	LowReCount int  `json:"low_re_count"`
	LowSeq     int  `json:"low_seq"`

	Thr      []thrState           `json:"thr"`
	LastEmit map[string]time.Time `json:"last_emit"`
}

// subCfg is the part of a Subscription the detector needs.
type subCfg struct {
	Events     map[string]bool
	Thresholds []Threshold
	Cooldown   time.Duration
}

func levelRank(l string) int {
	switch strings.ToLower(l) {
	case "low":
		return 0
	case "nominal":
		return 1
	case "full":
		return 2
	}
	return -1
}

func (t Threshold) hyst() float64 {
	if t.Hysteresis <= 0 {
		return defaultHysteresis
	}
	if t.Hysteresis < minHysteresis {
		return minHysteresis
	}
	return t.Hysteresis
}

// holds reports whether the sample satisfies the threshold condition and whether it is beyond the
// hysteresis band on the far side (rearm), and whether the qualifier admits the sample.
func (t Threshold) eval(s Sample) (cond, rearm, applicable bool) {
	switch t.Qualifier {
	case "charging":
		applicable = s.BattCharge
	case "discharging":
		applicable = !s.BattCharge
	default:
		applicable = true
	}
	if t.Volts > 0 {
		if t.Event == evBatteryAbove {
			return s.Volts >= t.Volts, s.Volts < t.Volts-t.hyst(), applicable
		}
		return s.Volts <= t.Volts, s.Volts > t.Volts+t.hyst(), applicable
	}
	lr, tr := levelRank(s.Level), levelRank(t.Level)
	if lr < 0 || tr < 0 {
		return false, false, false
	}
	if t.Event == evBatteryAbove {
		return lr >= tr, lr < tr, applicable
	}
	return lr <= tr, lr > tr, applicable
}

// Step advances the detector by one sample. wantBattery asks the monitor for an immediate battery read
// (a charging edge needs a fresh level before charging_finished can be decided).
func (d *DetState) Step(c subCfg, s Sample, now time.Time) (evs []Event, wantBattery bool) {
	if !s.HaveState {
		return nil, false
	}
	emit := func(typ string, detail map[string]any) {
		if !c.Events[typ] {
			return
		}
		if d.LastEmit == nil {
			d.LastEmit = map[string]time.Time{}
		}
		cd := c.Cooldown
		if cd < minCooldown {
			cd = defaultCooldown
		}
		key := typ
		if v, ok := detail["threshold_key"].(string); ok {
			key = v
			clean := map[string]any{}
			for k, x := range detail {
				if k != "threshold_key" {
					clean[k] = x
				}
			}
			detail = clean
		}
		if last, ok := d.LastEmit[key]; ok && now.Sub(last) < cd {
			return
		}
		d.LastEmit[key] = now
		evs = append(evs, Event{Type: typ, Observed: now, Detail: detail})
	}

	// charger: on/off edge, held 2 s
	if d.OnCharger.step(s.OnCharger, now, 2*time.Second) {
		if d.OnCharger.Value {
			emit(evOnCharger, nil)
		} else {
			emit(evOffCharger, nil)
			d.DoneThisDock, d.PendingFinish = false, time.Time{}
		}
	}
	docked := d.OnCharger.Known && d.OnCharger.Value

	// charging_started: charging while docked, held 5 s; charging_finished decided off the falling edge
	chargingRaw := s.Charging && s.OnCharger
	if d.Charging.step(chargingRaw, now, 5*time.Second) {
		if d.Charging.Value {
			emit(evChargingStarted, nil)
			d.PendingFinish = time.Time{}
		} else if docked && !d.DoneThisDock {
			d.PendingFinish = now
			wantBattery = true
		}
	}
	if !d.PendingFinish.IsZero() {
		switch {
		case !docked || chargingRaw:
			d.PendingFinish = time.Time{} // undocked mid-charge, or charging resumed: not finished
		case now.Sub(d.PendingFinish) >= 10*time.Second:
			if s.HaveBattery && !s.BatteryAt.Before(d.PendingFinish) && strings.EqualFold(s.Level, "full") && s.OnPlatform {
				d.DoneThisDock = true
				emit(evChargingDone, map[string]any{"volts": s.Volts, "level": s.Level})
			}
			d.PendingFinish = time.Time{}
		default:
			wantBattery = wantBattery || !(s.HaveBattery && !s.BatteryAt.Before(d.PendingFinish))
		}
	}

	// picked up: held 1 s
	if d.PickedUp.step(s.PickedUp, now, time.Second) && d.PickedUp.Value {
		emit(evPickedUp, nil)
	}

	// cliff: immediate, suppressed while picked up, rearm after 3 s clear
	if !d.CliffInit {
		d.CliffInit, d.CliffArmed = true, !s.Cliff
	}
	if s.Cliff {
		d.CliffClearAt = time.Time{}
		if d.CliffArmed {
			d.CliffArmed = false
			if !(d.PickedUp.Known && d.PickedUp.Value) && !s.PickedUp {
				emit(evCliff, nil)
			}
		}
	} else {
		if d.CliffClearAt.IsZero() {
			d.CliffClearAt = now
		}
		if now.Sub(d.CliffClearAt) >= 3*time.Second {
			d.CliffArmed = true
		}
	}

	// battery events: one decision per NEW battery reading
	if s.HaveBattery {
		if c.Events[evLowBattery] && s.BatterySeq != d.LowSeq {
			d.LowSeq = s.BatterySeq
			low := s.Low
			cleared := !s.Low && (s.BattCharge || s.LowVolts <= 0 || s.Volts >= s.LowVolts+defaultHysteresis)
			if !d.LowInit {
				d.LowInit, d.LowArmed = true, true // already low at subscribe time is exactly what the agent must hear about
			}
			if d.LowArmed {
				if low {
					d.LowCount++
					if d.LowCount >= confirmSamples {
						d.LowArmed, d.LowCount = false, 0
						emit(evLowBattery, map[string]any{"volts": s.Volts, "level": s.Level, "low_volts": s.LowVolts})
					}
				} else {
					d.LowCount = 0
				}
			} else if s.BattCharge || cleared {
				d.LowReCount++
				if s.BattCharge || d.LowReCount >= confirmSamples {
					d.LowArmed, d.LowReCount, d.LowCount = true, 0, 0
				}
			} else {
				d.LowReCount = 0
			}
		}
		for len(d.Thr) < len(c.Thresholds) {
			d.Thr = append(d.Thr, thrState{})
		}
		for i, t := range c.Thresholds {
			st := &d.Thr[i]
			if st.LastSeq == s.BatterySeq {
				continue
			}
			st.LastSeq = s.BatterySeq
			cond, rearm, ok := t.eval(s)
			if !ok {
				st.Count, st.ReCount = 0, 0
				continue
			}
			if !st.Init {
				st.Init, st.Armed = true, !cond
			}
			if st.Armed {
				if cond {
					st.Count++
					if st.Count >= confirmSamples {
						st.Armed, st.Count = false, 0
						key := t.Event + "#" + string(rune('a'+i))
						emit(t.Event, map[string]any{"threshold_key": key, "threshold": thresholdText(t), "value": map[string]any{"volts": s.Volts, "level": s.Level}})
					}
				} else {
					st.Count = 0
				}
			} else if rearm {
				st.ReCount++
				if st.ReCount >= confirmSamples {
					st.Armed, st.ReCount, st.Count = true, 0, 0
				}
			} else {
				st.ReCount = 0
			}
		}
	}
	return evs, wantBattery
}

func thresholdText(t Threshold) map[string]any {
	m := map[string]any{"event": t.Event, "hysteresis_volts": t.hyst()}
	if t.Volts > 0 {
		m["volts"] = t.Volts
	} else {
		m["level"] = t.Level
	}
	if t.Qualifier != "" {
		m["qualifier"] = t.Qualifier
	}
	return m
}
