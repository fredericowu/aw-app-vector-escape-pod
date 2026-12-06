package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

func tcpOpen(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 800*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func statusTools() []Tool {
	return []Tool{
		{"pod_health", "Health of the Escape Pod itself (not the robot): is wire-pod answering, which listeners are up (80/443/8084/8080), whether the robot redirect proxy is active, the configured robot IP, and when wire-pod last heard from each robot. Call first when something fails. Example: {}.",
			schema(false, nil, nil), func(ctx context.Context, a *App, _ Args) (*Result, error) {
				out := map[string]any{}
				b, err := a.wp(ctx, "GET", "/api/is_running", nil, nil)
				out["wirepod_running"] = err == nil && strings.TrimSpace(string(b)) == "true"
				if err != nil {
					out["wirepod_error"] = err.Error()
				}
				ls := map[string]bool{}
				for _, p := range []string{"80", "443", "8084", "8080"} {
					ls[p] = tcpOpen("127.0.0.1:" + p)
				}
				out["listeners"] = ls
				out["robotproxy_active"] = tcpOpen("127.0.0.1:" + env("AW_ROBOTPROXY_PORT", "8899"))
				out["robot_ip_config"] = a.RobotIP
				rs, rerr := a.robots()
				out["robots_paired"] = len(rs)
				if rerr != nil {
					out["robots_note"] = rerr.Error()
				}
				if b, err := a.wp(ctx, "GET", "/api-sdk/get_active_bots", nil, nil); err == nil {
					var v any
					if json.Unmarshal(b, &v) == nil {
						out["last_robot_contact"] = v
					}
				}
				return jsonResult(out), nil
			}},
		{"list_robots", "List the robots paired with this pod: serial, name, recorded and effective IP, activation. Example: {}.",
			schema(false, nil, nil), func(ctx context.Context, a *App, _ Args) (*Result, error) {
				rs, err := a.robots()
				if err != nil {
					return nil, err
				}
				var out []map[string]any
				for _, r := range rs {
					out = append(out, map[string]any{"serial": r.Esn, "name": r.Name, "recorded_ip": r.RecordedIP, "effective_ip": r.IP, "activated": r.Activated})
				}
				return jsonResult(out), nil
			}},
		{"robot_connection_test", "Test the path to the robot in three layers: TCP 443, a direct gRPC call, and wire-pod's own connection test. Names the NAT failure explicitly when wire-pod dials the pod itself. Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				r, err := a.pick(args.Str("serial"))
				if err != nil {
					return nil, err
				}
				out := map[string]any{"serial": r.Esn, "address": net.JoinHostPort(r.IP, a.RobotPort)}
				out["tcp"] = tcpOpen(net.JoinHostPort(r.IP, a.RobotPort))
				if c, err := a.dial(ctx, r.Esn); err != nil {
					out["grpc"] = "FAIL: " + err.Error()
				} else {
					v, err := c.VersionState(ctx, &vectorpb.VersionStateRequest{})
					c.Close()
					if err != nil {
						out["grpc"] = "FAIL: " + err.Error()
					} else {
						out["grpc"] = "ok"
						out["os_version"] = v.OsVersion
					}
				}
				if _, err := a.sdk(ctx, "conn_test", args); err != nil {
					msg := err.Error()
					out["wirepod_conn_test"] = "FAIL: " + msg
					if strings.Contains(msg, "ExternalInterface") || strings.Contains(msg, "unknown service") {
						out["diagnosis"] = "wire-pod is dialing the pod itself (NAT/bridge source address). Set the app's robot_ip config to the robot's LAN address so the redirect proxy is used."
					}
				} else {
					out["wirepod_conn_test"] = "ok"
				}
				return jsonResult(out), nil
			}},
		{"get_status", "One-call robot status: online, serial, name, IP, firmware (OS version), battery, charger, picked-up, cliff, touch, head angle, lift height, pose. Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
					out := map[string]any{"online": true, "serial": c.Robot.Esn, "name": c.Robot.Name, "ip": c.Robot.IP}
					if v, err := c.VersionState(ctx, &vectorpb.VersionStateRequest{}); err == nil {
						out["firmware"] = v.OsVersion
						out["engine_build"] = v.EngineBuildId
					}
					if b, err := c.BatteryState(ctx, &vectorpb.BatteryStateRequest{}); err == nil {
						out["battery"] = batteryMap(b)
					}
					if rs, err := robotState(ctx, c); err == nil {
						for k, v := range stateMap(rs) {
							out[k] = v
						}
					} else {
						out["state_error"] = err.Error()
					}
					return jsonResult(out), nil
				})
			}},
		{"get_battery", "Battery level, voltage, charging and on-charger-platform flags. Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
					b, err := c.BatteryState(ctx, &vectorpb.BatteryStateRequest{})
					if err != nil {
						return nil, err
					}
					return jsonResult(batteryMap(b)), nil
				})
			}},
		{"get_sensors", "Sensor state: picked up, held, cliff, touch (raw + touched), proximity distance, motion, wheel speeds, accelerometer, gyro. Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
					rs, err := robotState(ctx, c)
					if err != nil {
						return nil, err
					}
					m := stateMap(rs)
					return jsonResult(map[string]any{"flags": m["flags"], "touch": m["touch"], "proximity": m["proximity"],
						"accel": rs.Accel, "gyro": rs.Gyro,
						"left_wheel_mmps": rs.LeftWheelSpeedMmps, "right_wheel_mmps": rs.RightWheelSpeedMmps}), nil
				})
			}},
		{"get_lifetime_stats", "Lifetime statistics jdoc from the robot (uptime, distance driven, battery cycles...). Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
					resp, err := c.PullJdocs(ctx, &vectorpb.PullJdocsRequest{JdocTypes: []vectorpb.JdocType{vectorpb.JdocType_ROBOT_LIFETIME_STATS}})
					if err != nil {
						return nil, err
					}
					if len(resp.NamedJdocs) == 0 || resp.NamedJdocs[0].Doc == nil {
						return nil, fmt.Errorf("robot returned no lifetime stats")
					}
					var v any
					if json.Unmarshal([]byte(resp.NamedJdocs[0].Doc.JsonDoc), &v) != nil {
						return text(resp.NamedJdocs[0].Doc.JsonDoc), nil
					}
					return jsonResult(v), nil
				})
			}},
	}
}

func batteryMap(b *vectorpb.BatteryStateResponse) map[string]any {
	return map[string]any{"level": b.BatteryLevel.String(), "volts": b.BatteryVolts, "charging": b.IsCharging,
		"on_charger_platform": b.IsOnChargerPlatform, "suggested_charger_sec": b.SuggestedChargerSec}
}

func stateMap(rs *vectorpb.RobotState) map[string]any {
	m := map[string]any{"head_angle_rad": rs.HeadAngleRad, "lift_height_mm": rs.LiftHeightMm, "flags": statusBits(rs.Status)}
	if rs.Pose != nil {
		m["pose"] = map[string]any{"x": rs.Pose.X, "y": rs.Pose.Y, "z": rs.Pose.Z, "angle_rad": rs.PoseAngleRad}
	}
	if rs.TouchData != nil {
		m["touch"] = map[string]any{"raw": rs.TouchData.RawTouchValue, "touched": rs.TouchData.IsBeingTouched}
	}
	if rs.ProxData != nil {
		m["proximity"] = map[string]any{"distance_mm": rs.ProxData.DistanceMm, "found_object": rs.ProxData.FoundObject, "unobstructed": rs.ProxData.Unobstructed}
	}
	f := statusBits(rs.Status)
	m["picked_up"], m["cliff_detected"], m["on_charger"] = f["picked_up"], f["cliff_detected"], f["on_charger"]
	return m
}

// ---- settings ----

var eyePresets = map[string]int{"teal": 0, "tip_over_teal": 0, "orange": 1, "overfit_orange": 1, "yellow": 2, "uncanny_yellow": 2,
	"lime": 3, "non_likely_lime": 3, "blue": 4, "sapphire": 4, "sapphire_serenity": 4, "purple": 5, "false_positive_purple": 5, "green": 6, "matrix_green": 6}

func eyePreset(v string) (string, error) {
	v = strings.ToLower(strings.TrimSpace(v))
	if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 6 {
		return v, nil
	}
	if n, ok := eyePresets[v]; ok {
		return strconv.Itoa(n), nil
	}
	return "", fmt.Errorf("eye_color must be 0-6 or one of teal, orange, yellow, lime, blue, purple, green")
}

func (a *App) statePath(name string) string { return filepath.Join(a.StateDir, name) }

// volumeFile is the remembered pre-mute volume, one file per robot serial.
func (a *App) volumeFile(esn string) string {
	return a.statePath("prev_volume_" + strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, esn))
}

func (a *App) setVolume(ctx context.Context, args Args, level int) (map[string]any, error) {
	return a.writeSettings(ctx, args, map[string]any{"master_volume": level})
}

func settingsTools() []Tool {
	setOne := func(name, desc, prop string, mk func(Args) (map[string]any, error)) Tool {
		return Tool{name, desc, schema(true, []string{prop}, map[string]any{prop: str("New value for " + prop)}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				m, err := mk(args)
				if err != nil {
					return nil, err
				}
				jd, err := a.writeSettings(ctx, args, m)
				if err != nil {
					return nil, err
				}
				return jsonResult(map[string]any{"ok": true, "settings": jd}), nil
			}}
	}
	return []Tool{
		{"get_settings", "The robot's whole RobotSettings jdoc (volume, eye color, location, time zone, clock, units, locale, wake button...), fetched through wire-pod, which also refreshes its jdoc cache. Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				jd, err := a.settingsJdoc(ctx, args)
				if err != nil {
					return nil, err
				}
				return jsonResult(jd), nil
			}},
		{"get_location", "The robot's configured location resolved to coordinates for weather: reads default_location from the robot's settings and geocodes it. Returns {location, name, country, latitude, longitude, time_zone}; pass latitude and longitude to the weather tools. Errors when no location is set (ask the user once, then call set_location). Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				jd, err := a.settingsJdoc(ctx, args)
				if err != nil {
					return nil, err
				}
				loc, _ := jd["default_location"].(string)
				loc = strings.TrimSpace(loc)
				if loc == "" {
					return nil, fmt.Errorf("no default_location is set on this robot; ask the user for the city once, then call set_location")
				}
				g, err := a.geocode(ctx, loc)
				if err != nil {
					return nil, err
				}
				return jsonResult(g), nil
			}},
		{"set_settings", "Change several settings in one call; only the fields you pass change. Fields: master_volume 0-5, eye_color (0-6 or teal/orange/yellow/lime/blue/purple/green), eye_hue+eye_saturation (0-1 floats, custom color), locale (e.g. en-US), default_location (city, e.g. \"Sao Paulo, Brazil\"), time_zone (IANA, e.g. America/Sao_Paulo), clock_24_hour, temp_is_fahrenheit, button_wakeword (hey_vector|alexa). Distance units are not exposed by wire-pod. Each write is followed by a settings resync. Returns the fresh settings. Example: {\"master_volume\":3,\"time_zone\":\"UTC\"}.",
			schema(true, nil, map[string]any{"master_volume": intg("0 (mute) to 5"), "eye_color": str("preset"), "eye_hue": num("custom hue 0-1"), "eye_saturation": num("custom saturation 0-1"),
				"locale": str("locale"), "default_location": str("location"), "time_zone": str("IANA zone"), "clock_24_hour": boolean("24h clock"),
				"temp_is_fahrenheit": boolean("Fahrenheit"), "button_wakeword": enum("wake button", "hey_vector", "alexa")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				// Validate everything first so a bad field never leaves the robot half-changed; the
				// validated fields are then sent in one update.
				m := map[string]any{}
				if args.Has("master_volume") {
					v, err := args.Range("master_volume", 0, 0, 5)
					if err != nil {
						return nil, err
					}
					m["master_volume"] = int(v)
				}
				if args.Has("eye_color") {
					p, err := eyePreset(args.Str("eye_color"))
					if err != nil {
						return nil, err
					}
					n, _ := strconv.Atoi(p)
					m["custom_eye_color"], m["eye_color"] = map[string]any{"enabled": false}, n
				}
				if args.Has("eye_hue") || args.Has("eye_saturation") {
					h, err := args.Range("eye_hue", 0, 0, 1)
					if err != nil {
						return nil, err
					}
					s, err := args.Range("eye_saturation", 1, 0, 1)
					if err != nil {
						return nil, err
					}
					m["custom_eye_color"] = map[string]any{"enabled": true, "hue": h, "saturation": s}
				}
				for _, k := range []string{"locale", "default_location", "time_zone"} {
					if args.Has(k) {
						if args.Str(k) == "" {
							return nil, fmt.Errorf("%s must not be empty", k)
						}
						m[k] = args.Str(k)
					}
				}
				for _, k := range []string{"clock_24_hour", "temp_is_fahrenheit"} {
					if args.Has(k) {
						b, ok := args[k].(bool)
						if !ok {
							return nil, fmt.Errorf("%s must be true or false", k)
						}
						m[k] = b
					}
				}
				if args.Has("button_wakeword") {
					switch args.Str("button_wakeword") {
					case "hey_vector":
						m["button_wakeword"] = 0
					case "alexa":
						m["button_wakeword"] = 1
					default:
						return nil, fmt.Errorf("button_wakeword must be hey_vector or alexa")
					}
				}
				if len(m) == 0 {
					return nil, fmt.Errorf("no setting given; pass at least one field")
				}
				jd, err := a.writeSettings(ctx, args, m)
				if err != nil {
					return nil, err
				}
				applied := make([]string, 0, len(m))
				for k := range m {
					applied = append(applied, k)
				}
				sort.Strings(applied)
				return jsonResult(map[string]any{"ok": true, "applied": applied, "settings": jd}), nil
			}},
		{"set_volume", "Set the robot's master volume, 0 (mute) to 5, then resync settings. Example: {\"level\":3}.",
			schema(true, []string{"level"}, map[string]any{"level": intg("0 (mute) to 5")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				v, err := args.Range("level", 0, 0, 5)
				if err != nil || !args.Has("level") {
					return nil, fmt.Errorf("level is required, an integer 0-5")
				}
				jd, err := a.setVolume(ctx, args, int(v))
				if err != nil {
					return nil, err
				}
				return jsonResult(map[string]any{"ok": true, "master_volume": jd["master_volume"]}), nil
			}},
		{"mute", "Mute the robot (volume 0). The previous level is remembered for unmute. Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				r, err := a.pick(args.Str("serial"))
				if err != nil {
					return nil, err
				}
				args["serial"] = r.Esn
				jd, err := a.settingsJdoc(ctx, args)
				if err != nil {
					return nil, err
				}
				if cur, ok := jd["master_volume"].(float64); ok && cur > 0 {
					if err := os.MkdirAll(a.StateDir, 0o755); err != nil {
						return nil, fmt.Errorf("cannot remember the current volume, not muting: %v", err)
					}
					if err := os.WriteFile(a.volumeFile(r.Esn), []byte(strconv.Itoa(int(cur))), 0o644); err != nil {
						return nil, fmt.Errorf("cannot remember the current volume, not muting: %v", err)
					}
				}
				jd, err = a.setVolume(ctx, args, 0)
				if err != nil {
					return nil, err
				}
				return jsonResult(map[string]any{"ok": true, "master_volume": jd["master_volume"]}), nil
			}},
		{"unmute", "Restore the volume remembered by mute (default 3 when none). Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				r, err := a.pick(args.Str("serial"))
				if err != nil {
					return nil, err
				}
				args["serial"] = r.Esn
				lvl := 3
				if b, err := os.ReadFile(a.volumeFile(r.Esn)); err == nil {
					if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n >= 1 && n <= 5 {
						lvl = n
					}
				}
				jd, err := a.setVolume(ctx, args, lvl)
				if err != nil {
					return nil, err
				}
				return jsonResult(map[string]any{"ok": true, "master_volume": jd["master_volume"]}), nil
			}},
		setOne("set_eye_color", "Set the eye color preset (0-6 or teal, orange, yellow, lime, blue, purple, green). Example: {\"eye_color\":\"purple\"}.", "eye_color",
			func(args Args) (map[string]any, error) {
				p, err := eyePreset(args.Str("eye_color"))
				if err != nil {
					return nil, err
				}
				n, _ := strconv.Atoi(p)
				return map[string]any{"custom_eye_color": map[string]any{"enabled": false}, "eye_color": n}, nil
			}),
		setOne("set_location", "Set the default location used for weather (city, e.g. \"Sao Paulo, Brazil\"). Example: {\"default_location\":\"Berlin, Germany\"}.", "default_location",
			func(args Args) (map[string]any, error) {
				if args.Str("default_location") == "" {
					return nil, fmt.Errorf("default_location is required")
				}
				return map[string]any{"default_location": args.Str("default_location")}, nil
			}),
		setOne("set_timezone", "Set the robot's IANA time zone. Example: {\"time_zone\":\"America/Sao_Paulo\"}.", "time_zone",
			func(args Args) (map[string]any, error) {
				if args.Str("time_zone") == "" {
					return nil, fmt.Errorf("time_zone is required")
				}
				return map[string]any{"time_zone": args.Str("time_zone")}, nil
			}),
	}
}

// geocode resolves "City" or "City, Country/Region" to coordinates with Open-Meteo's keyless geocoder.
func (a *App) geocode(ctx context.Context, loc string) (map[string]any, error) {
	parts := strings.Split(loc, ",")
	name := strings.TrimSpace(parts[0])
	qualifier := ""
	if len(parts) > 1 {
		qualifier = strings.ToLower(strings.TrimSpace(strings.Join(parts[1:], ",")))
	}
	u := a.GeocodeURL + "?count=10&format=json&name=" + url.QueryEscape(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("geocoding %q failed: %v", loc, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("geocoding %q failed: HTTP %d", loc, resp.StatusCode)
	}
	var out struct {
		Results []struct {
			Name        string  `json:"name"`
			Country     string  `json:"country"`
			CountryCode string  `json:"country_code"`
			Admin1      string  `json:"admin1"`
			Latitude    float64 `json:"latitude"`
			Longitude   float64 `json:"longitude"`
			Timezone    string  `json:"timezone"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("geocoding %q: bad response: %v", loc, err)
	}
	for _, r := range out.Results {
		if qualifier != "" && !strings.EqualFold(r.Country, qualifier) && !strings.EqualFold(r.CountryCode, qualifier) && !strings.EqualFold(r.Admin1, qualifier) {
			continue
		}
		return map[string]any{"location": loc, "name": r.Name, "country": r.Country, "latitude": r.Latitude, "longitude": r.Longitude, "time_zone": r.Timezone}, nil
	}
	return nil, fmt.Errorf("could not find coordinates for %q; ask the user for a clearer city, then call set_location", loc)
}
