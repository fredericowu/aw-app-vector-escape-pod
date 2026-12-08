package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

func isJPEG(b []byte) bool { return len(b) > 3 && b[0] == 0xFF && b[1] == 0xD8 }

func imageResult(b []byte, note any) *Result {
	r := jsonResult(note)
	r.Content = append(r.Content, imageContent(b))
	return r
}

func imageContent(b []byte) Content {
	return Content{Type: "image", Data: base64.StdEncoding.EncodeToString(b), MimeType: "image/jpeg"}
}

func perceptionTools() []Tool {
	confirmArg := map[string]any{"confirm": boolean("Must be true; deleting cannot be undone")}
	return []Tool{
		{"take_photo", "Capture a live camera frame and return it as an image (also saved under /images in the pod). Example: {}. Use high_resolution for a bigger frame.",
			schema(true, nil, map[string]any{"high_resolution": boolean("Request the full-size frame")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
					data, enc, saved, err := a.captureFrame(ctx, c, args.Bool("high_resolution"), fmt.Sprintf("vector-%s.jpg", time.Now().UTC().Format("20060102-150405")))
					if err != nil {
						return nil, err
					}
					note := map[string]any{"ok": true, "bytes": len(data), "encoding": enc}
					if saved != "" {
						note["saved"] = saved
					}
					return imageResult(data, note), nil
				})
			}},
		{"camera_burst", "Take several camera frames in a row (default 5, max 10, interval_ms apart) and return them all as images plus the saved paths and the battery. Does not move the robot; use step_and_look to move and look. Example: {\"frames\":5,\"interval_ms\":400}.",
			schema(true, nil, map[string]any{"frames": intg("1..10, default 5"), "interval_ms": intg("Pause between frames, 0..5000, default 400"), "high_resolution": boolean("Request full-size frames (bigger result)")}),
			cameraBurst},
		{"list_photos", "List photos stored on the robot (id and timestamp). Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
					resp, err := c.PhotosInfo(ctx, &vectorpb.PhotosInfoRequest{})
					if err != nil {
						return nil, err
					}
					var out []map[string]any
					for _, p := range resp.PhotoInfos {
						out = append(out, map[string]any{"id": p.PhotoId, "timestamp_utc": p.TimestampUtc})
					}
					return jsonResult(map[string]any{"count": len(out), "photos": out}), nil
				})
			}},
		{"get_photo", "Fetch one stored photo by id (from list_photos) as an image. Example: {\"id\":3}.",
			schema(true, []string{"id"}, map[string]any{"id": intg("Photo id")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				id, err := args.Range("id", -1, 0, 1<<31)
				if err != nil || !args.Has("id") {
					return nil, fmt.Errorf("id is required (from list_photos)")
				}
				return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
					resp, err := c.Photo(ctx, &vectorpb.PhotoRequest{PhotoId: uint32(id)})
					if err != nil {
						return nil, err
					}
					if !isJPEG(resp.Image) {
						return nil, fmt.Errorf("photo %d not available on the robot", int(id))
					}
					return imageResult(resp.Image, map[string]any{"id": int(id), "bytes": len(resp.Image)}), nil
				})
			}},
		{"delete_photo", "Delete a stored photo from the robot. Requires confirm=true. Example: {\"id\":3,\"confirm\":true}.",
			schema(true, []string{"id", "confirm"}, mergeProps(map[string]any{"id": intg("Photo id")}, confirmArg)),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if !args.Bool("confirm") {
					return nil, fmt.Errorf("refused: pass confirm=true to delete photo %v", args["id"])
				}
				id, err := args.Range("id", -1, 0, 1<<31)
				if err != nil || !args.Has("id") {
					return nil, fmt.Errorf("id is required")
				}
				return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
					resp, err := c.DeletePhoto(ctx, &vectorpb.DeletePhotoRequest{PhotoId: uint32(id)})
					if err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": resp.Success}), nil
				})
			}},
		{"list_faces", "List faces the robot has learned (id, name, last seen). Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
					resp, err := c.RequestEnrolledNames(ctx, &vectorpb.RequestEnrolledNamesRequest{})
					if err != nil {
						return nil, err
					}
					var out []map[string]any
					for _, f := range resp.Faces {
						out = append(out, map[string]any{"id": f.FaceId, "name": f.Name, "seconds_since_last_seen": f.SecondsSinceLastSeen})
					}
					return jsonResult(map[string]any{"count": len(out), "faces": out}), nil
				})
			}},
		{"rename_face", "Rename a learned face. Example: {\"face_id\":1,\"old_name\":\"Ana\",\"new_name\":\"Anna\"}.",
			schema(true, []string{"face_id", "old_name", "new_name"}, map[string]any{"face_id": intg("Face id"), "old_name": str("Current name"), "new_name": str("New name")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				id, err := args.Range("face_id", -1, 0, 1<<31)
				if err != nil || !args.Has("face_id") || args.Str("old_name") == "" || args.Str("new_name") == "" {
					return nil, fmt.Errorf("face_id, old_name and new_name are required")
				}
				return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
					if _, err := c.UpdateEnrolledFaceByID(ctx, &vectorpb.UpdateEnrolledFaceByIDRequest{FaceId: int32(id), OldName: args.Str("old_name"), NewName: args.Str("new_name")}); err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true}), nil
				})
			}},
		{"delete_face", "Forget a learned face. Requires confirm=true. Example: {\"face_id\":1,\"confirm\":true}.",
			schema(true, []string{"face_id", "confirm"}, mergeProps(map[string]any{"face_id": intg("Face id")}, confirmArg)),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if !args.Bool("confirm") {
					return nil, fmt.Errorf("refused: pass confirm=true to delete face %v", args["face_id"])
				}
				id, err := args.Range("face_id", -1, 0, 1<<31)
				if err != nil || !args.Has("face_id") {
					return nil, fmt.Errorf("face_id is required")
				}
				return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
					if _, err := c.EraseEnrolledFaceByID(ctx, &vectorpb.EraseEnrolledFaceByIDRequest{FaceId: int32(id)}); err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true}), nil
				})
			}},
		{"enroll_face", "Teach Vector the next face he sees under a name; the person should look at him. Example: {\"name\":\"Ana\"}.",
			schema(true, []string{"name"}, map[string]any{"name": str("Person's name")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if args.Str("name") == "" {
					return nil, fmt.Errorf("name is required")
				}
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					if _, err := c.SetFaceToEnroll(ctx, &vectorpb.SetFaceToEnrollRequest{Name: args.Str("name"), SaveToRobot: true}); err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true, "note": "enrollment armed for the next face he sees"}), nil
				})
			}},
		{"set_mirror_mode", "Show the camera feed on Vector's face (mirror mode) on or off. Example: {\"enable\":true}.",
			schema(true, []string{"enable"}, map[string]any{"enable": boolean("true = on")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if !args.Has("enable") {
					return nil, fmt.Errorf("enable is required")
				}
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					if _, err := c.EnableMirrorMode(ctx, &vectorpb.EnableMirrorModeRequest{Enable: args.Bool("enable")}); err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true, "enable": args.Bool("enable")}), nil
				})
			}},
	}
}

func mergeProps(a, b map[string]any) map[string]any {
	for k, v := range b {
		a[k] = v
	}
	return a
}

// ---- wire-pod admin ----

func (a *App) getJSON(ctx context.Context, path string) (Result, error) {
	b, err := a.wp(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return Result{}, err
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return *text(string(b)), nil
	}
	return *jsonResult(v), nil
}

func getTool(name, desc, path string) Tool {
	return Tool{name, desc, schema(false, nil, nil), func(ctx context.Context, a *App, _ Args) (*Result, error) {
		r, err := a.getJSON(ctx, path)
		return &r, err
	}}
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func adminTools() []Tool {
	intentProps := map[string]any{"name": str("Intent name"), "description": str("What it does"), "utterances": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Phrases that trigger it"},
		"intent": str("Vector intent to fire, e.g. intent_system_sleep"), "paramname": str("Optional intent param name"), "paramvalue": str("Optional intent param value"),
		"exec": str("Optional program to run"), "execargs": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "luascript": str("Optional Lua script")}
	intentBody := func(args Args) map[string]any {
		b := map[string]any{}
		for _, k := range []string{"name", "description", "utterances", "intent", "exec", "execargs", "luascript"} {
			if args.Has(k) {
				b[k] = args[k]
			}
		}
		if args.Has("paramname") || args.Has("paramvalue") {
			b["params"] = map[string]any{"paramname": args.Str("paramname"), "paramvalue": args.Str("paramvalue")}
		}
		return b
	}
	post := func(ctx context.Context, a *App, path string, body any) (*Result, error) {
		b, err := a.wp(ctx, http.MethodPost, path, nil, body)
		if err != nil {
			return nil, err
		}
		return jsonResult(map[string]any{"ok": true, "wirepod": strings.TrimSpace(string(b))}), nil
	}
	return []Tool{
		getTool("wirepod_get_config", "wire-pod's whole API config (STT, weather, knowledge graph) with secret keys masked. Example: {}.", "/api/get_config"),
		getTool("wirepod_get_weather", "Current weather provider config (key masked). Example: {}.", "/api/get_weather_api"),
		{"wirepod_set_weather", "Set the weather provider and API key used for \"what's the weather\" (empty provider disables it). The key is sent to wire-pod only and never echoed back. Example: {\"provider\":\"openweathermap.org\",\"key\":\"<api key>\"}.",
			schema(false, []string{"provider"}, map[string]any{"provider": str("openweathermap.org, weatherapi.com, or empty to disable"), "key": str("Provider API key")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				return post(ctx, a, "/api/set_weather_api", map[string]any{"provider": args.Str("provider"), "key": args.Str("key")})
			}},
		getTool("wirepod_get_knowledge_graph", "Knowledge-graph / LLM endpoint config (key masked). Example: {}.", "/api/get_kg_api"),
		{"wirepod_set_knowledge_graph", "Update knowledge-graph / LLM settings. Pass only the fields to change inside config (provider, key, model, endpoint, id, openai_prompt, save_chat, commands_enable...), merged over the current config. The key is never echoed. Example: {\"config\":{\"provider\":\"openai\",\"model\":\"gpt-4o-mini\",\"key\":\"<api key>\"}}.",
			schema(false, []string{"config"}, map[string]any{"config": map[string]any{"type": "object", "description": "Fields to change"}}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				patch, ok := args["config"].(map[string]any)
				if !ok || len(patch) == 0 {
					return nil, fmt.Errorf("config must be a non-empty object")
				}
				// wire-pod decodes a partial object over its own current config and keeps a masked key
				// only when it matches, so send just the requested fields.
				return post(ctx, a, "/api/set_kg_api", patch)
			}},
		{"wirepod_get_stt", "Speech-to-text service and language, whether an OpenAI key is configured (never the key), for the whisper service the last STT error and success counters, and the spoken-reply (TTS) mode, voice and last engine/error. Example: {}.",
			schema(false, nil, nil),
			func(ctx context.Context, a *App, _ Args) (*Result, error) {
				b, err := a.wp(ctx, http.MethodGet, "/api/get_stt_info", nil, nil)
				if err != nil {
					return nil, err
				}
				out := map[string]any{}
				if json.Unmarshal(b, &out) != nil {
					out = map[string]any{"raw": strings.TrimSpace(string(b))}
				}
				out["openai_key_configured"] = os.Getenv("OPENAI_KEY") != ""
				if sb, err := os.ReadFile(a.statePath("stt-status.json")); err == nil {
					var st any
					if json.Unmarshal(sb, &st) == nil {
						out["whisper_status"] = st
					}
				}
				// Spoken replies: configured mode and voice, and what the pod last used (never the key).
				tts := map[string]any{
					"service":               firstNonEmpty(os.Getenv("AW_TTS_SERVICE"), "unset (wire-pod default)"),
					"voice":                 firstNonEmpty(os.Getenv("AW_TTS_VOICE"), "onyx"),
					"openai_key_configured": os.Getenv("OPENAI_KEY") != "",
				}
				if tb, err := os.ReadFile(a.statePath("tts-status.json")); err == nil {
					var st any
					if json.Unmarshal(tb, &st) == nil {
						tts["status"] = st
					}
				}
				out["tts"] = tts
				return jsonResult(out), nil
			}},
		{"wirepod_set_stt", "Switch the speech-recognition language (vosk downloads the model when missing, poll the reported status; with the whisper service it only sets the language hint sent to OpenAI). The service itself is the app's stt_service setting. Example: {\"language\":\"pt-BR\"}.",
			schema(false, []string{"language"}, map[string]any{"language": str("Language code, e.g. en-US, pt-BR")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if args.Str("language") == "" {
					return nil, fmt.Errorf("language is required")
				}
				r, err := post(ctx, a, "/api/set_stt_info", map[string]any{"language": args.Str("language")})
				if err != nil {
					return nil, err
				}
				if b, err := a.wp(ctx, http.MethodGet, "/api/get_download_status", nil, nil); err == nil {
					r.Content[0].Text += "\ndownload_status: " + strings.TrimSpace(string(b))
				}
				return r, nil
			}},
		getTool("wirepod_list_intents", "List custom intents (numbered; the number is used by edit/remove). Example: {}.", "/api/get_custom_intents_json"),
		{"wirepod_add_intent", "Add a custom voice intent. Example: {\"name\":\"Sleep\",\"description\":\"Go to sleep\",\"utterances\":[\"good night\"],\"intent\":\"intent_system_sleep\"}.",
			schema(false, []string{"name", "description", "utterances", "intent"}, intentProps),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				return post(ctx, a, "/api/add_custom_intent", intentBody(args))
			}},
		{"wirepod_edit_intent", "Edit a custom intent by its list number; only the fields you pass change. Example: {\"number\":1,\"utterances\":[\"good night\",\"sleep now\"]}.",
			schema(false, []string{"number"}, mergeProps(map[string]any{"number": intg("Intent number from wirepod_list_intents (1-based)")}, intentProps)),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				n, err := args.Range("number", 0, 1, 100000)
				if err != nil || !args.Has("number") {
					return nil, fmt.Errorf("number is required")
				}
				b := intentBody(args)
				b["number"] = int(n)
				return post(ctx, a, "/api/edit_custom_intent", b)
			}},
		{"wirepod_remove_intent", "Delete a custom intent by number. Requires confirm=true. Example: {\"number\":2,\"confirm\":true}.",
			schema(false, []string{"number", "confirm"}, map[string]any{"number": intg("Intent number"), "confirm": boolean("Must be true")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if !args.Bool("confirm") {
					return nil, fmt.Errorf("refused: pass confirm=true to remove intent %v", args["number"])
				}
				n, err := args.Range("number", 0, 1, 100000)
				if err != nil || !args.Has("number") {
					return nil, fmt.Errorf("number is required")
				}
				return post(ctx, a, "/api/remove_custom_intent", map[string]any{"number": int(n)})
			}},
		{"wirepod_logs", "Tail wire-pod's log. Example: {\"lines\":50}. Set debug=true for the debug log.",
			schema(false, nil, map[string]any{"lines": intg("How many trailing lines, default 100, max 1000"), "debug": boolean("Debug log instead of the normal log")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				n, err := args.Range("lines", 100, 1, 1000)
				if err != nil {
					return nil, err
				}
				p := "/api/get_logs"
				if args.Bool("debug") {
					p = "/api/get_debug_logs"
				}
				b, err := a.wp(ctx, http.MethodGet, p, nil, nil)
				if err != nil {
					return nil, err
				}
				return text(tail(string(b), int(n))), nil
			}},
		getTool("wirepod_version", "Installed and latest wire-pod version (needs internet; may fail offline). Example: {}.", "/api/get_version_info"),
		{"wirepod_clear_chats", "Clear wire-pod's remembered LLM conversation history (local only: an agent session resumed via the user field is NOT reset). Example: {}.", schema(false, nil, nil),
			func(ctx context.Context, a *App, _ Args) (*Result, error) {
				b, err := a.wp(ctx, http.MethodGet, "/api/delete_chats", nil, nil)
				if err != nil {
					return nil, err
				}
				return jsonResult(map[string]any{"ok": true, "wirepod": strings.TrimSpace(string(b))}), nil
			}},
		{"wirepod_set_bot_name", "Set the display name wire-pod shows for a robot (empty clears it). Example: {\"serial\":\"00e12345\",\"name\":\"Vector\"}.",
			schema(true, []string{"name"}, map[string]any{"name": str("Display name")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				r, err := a.pick(args.Str("serial"))
				if err != nil {
					return nil, err
				}
				b, err := a.wp(ctx, http.MethodPost, "/api-sdk/set_bot_name", url.Values{"serial": {r.Esn}, "name": {args.Str("name")}}, nil)
				if err != nil {
					return nil, err
				}
				return jsonResult(map[string]any{"ok": true, "wirepod": strings.TrimSpace(string(b))}), nil
			}},
		{"wirepod_disconnect_robot", "Drop wire-pod's live SDK connection to the robot (it reconnects on next use; pairing is untouched). Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				if _, err := a.sdk(ctx, "disconnect", args); err != nil {
					return nil, err
				}
				return jsonResult(map[string]any{"ok": true}), nil
			}},
	}
}

// ---- destructive tools: typed confirmation, never a boolean ----

const (
	confirmRestart = "RESTART WIREPOD"
	confirmCerts   = "REGENERATE CERTS"
)

func destructiveTools() []Tool {
	return []Tool{
		{"wirepod_restart", "DESTRUCTIVE-ish: restart the wire-pod process inside the pod (about 10-30 s of downtime, voice commands fail meanwhile; pairing is kept). confirm must be exactly \"" + confirmRestart + "\". Example: {\"confirm\":\"" + confirmRestart + "\"}.",
			schema(false, []string{"confirm"}, map[string]any{"confirm": str("Type exactly: " + confirmRestart)}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if args.Str("confirm") != confirmRestart {
					return nil, fmt.Errorf("refused: confirm must be exactly %q", confirmRestart)
				}
				if err := os.MkdirAll(a.StateDir, 0o755); err != nil {
					return nil, err
				}
				if err := os.WriteFile(a.statePath("restart-wirepod"), []byte(strconv.FormatInt(time.Now().Unix(), 10)), 0o644); err != nil {
					return nil, err
				}
				return jsonResult(map[string]any{"ok": true, "note": "restart requested; the entrypoint relaunches wire-pod within a few seconds. Check pod_health."}), nil
			}},
		{"wirepod_delete_bot", "DESTRUCTIVE: unpair a robot from wire-pod AND remove its session certificate. The robot must be paired again from the browser (Bluetooth). confirm must equal the robot's serial exactly. Example: {\"serial\":\"00e12345\",\"confirm\":\"00e12345\"}.",
			schema(false, []string{"serial", "confirm"}, map[string]any{"serial": str("Serial of the robot to unpair"), "confirm": str("Type the serial again to confirm")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if args.Str("serial") == "" || args.Str("confirm") != args.Str("serial") {
					return nil, fmt.Errorf("refused: serial is required and confirm must equal it exactly")
				}
				b, err := a.wp(ctx, http.MethodPost, "/delete_bot", url.Values{"serial": {args.Str("serial")}}, nil)
				if err != nil {
					return nil, err
				}
				return jsonResult(map[string]any{"ok": true, "wirepod": strings.TrimSpace(string(b))}), nil
			}},
		{"wirepod_regenerate_certs", "DESTRUCTIVE: regenerate wire-pod's server certificates. EVERY paired robot stops trusting this pod and must be re-activated. confirm must be exactly \"" + confirmCerts + "\". Example: {\"confirm\":\"" + confirmCerts + "\"}.",
			schema(false, []string{"confirm"}, map[string]any{"confirm": str("Type exactly: " + confirmCerts)}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if args.Str("confirm") != confirmCerts {
					return nil, fmt.Errorf("refused: confirm must be exactly %q", confirmCerts)
				}
				b, err := a.wp(ctx, http.MethodGet, "/api/generate_certs", nil, nil)
				if err != nil {
					return nil, err
				}
				return jsonResult(map[string]any{"ok": true, "wirepod": strings.TrimSpace(string(b))}), nil
			}},
	}
}

// firstNonEmpty returns v, or def when v is blank.
func firstNonEmpty(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}
