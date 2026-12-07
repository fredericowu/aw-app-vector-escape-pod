package main

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

type drv struct {
	t   *testing.T
	d   DetState
	c   subCfg
	now time.Time
	seq int
}

func newDrv(t *testing.T, cd time.Duration, thr []Threshold, evs ...string) *drv {
	c := subCfg{Events: map[string]bool{}, Thresholds: thr, Cooldown: cd}
	for _, e := range evs {
		c.Events[e] = true
	}
	return &drv{t: t, c: c, now: t0}
}

// run feeds the same sample once per second for n seconds and returns the event types produced.
func (v *drv) run(s Sample, n int) []string {
	var out []string
	for i := 0; i < n; i++ {
		v.now = v.now.Add(time.Second)
		s.At, s.HaveState = v.now, true
		evs, _ := v.d.Step(v.c, s, v.now)
		for _, e := range evs {
			out = append(out, e.Type)
		}
	}
	return out
}

// batt feeds n NEW battery readings, one per call to Step.
func (v *drv) batt(s Sample, n int) []string {
	var out []string
	for i := 0; i < n; i++ {
		v.now = v.now.Add(15 * time.Second)
		v.seq++
		s.At, s.HaveState, s.HaveBattery, s.BatterySeq, s.BatteryAt = v.now, true, true, v.seq, v.now
		evs, _ := v.d.Step(v.c, s, v.now)
		for _, e := range evs {
			out = append(out, e.Type)
		}
	}
	return out
}

func eq(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

func TestChargerEdgesNeedBaselineAndDebounce(t *testing.T) {
	v := newDrv(t, 10*time.Second, nil, evOnCharger, evOffCharger)
	eq(t, v.run(Sample{OnCharger: true}, 5))  // baseline only, no event at startup
	eq(t, v.run(Sample{OnCharger: false}, 1)) // blip shorter than 2 s
	eq(t, v.run(Sample{OnCharger: true}, 3))
	eq(t, v.run(Sample{OnCharger: false}, 4), evOffCharger)
	eq(t, v.run(Sample{OnCharger: false}, 30)) // no repeat while it stays off
	eq(t, v.run(Sample{OnCharger: true}, 4), evOnCharger)
}

func TestCooldownSuppressesSameEvent(t *testing.T) {
	v := newDrv(t, 60*time.Second, nil, evOffCharger)
	v.run(Sample{OnCharger: true}, 5)
	eq(t, v.run(Sample{OnCharger: false}, 4), evOffCharger)
	v.run(Sample{OnCharger: true}, 4)
	eq(t, v.run(Sample{OnCharger: false}, 4)) // inside 60 s
	v.run(Sample{OnCharger: true}, 70)
	eq(t, v.run(Sample{OnCharger: false}, 4), evOffCharger)
}

func TestPickedUpAndCliffSuppression(t *testing.T) {
	v := newDrv(t, 10*time.Second, nil, evPickedUp, evCliff)
	v.run(Sample{}, 3)
	eq(t, v.run(Sample{PickedUp: true, Cliff: true}, 3), evPickedUp) // cliff while picked up is not an event
	v.run(Sample{}, 20)
	eq(t, v.run(Sample{Cliff: true}, 2), evCliff)
	eq(t, v.run(Sample{Cliff: true}, 20)) // held, no repeat
	v.run(Sample{}, 5)                    // clear 3 s rearms
	eq(t, v.run(Sample{Cliff: true}, 2), evCliff)
}

func TestLowBatteryNeedsTwoSamplesAndRearmsOnlyAfterCharge(t *testing.T) {
	v := newDrv(t, 10*time.Second, nil, evLowBattery)
	low := Sample{Low: true, LowVolts: 3.6, Volts: 3.5, Level: "low"}
	ok := Sample{Volts: 3.9, Level: "nominal", LowVolts: 3.6}
	eq(t, v.batt(ok, 2))
	eq(t, v.batt(low, 1))               // one sample is not enough
	eq(t, v.batt(ok, 1))                // flicker resets the count
	eq(t, v.batt(low, 2), evLowBattery) // two in a row fire
	eq(t, v.batt(low, 10))              // stays low: no repeat
	chg := low
	chg.BattCharge, chg.Low = true, false
	eq(t, v.batt(chg, 2)) // charging rearms
	eq(t, v.batt(low, 2), evLowBattery)
}

func TestLowBatteryAlreadyLowAtSubscribeStillFires(t *testing.T) {
	v := newDrv(t, 10*time.Second, nil, evLowBattery)
	low := Sample{Low: true, LowVolts: 3.6, Volts: 3.4, Level: "low"}
	eq(t, v.batt(low, 2), evLowBattery) // first stable low reading is the situation the agent must hear about
}

func TestBatteryThresholdHysteresis(t *testing.T) {
	thr := []Threshold{{Event: evBatteryBelow, Volts: 3.7}}
	v := newDrv(t, 10*time.Second, thr, evBatteryBelow)
	at := func(volts float64) Sample { return Sample{Volts: volts, Level: "nominal"} }
	eq(t, v.batt(at(3.9), 2))
	eq(t, v.batt(at(3.69), 2), evBatteryBelow)
	eq(t, v.batt(at(3.71), 4)) // inside the 0.05 band: not rearmed
	eq(t, v.batt(at(3.69), 2)) // so no second fire
	eq(t, v.batt(at(3.80), 2)) // beyond band, rearmed
	eq(t, v.batt(at(3.69), 2), evBatteryBelow)
}

func TestHysteresisFloor(t *testing.T) {
	if got := (Threshold{Hysteresis: 0.001}).hyst(); got != minHysteresis {
		t.Fatalf("hyst %v", got)
	}
	if got := (Threshold{}).hyst(); got != defaultHysteresis {
		t.Fatalf("hyst %v", got)
	}
}

func TestChargingFinishedOncePerDock(t *testing.T) {
	v := newDrv(t, 10*time.Second, nil, evChargingStarted, evChargingDone)
	dock := func(chg bool) Sample { return Sample{OnCharger: true, Charging: chg} }
	v.run(dock(false), 8)
	eq(t, v.run(dock(true), 7), evChargingStarted)
	full := Sample{OnCharger: true, Charging: false, Level: "full", Volts: 4.1, OnPlatform: true}
	eq(t, v.run(full, 6)) // charging flag fell, deciding
	got := v.batt(full, 2)
	eq(t, got, evChargingDone)
	eq(t, v.batt(full, 4))
	// flicker: charging comes back and drops again on the same dock must not repeat
	v.run(dock(true), 8)
	eq(t, v.batt(full, 3))
}

func TestChargingNotFinishedWhenUndocked(t *testing.T) {
	v := newDrv(t, 10*time.Second, nil, evChargingStarted, evChargingDone)
	v.run(Sample{OnCharger: true, Charging: true}, 8)
	eq(t, v.run(Sample{OnCharger: false, Level: "nominal"}, 30))
}

func TestUnsubscribedEventsAreNeverEmitted(t *testing.T) {
	v := newDrv(t, 10*time.Second, nil, evPickedUp)
	v.run(Sample{OnCharger: true}, 5)
	eq(t, v.run(Sample{OnCharger: false}, 5))
}
