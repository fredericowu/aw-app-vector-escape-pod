package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

// Behavior kinds: how a catalog entry is executed.
const (
	kindIntent = "intent" // a robot-side behavior started through wire-pod's cloud_intent (same path as trigger_intent)
	kindAnim   = "anim"   // an animation resolved on the robot by name fragment
	kindAction = "action" // a direct SDK action RPC
)

// Risk levels. Anything above "safe" needs confirm=true and is refused when the robot is picked up or at a cliff.
const (
	riskSafe    = "safe"    // in-place or no motion
	riskMotion  = "motion"  // moves the body in place (flips, wheelies of its own animation)
	riskDriving = "driving" // drives across the surface; can leave a table
)

// Behavior is one catalog entry.
type Behavior struct {
	Name     string
	Kind     string
	Target   string   // intent name, or SDK action id
	Anim     []string // animation name fragments tried in order (kindAnim)
	Risk     string
	What     string
	Needs    string
	Aliases  []string
	Category string
}

// behaviorCatalog is the set of things Vector can do on request. The intent names are the robot's own
// (vic-engine) intents; the robot silently ignores one that its firmware does not know, which is why
// do_behavior reports what it sent rather than claiming the behavior ran.
var behaviorCatalog = []Behavior{
	{Name: "backflip", Kind: kindAnim, Anim: al("backflip,flip"), Risk: riskMotion, Category: "trick",
		What:  "A flip-style trick animation (picks the first animation on this robot whose name contains backflip, then flip).",
		Needs: "On a flat surface with room around him; not on a table edge. Fails with a clear message when the firmware has no such animation.", Aliases: al("back_flip,flip")},
	{Name: "dance", Kind: kindIntent, Target: "intent_imperative_dance", Risk: riskMotion, Category: "trick",
		What: "Vector dances to music.", Needs: "Flat surface, room to wiggle.", Aliases: al("danca,dançar")},
	{Name: "pounce", Kind: kindAnim, Anim: al("pounce"), Risk: riskMotion, Category: "trick",
		What: "A pounce animation.", Needs: "Flat surface."},
	{Name: "celebrate", Kind: kindAnim, Anim: al("celebrate,victory,win"), Risk: riskSafe, Category: "trick",
		What: "A happy celebration animation.", Needs: "Nothing."},
	{Name: "sneeze", Kind: kindAnim, Anim: al("sneeze"), Risk: riskSafe, Category: "trick",
		What: "A sneeze animation.", Needs: "Nothing."},
	{Name: "happy", Kind: kindAnim, Anim: al("greeting_happy,reacttoface_happy,eyepose_happy,excited"), Risk: riskSafe, Category: "emotion",
		What: "A happy reaction animation.", Needs: "Nothing; picks the first matching animation this robot has (list_animations to choose another)."},
	{Name: "excited", Kind: kindAnim, Anim: al("excited,amazing,celebrate"), Risk: riskSafe, Category: "emotion",
		What: "An excited reaction animation.", Needs: "Nothing; picks the first matching animation this robot has (list_animations to choose another)."},
	{Name: "sad", Kind: kindAnim, Anim: al("sad,unhappy,disappointed"), Risk: riskSafe, Category: "emotion",
		What: "A sad reaction animation.", Needs: "Nothing; picks the first matching animation this robot has (list_animations to choose another)."},
	{Name: "angry", Kind: kindAnim, Anim: al("angry,frustrated,furious"), Risk: riskSafe, Category: "emotion",
		What: "An angry reaction animation.", Needs: "Nothing; picks the first matching animation this robot has (list_animations to choose another)."},
	{Name: "scared", Kind: kindAnim, Anim: al("scared,fear,afraid"), Risk: riskSafe, Category: "emotion",
		What: "A scared reaction animation.", Needs: "Nothing; picks the first matching animation this robot has (list_animations to choose another)."},
	{Name: "surprised", Kind: kindAnim, Anim: al("surprise,shocked,startled"), Risk: riskSafe, Category: "emotion",
		What: "A surprised reaction animation.", Needs: "Nothing; picks the first matching animation this robot has (list_animations to choose another)."},
	{Name: "love", Kind: kindAnim, Anim: al("iloveyou,love,petting_blissful"), Risk: riskSafe, Category: "emotion",
		What: "A loving reaction animation.", Needs: "Nothing; picks the first matching animation this robot has (list_animations to choose another)."},
	{Name: "curious", Kind: kindAnim, Anim: al("curious,lookinplace,interested"), Risk: riskSafe, Category: "emotion",
		What: "A curious look-around animation.", Needs: "Nothing; picks the first matching animation this robot has (list_animations to choose another)."},
	{Name: "sleepy", Kind: kindAnim, Anim: al("sleepy,tired,gotosleep"), Risk: riskSafe, Category: "emotion",
		What: "A sleepy yawn-style animation.", Needs: "Nothing; picks the first matching animation this robot has (list_animations to choose another)."},
	{Name: "laugh", Kind: kindAnim, Anim: al("laugh,giggle,happy"), Risk: riskSafe, Category: "emotion",
		What: "A laugh animation.", Needs: "Nothing; picks the first matching animation this robot has (list_animations to choose another)."},
	{Name: "fist_bump", Kind: kindIntent, Target: "intent_play_fistbump", Risk: riskMotion, Category: "game",
		What: "Vector lifts his arm for a fist bump; hold your fist against the lift.", Needs: "A person in front of him.", Aliases: al("fistbump,fist bump,bump")},
	{Name: "blackjack", Kind: kindIntent, Target: "intent_play_blackjack", Risk: riskSafe, Category: "game",
		What: "Starts a game of blackjack with Vector on his face; the player answers by moving a hand/touch.", Needs: "A person in front of him. Use stop_behavior to end the game.", Aliases: al("black_jack,21")},
	{Name: "play_game", Kind: kindIntent, Target: "intent_play_anygame", Risk: riskSafe, Category: "game",
		What: "Lets Vector pick any game he wants to play.", Needs: "A person in front of him; some games need the cube.", Aliases: al("any_game,game,play")},
	{Name: "wheelie", Kind: kindAction, Target: "pop_a_wheelie", Risk: riskDriving, Category: "cube",
		What: "Drives to the cube and pops a wheelie against it (SDK PopAWheelie).", Needs: "The cube visible to Vector, flat floor, no cliffs near the cube.", Aliases: al("pop_a_wheelie,popawheelie,pop_wheelie")},
	{Name: "wheelie_game", Kind: kindIntent, Target: "intent_play_popawheelie", Risk: riskDriving, Category: "cube",
		What: "The on-robot pop-a-wheelie behavior (same as saying it aloud).", Needs: "The cube nearby, flat floor."},
	{Name: "roll_cube", Kind: kindAction, Target: "roll_block", Risk: riskDriving, Category: "cube",
		What: "Rolls the cube it can see (SDK RollBlock).", Needs: "The cube visible and on the floor.", Aliases: al("roll_block,roll_the_cube,roll")},
	{Name: "roll_cube_game", Kind: kindIntent, Target: "intent_play_rollcube", Risk: riskDriving, Category: "cube",
		What: "The on-robot roll-the-cube behavior.", Needs: "The cube nearby, flat floor."},
	{Name: "pickup_cube", Kind: kindAction, Target: "pickup_object", Risk: riskDriving, Category: "cube",
		What: "Picks up the cube it can see (SDK PickupObject).", Needs: "The cube visible and on the floor.", Aliases: al("pick_up_cube,pickup,pick_up")},
	{Name: "place_cube", Kind: kindAction, Target: "place_object", Risk: riskMotion, Category: "cube",
		What: "Puts the carried cube down here (SDK PlaceObjectOnGroundHere).", Needs: "Vector is carrying the cube.", Aliases: al("put_down_cube,drop_cube")},
	{Name: "go_to_charger", Kind: kindAction, Target: "dock", Risk: riskDriving, Category: "charger",
		What: "Drives onto the charger.", Needs: "The charger in view; can take up to a minute.", Aliases: al("charger,dock,go_home,go_charge")},
	{Name: "leave_charger", Kind: kindAction, Target: "undock", Risk: riskDriving, Category: "charger",
		What: "Drives off the charger.", Needs: "He is on the charger.", Aliases: al("undock,get_off_charger")},
	{Name: "explore", Kind: kindIntent, Target: "intent_explore_start", Risk: riskDriving, Category: "explore",
		What: "Lets Vector wander and explore the room on his own.", Needs: "Supervise: he can reach a table edge; stop_behavior ends it.", Aliases: al("wander,explore_room")},
	{Name: "look_around", Kind: kindAction, Target: "look_around", Risk: riskMotion, Category: "explore",
		What: "Looks around in place (SDK LookAroundInPlace).", Needs: "Nothing.", Aliases: al("look")},
	{Name: "come_here", Kind: kindIntent, Target: "intent_imperative_come", Risk: riskDriving, Category: "explore",
		What: "Vector drives toward the person who called.", Needs: "A face in view; supervise on a table.", Aliases: al("come")},
	{Name: "sleep", Kind: kindIntent, Target: "intent_system_sleep", Risk: riskSafe, Category: "system",
		What: "Puts Vector to sleep.", Needs: "Nothing.", Aliases: al("go_to_sleep")},
	{Name: "take_a_photo", Kind: kindIntent, Target: "intent_photo_take_extend", Risk: riskSafe, Category: "system",
		What: "Vector takes a photo and stores it on the robot (use take_photo to see a frame right away).", Needs: "Nothing.", Aliases: al("selfie")},
}

// animAvailability reports whether an animation behavior can run on a robot, from the cached animation list only
// (no robot call). "unknown" when no list is cached, so an unreachable or never-queried robot keeps the behavior
// advertised as before; "unavailable" only when a cached list has no matching animation.
func animAvailability(b Behavior, names []string, pickErr error) map[string]any {
	if pickErr != nil {
		return map[string]any{"availability": "unknown", "availability_note": "no robot selected: " + pickErr.Error()}
	}
	if names == nil {
		return map[string]any{"availability": "unknown", "availability_note": "no cached animation list for this robot; list_animations or a first do_behavior fills it"}
	}
	if an, ok := resolveAnim(names, b.Anim); ok {
		return map[string]any{"availability": "available", "animation": an}
	}
	return map[string]any{"availability": "unavailable",
		"availability_note": fmt.Sprintf("none of the %d cached animations matches %v; the cache can predate a firmware update, so list_animations {refresh:true} before concluding the firmware lacks it (do_behavior also refreshes once before refusing)", len(names), b.Anim)}
}

func al(csv string) []string { return strings.Split(csv, ",") }

func normBehavior(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.NewReplacer(" ", "_", "-", "_").Replace(s)
}

// findBehavior resolves a name or alias.
func findBehavior(name string) (Behavior, bool) {
	n := normBehavior(name)
	for _, b := range behaviorCatalog {
		if normBehavior(b.Name) == n {
			return b, true
		}
		for _, al := range b.Aliases {
			if normBehavior(al) == n {
				return b, true
			}
		}
	}
	return Behavior{}, false
}

// resolveAnim picks the first animation whose name contains one of the fragments (in fragment order).
func resolveAnim(names []string, fragments []string) (string, bool) {
	for _, f := range fragments {
		var hits []string
		for _, n := range names {
			if strings.Contains(strings.ToLower(n), f) {
				hits = append(hits, n)
			}
		}
		if len(hits) > 0 {
			sort.Strings(hits)
			return hits[0], true
		}
	}
	return "", false
}

// safetyGate refuses a non-safe behavior when the robot is lifted or at a cliff. It reads one robot_state.
func safetyGate(ctx context.Context, c *Conn, b Behavior) error {
	rs, err := robotState(ctx, c)
	if err != nil {
		return fmt.Errorf("cannot read the robot state, so %s is not started: %v", b.Name, err)
	}
	f := statusBits(rs.Status)
	if f["picked_up"] || f["being_held"] {
		return fmt.Errorf("%s refused: Vector is picked up or held; put him on the floor first", b.Name)
	}
	if f["cliff_detected"] && b.Risk == riskDriving {
		return fmt.Errorf("%s refused: his cliff sensor sees an edge; move him away from the edge first", b.Name)
	}
	if b.Name == "leave_charger" && !f["on_charger"] {
		return fmt.Errorf("leave_charger refused: Vector is not on the charger")
	}
	return nil
}

func behaviorTools() []Tool {
	return []Tool{
		{"list_behaviors", "List what Vector can do on request: emotions (happy, sad, angry, scared, love...), tricks (backflip, dance), games (blackjack, fist bump, any game), cube actions (wheelie, roll, pick up), charger, explore. Each entry has name, kind, risk (safe|motion|driving), prerequisites and aliases. Animation-based entries carry availability (available|unavailable|unknown) from the robot's cached animation list: unavailable means the cached list has no matching animation (refresh with list_animations refresh=true if the firmware may have changed). Optional category/filter; with check=true also reports whether the robot is ready now (on charger, picked up, cliff). Example: {\"category\":\"game\"}.",
			schema(true, nil, map[string]any{"category": enum("Limit to one category", "emotion", "trick", "game", "cube", "charger", "explore", "system"), "filter": str("Case-insensitive substring of name or description"), "check": boolean("Also read the robot's current readiness (needs the robot online)")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				f := strings.ToLower(args.Str("filter"))
				cat := args.Str("category")
				var out []map[string]any
				var anims []string // cached list of the target robot, nil when unknown
				r, pickErr := a.pick(args.Str("serial"))
				if pickErr == nil {
					anims = a.cachedAnimations(r.Esn)
				}
				for _, b := range behaviorCatalog {
					if cat != "" && b.Category != cat {
						continue
					}
					if f != "" && !strings.Contains(strings.ToLower(b.Name+" "+b.What), f) {
						continue
					}
					e := map[string]any{"name": b.Name, "category": b.Category, "kind": b.Kind, "risk": b.Risk,
						"what": b.What, "needs": b.Needs, "aliases": b.Aliases, "needs_confirm": b.Risk != riskSafe}
					if b.Kind == kindAnim {
						for k, v := range animAvailability(b, anims, pickErr) {
							e[k] = v
						}
					}
					out = append(out, e)
				}
				res := map[string]any{"count": len(out), "behaviors": out,
					"how": "do_behavior {name, confirm:true for motion/driving}; stop_behavior ends a running one"}
				if args.Bool("check") {
					ready, err := a.withConn(ctx, args, func(c *Conn) (*Result, error) {
						rs, err := robotState(ctx, c)
						if err != nil {
							return nil, err
						}
						return jsonResult(statusBits(rs.Status)), nil
					})
					if err != nil {
						res["ready"] = map[string]any{"error": err.Error()}
					} else {
						res["ready"] = ready.Content[0].Text
					}
				}
				return jsonResult(res), nil
			}},
		{"do_behavior", "Make Vector do one named behavior from list_behaviors: emotions (happy, sad, angry, scared, surprised, love, curious, sleepy, laugh), backflip, dance, fist_bump, blackjack, play_game, wheelie, roll_cube, pickup_cube, place_cube, go_to_charger, leave_charger, explore, look_around and more. Behaviors with risk motion/driving need confirm=true and are refused when Vector is picked up or (driving) at a cliff. Intent behaviors (games, dance, explore) start on the robot and keep running until stop_behavior. Example: {\"name\":\"fist_bump\",\"confirm\":true}.",
			schema(true, []string{"name"}, map[string]any{"name": str("Behavior name or alias, see list_behaviors"), "confirm": boolean("Required for motion/driving behaviors: you checked Vector is on a safe flat surface")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				b, ok := findBehavior(args.Str("name"))
				if !ok {
					return nil, fmt.Errorf("unknown behavior %q; call list_behaviors for the names", args.Str("name"))
				}
				if b.Risk != riskSafe && !args.Bool("confirm") {
					return nil, fmt.Errorf("%s moves Vector (%s risk); pass confirm=true after checking he is on a safe flat surface. Needs: %s", b.Name, b.Risk, b.Needs)
				}
				if b.Kind == kindIntent {
					// Gate on the robot state first, then hand the intent to wire-pod like trigger_intent does.
					if b.Risk != riskSafe {
						if _, err := a.withConn(ctx, args, func(c *Conn) (*Result, error) { return nil, safetyGate(ctx, c, b) }); err != nil {
							return nil, err
						}
					}
					if _, err := a.sdk(ctx, "cloud_intent", args, "intent", b.Target); err != nil {
						return nil, err
					}
					// wire-pod answers "done" even when its RPC to the robot failed, so delivery is not confirmed.
					return jsonResult(map[string]any{"ok": true, "behavior": b.Name, "sent": "intent " + b.Target, "delivery_confirmed": false,
						"note": "wire-pod accepted the intent but does not report whether the robot received it; check get_status or the robot's reaction. It runs until it ends or stop_behavior. The robot ignores intents its firmware lacks."}), nil
				}
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					if b.Risk != riskSafe || b.Kind == kindAction {
						if err := safetyGate(ctx, c, b); err != nil {
							return nil, err
						}
					}
					defer c.stopMotors()
					switch b.Kind {
					case kindAnim:
						names, cached, err := a.animations(ctx, c, false)
						if err != nil {
							return nil, fmt.Errorf("%s: %v", b.Name, err)
						}
						an, ok := resolveAnim(names, b.Anim)
						live := !cached
						if !ok && cached {
							live = true
							// the cached list may predate a firmware update: refresh once before giving up
							if fresh, _, ferr := a.animations(ctx, c, true); ferr == nil {
								an, ok = resolveAnim(fresh, b.Anim)
							}
						}
						if !ok {
							return nil, fmt.Errorf("%s: this robot has no animation matching %v; try list_animations with a filter", b.Name, b.Anim)
						}
						if live && b.Risk != riskSafe {
							// the lookup spent seconds on the robot: re-check he was not picked up meanwhile
							if err := safetyGate(ctx, c, b); err != nil {
								return nil, err
							}
						}
						pr, err := c.PlayAnimation(ctx, &vectorpb.PlayAnimationRequest{Animation: &vectorpb.Animation{Name: an}, Loops: 1})
						if err != nil {
							return nil, err
						}
						if err := c.checkStatus(b.Name, pr.Status); err != nil {
							return nil, err
						}
						done := pr.Result == vectorpb.BehaviorResults_BEHAVIOR_COMPLETE_STATE
						return jsonResult(map[string]any{"ok": done, "behavior": b.Name, "animation": an, "result": pr.Result.String()}), nil
					default:
						res, ok, err := runAction(ctx, c, b)
						if err != nil {
							return nil, err
						}
						return jsonResult(map[string]any{"ok": ok, "behavior": b.Name, "result": res}), nil
					}
				})
			}},
		{"stop_behavior", "Stop whatever Vector is doing: zero the motors and take then release behavior control, which interrupts a running game, trick or explore and returns him to normal behavior. Use after blackjack, explore, dance or when anything looks risky. Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					resp, err := c.StopAllMotors(ctx, &vectorpb.StopAllMotorsRequest{})
					if err != nil {
						return nil, err
					}
					if err := c.checkStatus("stop_behavior", resp.Status); err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true, "stopped": true, "control": "released"}), nil
				})
			}},
		{"cube_control", "Control Vector's cube: connect, disconnect, flash its lights, or report the connection. Needs the cube charged and nearby. Example: {\"action\":\"connect\"}.",
			schema(true, []string{"action"}, map[string]any{"action": enum("What to do", "connect", "disconnect", "flash_lights")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				act := args.Str("action")
				if act != "connect" && act != "disconnect" && act != "flash_lights" {
					return nil, fmt.Errorf("action must be connect, disconnect or flash_lights")
				}
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					switch act {
					case "connect":
						r, err := c.ConnectCube(ctx, &vectorpb.ConnectCubeRequest{})
						if err != nil {
							return nil, err
						}
						return jsonResult(map[string]any{"ok": r.Success, "object_id": r.ObjectId, "factory_id": r.FactoryId}), nil
					case "disconnect":
						if _, err := c.DisconnectCube(ctx, &vectorpb.DisconnectCubeRequest{}); err != nil {
							return nil, err
						}
					default:
						if _, err := c.FlashCubeLights(ctx, &vectorpb.FlashCubeLightsRequest{}); err != nil {
							return nil, err
						}
					}
					return jsonResult(map[string]any{"ok": true, "action": act}), nil
				})
			}},
	}
}

// runAction runs one SDK action RPC and returns its result code name and whether it succeeded.
func runAction(ctx context.Context, c *Conn, b Behavior) (string, bool, error) {
	act := func(r *vectorpb.ActionResult) (string, bool, error) {
		return actionResult(r), r != nil && r.Code == vectorpb.ActionResult_ACTION_RESULT_SUCCESS, nil
	}
	beh := func(r vectorpb.BehaviorResults) (string, bool, error) {
		return r.String(), r == vectorpb.BehaviorResults_BEHAVIOR_COMPLETE_STATE, nil
	}
	switch b.Target {
	case "pop_a_wheelie":
		r, err := c.PopAWheelie(ctx, &vectorpb.PopAWheelieRequest{IdTag: nextIdTag(), ObjectId: -1, NumRetries: 1})
		if err != nil {
			return "", false, err
		}
		return act(r.Result)
	case "roll_block":
		r, err := c.RollBlock(ctx, &vectorpb.RollBlockRequest{})
		if err != nil {
			return "", false, err
		}
		return beh(r.Result)
	case "pickup_object":
		r, err := c.PickupObject(ctx, &vectorpb.PickupObjectRequest{IdTag: nextIdTag(), ObjectId: -1, NumRetries: 1})
		if err != nil {
			return "", false, err
		}
		return act(r.Result)
	case "place_object":
		r, err := c.PlaceObjectOnGroundHere(ctx, &vectorpb.PlaceObjectOnGroundHereRequest{IdTag: nextIdTag(), NumRetries: 1})
		if err != nil {
			return "", false, err
		}
		return act(r.Result)
	case "dock":
		r, err := c.DriveOnCharger(ctx, &vectorpb.DriveOnChargerRequest{})
		if err != nil {
			return "", false, err
		}
		return beh(r.Result)
	case "undock":
		r, err := c.DriveOffCharger(ctx, &vectorpb.DriveOffChargerRequest{})
		if err != nil {
			return "", false, err
		}
		return beh(r.Result)
	case "look_around":
		r, err := c.LookAroundInPlace(ctx, &vectorpb.LookAroundInPlaceRequest{})
		if err != nil {
			return "", false, err
		}
		return beh(r.Result)
	}
	return "", false, fmt.Errorf("behavior %s has no action %q", b.Name, b.Target)
}
