package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

// The robot's ListAnimations RPC returns hundreds of names and regularly answers "ListAnimations request
// timed out" (its own gateway deadline) while every other RPC works. The list only changes with the firmware,
// so it is cached in memory and persisted under StateDir, fetched with retries, and warmed in the background.

const (
	listAnimAttempts = 3
	listAnimTimeout  = 15 * time.Second
	listAnimMinLeft  = 12 * time.Second // do not start an attempt with less than this left on the tool deadline
)

func (a *App) animCachePath(serial string) string {
	return a.statePath("animations-" + serial + ".json")
}

// cachedAnimations returns the cached list for a robot (memory, then disk).
func (a *App) cachedAnimations(serial string) []string {
	a.animMu.Lock()
	defer a.animMu.Unlock()
	if n := a.animMem[serial]; len(n) > 0 {
		return n
	}
	b, err := os.ReadFile(a.animCachePath(serial))
	if err != nil {
		return nil
	}
	var n []string
	if json.Unmarshal(b, &n) != nil || len(n) == 0 {
		return nil
	}
	a.animMem[serial] = n
	return n
}

func (a *App) storeAnimations(serial string, names []string) {
	a.animMu.Lock()
	a.animMem[serial] = names
	a.animMu.Unlock()
	if err := os.MkdirAll(a.StateDir, 0o755); err != nil {
		return
	}
	if b, err := json.Marshal(names); err == nil {
		tmp, err := os.CreateTemp(a.StateDir, "animations-*.tmp")
		if err != nil {
			return
		}
		defer os.Remove(tmp.Name())
		_, werr := tmp.Write(b)
		cerr := tmp.Close()
		if werr == nil && cerr == nil {
			os.Rename(tmp.Name(), a.animCachePath(serial))
		}
	}
}

// fetchAnimations asks the robot for its animation list, retrying the slow RPC, and caches the result.
func (a *App) fetchAnimations(ctx context.Context, c *Conn) ([]string, error) {
	var last error
	for i := 0; i < listAnimAttempts; i++ {
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < listAnimMinLeft {
			break
		}
		actx, cancel := context.WithTimeout(ctx, listAnimTimeout)
		resp, err := c.ListAnimations(actx, &vectorpb.ListAnimationsRequest{})
		cancel()
		if err == nil {
			names := make([]string, 0, len(resp.AnimationNames))
			for _, n := range resp.AnimationNames {
				names = append(names, n.Name)
			}
			if len(names) > 0 {
				a.storeAnimations(c.Robot.Esn, names)
				return names, nil
			}
			last = fmt.Errorf("robot returned an empty animation list")
		} else {
			last = err
		}
		if ctx.Err() != nil {
			break
		}
		time.Sleep(time.Second)
	}
	if last == nil {
		last = fmt.Errorf("not enough time left to ask the robot")
	}
	return nil, last
}

// animations returns the robot's animation names. cached=true only when served straight from the cache with no robot call;
// when a live lookup was attempted (even if it failed and an older list is returned) cached=false.
// refresh=true bypasses the cache and returns the live error instead of falling back.
func (a *App) animations(ctx context.Context, c *Conn, refresh bool) (names []string, cached bool, err error) {
	if !refresh {
		if n := a.cachedAnimations(c.Robot.Esn); n != nil {
			return n, true, nil
		}
	}
	n, err := a.fetchAnimations(ctx, c)
	if err != nil {
		err = fmt.Errorf("the robot did not return its animation list after %d tries (%v); it is cached once one succeeds, so retry in a minute", listAnimAttempts, err)
		if refresh {
			return nil, false, err // an explicit refresh must not silently answer with the old list
		}
		if old := a.cachedAnimations(c.Robot.Esn); old != nil {
			return old, false, nil // cached=false: a live lookup was attempted, callers must re-check safety
		}
		return nil, false, err
	}
	return n, false, nil
}

// warmAnimations fills the cache in the background so the first trick after a restart does not pay for the slow RPC.
func (a *App) warmAnimations(ctx context.Context, every time.Duration) {
	for {
		if rs, err := a.robots(); err == nil {
			done := true
			for _, r := range rs {
				if a.cachedAnimations(r.Esn) != nil {
					continue
				}
				done = false
				wctx, cancel := context.WithTimeout(ctx, 60*time.Second)
				if c, err := a.dial(wctx, r.Esn); err == nil {
					if _, err := a.fetchAnimations(wctx, c); err != nil {
						log.Printf("animation warm-up for %s: %v", r.Esn, err)
					}
					c.Close()
				}
				cancel()
			}
			if done {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}
