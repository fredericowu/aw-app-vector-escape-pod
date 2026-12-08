package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

// chunkText splits text into pieces under max runes, preferring sentence/space boundaries.
func chunkText(s string, max int) []string {
	var out []string
	for utf8.RuneCountInString(s) > max {
		r := []rune(s)
		cut := max
		for i := max; i > max/2; i-- {
			if strings.ContainsRune(".!?;,\n ", r[i-1]) {
				cut = i
				break
			}
		}
		out = append(out, strings.TrimSpace(string(r[:cut])))
		s = strings.TrimSpace(string(r[cut:]))
	}
	if s != "" {
		out = append(out, s)
	}
	return out
}

func (c *Conn) checkStatus(what string, st *vectorpb.ResponseStatus) error {
	if st != nil && st.Code != vectorpb.ResponseStatus_RESPONSE_RECEIVED && st.Code != vectorpb.ResponseStatus_OK {
		return fmt.Errorf("%s: robot answered %s", what, st.Code)
	}
	return nil
}

// parseWAV returns mono 16-bit samples at the file's rate.
func parseWAV(b []byte) ([]int16, int, error) {
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, 0, fmt.Errorf("not a WAV file")
	}
	var ch, bits, rate int
	pos := 12
	for pos+8 <= len(b) {
		id, sz := string(b[pos:pos+4]), int(binary.LittleEndian.Uint32(b[pos+4:pos+8]))
		body := pos + 8
		end := body + sz
		if end > len(b) {
			end = len(b)
		}
		switch id {
		case "fmt ":
			if end-body < 16 || binary.LittleEndian.Uint16(b[body:]) != 1 {
				return nil, 0, fmt.Errorf("only PCM WAV is supported")
			}
			ch = int(binary.LittleEndian.Uint16(b[body+2:]))
			rate = int(binary.LittleEndian.Uint32(b[body+4:]))
			bits = int(binary.LittleEndian.Uint16(b[body+14:]))
		case "data":
			if bits != 16 || ch < 1 || rate < 1 {
				return nil, 0, fmt.Errorf("only 16-bit PCM WAV is supported")
			}
			n := (end - body) / (2 * ch)
			out := make([]int16, n)
			for i := 0; i < n; i++ {
				var sum int
				for c := 0; c < ch; c++ {
					sum += int(int16(binary.LittleEndian.Uint16(b[body+(i*ch+c)*2:])))
				}
				out[i] = int16(sum / ch)
			}
			return out, rate, nil
		}
		pos = body + sz + sz%2
	}
	return nil, 0, fmt.Errorf("WAV has no data chunk")
}

func resample(in []int16, from, to int) []int16 {
	if from == to || len(in) == 0 {
		return in
	}
	n := int(float64(len(in)) * float64(to) / float64(from))
	out := make([]int16, n)
	for i := range out {
		p := float64(i) * float64(from) / float64(to)
		j := int(p)
		if j+1 >= len(in) {
			out[i] = in[len(in)-1]
			continue
		}
		fr := p - float64(j)
		out[i] = int16(float64(in[j])*(1-fr) + float64(in[j+1])*fr)
	}
	return out
}

// playPCM8k streams 8 kHz mono samples to the robot's speaker and waits for playback to finish.
// vol is the stream volume 0-100; it does not touch the robot's master volume.
func playPCM8k(ctx context.Context, c *Conn, pcm []int16, vol float64) error {
	buf := new(bytes.Buffer)
	binary.Write(buf, binary.LittleEndian, pcm)
	st, err := c.ExternalAudioStreamPlayback(ctx)
	if err != nil {
		return err
	}
	send := func(r *vectorpb.ExternalAudioStreamRequest) error { return st.Send(r) }
	if err := send(&vectorpb.ExternalAudioStreamRequest{AudioRequestType: &vectorpb.ExternalAudioStreamRequest_AudioStreamPrepare{
		AudioStreamPrepare: &vectorpb.ExternalAudioStreamPrepare{AudioFrameRate: 8000, AudioVolume: uint32(vol)}}}); err != nil {
		return err
	}
	data := buf.Bytes()
	for len(data) > 0 {
		n := 1024
		if len(data) < n {
			n = len(data)
		}
		if err := send(&vectorpb.ExternalAudioStreamRequest{AudioRequestType: &vectorpb.ExternalAudioStreamRequest_AudioStreamChunk{
			AudioStreamChunk: &vectorpb.ExternalAudioStreamChunk{AudioChunkSizeBytes: uint32(n), AudioChunkSamples: data[:n]}}}); err != nil {
			return err
		}
		data = data[n:]
		time.Sleep(time.Duration(n/2) * time.Second / 8000 / 2)
	}
	if err := send(&vectorpb.ExternalAudioStreamRequest{AudioRequestType: &vectorpb.ExternalAudioStreamRequest_AudioStreamComplete{
		AudioStreamComplete: &vectorpb.ExternalAudioStreamComplete{}}}); err != nil {
		return err
	}
	st.CloseSend()
	for {
		m, err := st.Recv()
		if err == io.EOF || m.GetAudioStreamPlaybackComplete() != nil {
			break
		}
		if err != nil {
			return err
		}
		if m.GetAudioStreamPlaybackFailyer() != nil {
			return fmt.Errorf("robot reported audio playback failure")
		}
	}
	return nil
}

func speechTools() []Tool {
	return []Tool{
		{"say_text", "Make Vector speak text aloud in his own voice (text over 600 characters is split and spoken in order). Acquires behavior control for the duration. Example: {\"text\":\"Hello, I am Vector\"}.",
			schema(true, []string{"text"}, map[string]any{"text": str("What to say"), "duration_scalar": num("Speech speed, 0.5 (slow) to 2 (fast), default 1")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				t := args.Str("text")
				if t == "" {
					return nil, fmt.Errorf("text is required")
				}
				ds, err := args.Range("duration_scalar", 1, 0.5, 2)
				if err != nil {
					return nil, err
				}
				parts := chunkText(t, 500)
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					for _, p := range parts {
						resp, err := c.SayText(ctx, &vectorpb.SayTextRequest{Text: p, UseVectorVoice: true, DurationScalar: float32(ds)})
						if err != nil {
							return nil, err
						}
						if err := c.checkStatus("say_text", resp.Status); err != nil {
							return nil, err
						}
					}
					return jsonResult(map[string]any{"ok": true, "chunks": len(parts)}), nil
				})
			}},
		{"play_audio", "Play a WAV on the robot's speaker. Input is base64 of a 16-bit PCM WAV (any rate, mono or stereo); it is resampled to 8 kHz mono. Keep clips short (under ~20 s). Example: {\"wav_base64\":\"UklGR...\",\"volume\":60}.",
			schema(true, []string{"wav_base64"}, map[string]any{"wav_base64": str("Base64 of the WAV file"), "volume": intg("Stream volume 0-100, default 60")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				raw, err := base64.StdEncoding.DecodeString(args.Str("wav_base64"))
				if err != nil {
					return nil, fmt.Errorf("wav_base64 is not valid base64")
				}
				vol, err := args.Range("volume", 60, 0, 100)
				if err != nil {
					return nil, err
				}
				pcm, rate, err := parseWAV(raw)
				if err != nil {
					return nil, err
				}
				pcm = resample(pcm, rate, 8000)
				if len(pcm) > 8000*30 {
					return nil, fmt.Errorf("clip is longer than 30 s")
				}
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					if err := playPCM8k(ctx, c, pcm, vol); err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true, "seconds": float64(len(pcm)) / 8000}), nil
				})
			}},
		{"say_with_voice", "Speak text on the robot in an Edge TTS neural voice of your choice (the robot's own voice stays what say_text uses). Synthesized in the pod, resampled to 8 kHz and played through the robot speaker like play_audio; master volume and settings are not changed. Use list_voices for names. Example: {\"text\":\"Olá, tudo bem?\",\"voice\":\"pt-PT-RaquelNeural\",\"rate\":\"+10%\"}.",
			schema(true, []string{"text"}, map[string]any{
				"text":   str("What to say (long text is split and spoken in order)"),
				"voice":  str("Edge TTS voice short name, default en-US-AriaNeural. Examples: pt-PT-RaquelNeural, pt-PT-DuarteNeural, en-US-AriaNeural"),
				"rate":   str("Speaking rate change, e.g. \"+20%\" or \"-15%\" (default +0%)"),
				"pitch":  str("Pitch change, e.g. \"+5Hz\" or \"-10Hz\" (default +0Hz)"),
				"volume": intg("Stream volume 0-100, default 60"),
			}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				t := strings.TrimSpace(args.Str("text"))
				if t == "" {
					return nil, fmt.Errorf("text is required")
				}
				voice, rate, pitch := args.Str("voice"), args.Str("rate"), args.Str("pitch")
				if voice == "" {
					voice = "en-US-AriaNeural"
				}
				if rate == "" {
					rate = "+0%"
				}
				if pitch == "" {
					pitch = "+0Hz"
				}
				if !voiceRe.MatchString(voice) {
					return nil, fmt.Errorf("voice %q is not a valid Edge TTS voice name (see list_voices)", voice)
				}
				if !rateRe.MatchString(rate) {
					return nil, fmt.Errorf("rate must look like +20%% or -15%%")
				}
				if !pitchRe.MatchString(pitch) {
					return nil, fmt.Errorf("pitch must look like +5Hz or -10Hz")
				}
				vol, err := args.Range("volume", 60, 0, 100)
				if err != nil {
					return nil, err
				}
				parts := chunkText(t, edgeMaxChunk)
				// Synthesize everything first so a TTS failure never leaves the robot half-way through a sentence.
				clips := make([][]int16, 0, len(parts))
				total := 0.0
				for _, p := range parts {
					mp3b, err := edgeSynthesize(ctx, voice, rate, pitch, p)
					if err != nil {
						return nil, err
					}
					pcm, hz, err := decodeMP3(mp3b)
					if err != nil {
						return nil, err
					}
					pcm = resample(pcm, hz, 8000)
					if len(pcm) > 8000*edgeMaxAudioS {
						return nil, fmt.Errorf("a spoken chunk is longer than %d s; shorten the text or speed it up with rate", edgeMaxAudioS)
					}
					total += float64(len(pcm)) / 8000
					clips = append(clips, pcm)
				}
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					for _, pcm := range clips {
						if err := playPCM8k(ctx, c, pcm, vol); err != nil {
							return nil, err
						}
					}
					return jsonResult(map[string]any{"ok": true, "voice": voice, "chunks": len(clips), "seconds": total}), nil
				})
			}},
		{"list_voices", "List Edge TTS voices usable with say_with_voice. Filter by locale prefix and/or a name/gender substring. Example: {\"locale\":\"pt\"} for all Portuguese voices.",
			schema(false, nil, map[string]any{
				"locale": str("Locale prefix, case-insensitive, e.g. pt, pt-PT, en-US"),
				"filter": str("Case-insensitive substring of the voice name or gender, e.g. Raquel or Female"),
			}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				vs, err := edgeVoices(ctx)
				if err != nil {
					return nil, err
				}
				loc, f := strings.ToLower(args.Str("locale")), strings.ToLower(args.Str("filter"))
				out := []map[string]string{}
				for _, v := range vs {
					if loc != "" && !strings.HasPrefix(strings.ToLower(v.Locale), loc) {
						continue
					}
					if f != "" && !strings.Contains(strings.ToLower(v.ShortName+" "+v.Gender), f) {
						continue
					}
					out = append(out, map[string]string{"voice": v.ShortName, "locale": v.Locale, "gender": v.Gender})
				}
				return jsonResult(map[string]any{"count": len(out), "voices": out}), nil
			}},
		{"list_animations", "List the animation names the robot knows (hundreds). Use filter to narrow. Example: {\"filter\":\"happy\"}.",
			schema(true, nil, map[string]any{"filter": str("Case-insensitive substring filter"), "refresh": boolean("Re-read the list from the robot instead of the cache (use after a firmware update)")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
					all, cached, err := a.animations(ctx, c, args.Bool("refresh"))
					if err != nil {
						return nil, err
					}
					f := strings.ToLower(args.Str("filter"))
					names := []string{}
					for _, n := range all {
						if f == "" || strings.Contains(strings.ToLower(n), f) {
							names = append(names, n)
						}
					}
					return jsonResult(map[string]any{"count": len(names), "animations": names, "from_cache": cached}), nil
				})
			}},
		{"play_animation", "Play a named animation (see list_animations). Example: {\"name\":\"anim_greeting_happy_01\"}.",
			schema(true, []string{"name"}, map[string]any{"name": str("Animation name"), "loops": intg("Repeat count, default 1")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if args.Str("name") == "" {
					return nil, fmt.Errorf("name is required")
				}
				loops, err := args.Range("loops", 1, 1, 5)
				if err != nil {
					return nil, err
				}
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					resp, err := c.PlayAnimation(ctx, &vectorpb.PlayAnimationRequest{Animation: &vectorpb.Animation{Name: args.Str("name")}, Loops: uint32(loops)})
					if err != nil {
						return nil, err
					}
					if err := c.checkStatus("play_animation", resp.Status); err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true}), nil
				})
			}},
		{"play_animation_trigger", "Play an animation by trigger name, which picks a suitable variant. Example: {\"name\":\"GreetAfterLongTime\"}.",
			schema(true, []string{"name"}, map[string]any{"name": str("Trigger name"), "loops": intg("Repeat count, default 1")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if args.Str("name") == "" {
					return nil, fmt.Errorf("name is required")
				}
				loops, err := args.Range("loops", 1, 1, 5)
				if err != nil {
					return nil, err
				}
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					resp, err := c.PlayAnimationTrigger(ctx, &vectorpb.PlayAnimationTriggerRequest{AnimationTrigger: &vectorpb.AnimationTrigger{Name: args.Str("name")}, Loops: uint32(loops)})
					if err != nil {
						return nil, err
					}
					if err := c.checkStatus("play_animation_trigger", resp.Status); err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true}), nil
				})
			}},
	}
}

func motionTools() []Tool {
	const maxSpeed = 150
	return []Tool{
		{"drive_wheels", "Drive the wheels at given speeds (mm/s, negative = backward) for a mandatory duration, then stop automatically. Speed capped at 150 mm/s, duration 0.1-10 s. Turn by using different speeds. Example: {\"left_mmps\":80,\"right_mmps\":80,\"duration_s\":1.5}.",
			schema(true, []string{"left_mmps", "right_mmps", "duration_s"}, map[string]any{"left_mmps": num("Left wheel mm/s, -150..150"), "right_mmps": num("Right wheel mm/s, -150..150"), "duration_s": num("Seconds, 0.1-10")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				l, err := args.Range("left_mmps", 0, -maxSpeed, maxSpeed)
				if err != nil {
					return nil, err
				}
				r, err := args.Range("right_mmps", 0, -maxSpeed, maxSpeed)
				if err != nil {
					return nil, err
				}
				if !args.Has("left_mmps") || !args.Has("right_mmps") || !args.Has("duration_s") {
					return nil, fmt.Errorf("left_mmps, right_mmps and duration_s are required")
				}
				d, err := args.Range("duration_s", 0, 0.1, 10)
				if err != nil {
					return nil, err
				}
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					// Always zero the motors, even when the call is cancelled mid-drive.
					defer c.stopMotors()
					if _, err := c.DriveWheels(ctx, &vectorpb.DriveWheelsRequest{LeftWheelMmps: float32(l), RightWheelMmps: float32(r), LeftWheelMmps2: float32(l), RightWheelMmps2: float32(r)}); err != nil {
						return nil, err
					}
					select {
					case <-time.After(time.Duration(d * float64(time.Second))):
					case <-ctx.Done():
					}
					return jsonResult(map[string]any{"ok": true, "stopped": true}), nil
				})
			}},
		{"drive_straight", "Drive a distance in a straight line (negative = backward). Speed capped at 150 mm/s, distance at 1000 mm. Example: {\"distance_mm\":200,\"speed_mmps\":80}.",
			schema(true, []string{"distance_mm"}, map[string]any{"distance_mm": num("-1000..1000"), "speed_mmps": num("1..150, default 80")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if !args.Has("distance_mm") {
					return nil, fmt.Errorf("distance_mm is required")
				}
				d, err := args.Range("distance_mm", 0, -1000, 1000)
				if err != nil {
					return nil, err
				}
				s, err := args.Range("speed_mmps", 80, 1, maxSpeed)
				if err != nil {
					return nil, err
				}
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					defer c.stopMotors()
					resp, err := c.DriveStraight(ctx, &vectorpb.DriveStraightRequest{IdTag: nextIdTag(), SpeedMmps: float32(s), DistMm: float32(d)})
					if err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true, "result": actionResult(resp.Result)}), nil
				})
			}},
		{"turn_in_place", "Turn on the spot by degrees (positive = left/counter-clockwise, negative = right). Example: {\"degrees\":90}.",
			schema(true, []string{"degrees"}, map[string]any{"degrees": num("-360..360"), "speed_deg_per_s": num("10..180, default 90")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if !args.Has("degrees") {
					return nil, fmt.Errorf("degrees is required")
				}
				d, err := args.Range("degrees", 0, -360, 360)
				if err != nil {
					return nil, err
				}
				s, err := args.Range("speed_deg_per_s", 90, 10, 180)
				if err != nil {
					return nil, err
				}
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					defer c.stopMotors()
					resp, err := c.TurnInPlace(ctx, &vectorpb.TurnInPlaceRequest{IdTag: nextIdTag(), AngleRad: float32(d * math.Pi / 180), SpeedRadPerSec: float32(s * math.Pi / 180), AccelRadPerSec2: 10, TolRad: 0.05})
					if err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true, "result": actionResult(resp.Result)}), nil
				})
			}},
		{"set_head_angle", "Tilt the head, -22 (down) to 45 (up) degrees. Example: {\"degrees\":20}.",
			schema(true, []string{"degrees"}, map[string]any{"degrees": num("-22..45")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if !args.Has("degrees") {
					return nil, fmt.Errorf("degrees is required")
				}
				d, err := args.Range("degrees", 0, -22, 45)
				if err != nil {
					return nil, err
				}
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					resp, err := c.SetHeadAngle(ctx, &vectorpb.SetHeadAngleRequest{IdTag: nextIdTag(), AngleRad: float32(d * math.Pi / 180), MaxSpeedRadPerSec: 10, AccelRadPerSec2: 10})
					if err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true, "result": actionResult(resp.Result)}), nil
				})
			}},
		{"set_lift_height", "Move the lift (arm), 32 mm (down) to 92 mm (up). Example: {\"height_mm\":60}.",
			schema(true, []string{"height_mm"}, map[string]any{"height_mm": num("32..92")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if !args.Has("height_mm") {
					return nil, fmt.Errorf("height_mm is required")
				}
				h, err := args.Range("height_mm", 0, 32, 92)
				if err != nil {
					return nil, err
				}
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					resp, err := c.SetLiftHeight(ctx, &vectorpb.SetLiftHeightRequest{IdTag: nextIdTag(), HeightMm: float32(h), MaxSpeedRadPerSec: 10, AccelRadPerSec2: 10})
					if err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true, "result": actionResult(resp.Result)}), nil
				})
			}},
		{"go_to_charger", "Drive back onto the charger. First checks the charger is in view (refuses otherwise unless force=true), gives docking up to 180 s (timeout_s 30..240), stops the motors on any failure and confirms the robot ended on the charger platform. Returns at once if he is already on it. Example: {}.",
			schema(true, nil, map[string]any{"timeout_s": num("Dock deadline in seconds, 30..240, default 180"), "force": boolean("Skip the charger-in-view check and try anyway")}),
			goToCharger},
		{"step_and_look", "Move a small step and/or turn, then take a photo (turn first, then drive). Refused when the battery is low and not charging, or when Vector is picked up/held/at a cliff. The head angle is re-sent before every look. Example: {\"turn_degrees\":30,\"distance_mm\":100}.",
			schema(true, nil, map[string]any{"distance_mm": num("-300..300, default 0"), "turn_degrees": num("-180..180 (positive = left), default 0"), "speed_mmps": num("1..100, default 60"),
				"head_angle_deg": num("-22..45, default 10"), "settle_ms": intg("Wait before the photo, 0..3000, default 500"),
				"leave_charger": boolean("Drive off the charger first when he is on it"), "high_resolution": boolean("Request the full-size frame")}),
			stepAndLook},
		{"leave_charger", "Drive off the charger. Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					defer c.stopMotors()
					st, err := c.DriveOffCharger(ctx, &vectorpb.DriveOffChargerRequest{})
					if err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true, "result": st.Result.String()}), nil
				})
			}},
		{"stop", "Emergency stop: zero all motors and release behavior control so Vector returns to normal behavior. Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				return a.withControl(ctx, args, func(ctx context.Context, c *Conn) (*Result, error) {
					if _, err := c.StopAllMotors(ctx, &vectorpb.StopAllMotorsRequest{}); err != nil {
						return nil, err
					}
					return jsonResult(map[string]any{"ok": true, "stopped": true, "control": "released"}), nil
				})
			}},
		{"trigger_intent", "Trigger a wire-pod/Vector cloud intent by name, as if the robot had heard it. Example: {\"intent\":\"intent_system_sleep\"}.",
			schema(true, []string{"intent"}, map[string]any{"intent": str("Intent name, e.g. intent_system_sleep, intent_system_charger")}),
			func(ctx context.Context, a *App, args Args) (*Result, error) {
				if args.Str("intent") == "" {
					return nil, fmt.Errorf("intent is required")
				}
				if _, err := a.sdk(ctx, "cloud_intent", args, "intent", args.Str("intent")); err != nil {
					return nil, err
				}
				return jsonResult(map[string]any{"ok": true, "intent": args.Str("intent")}), nil
			}},
		{"trigger_wake_word", "Fake a button press so the robot starts listening, via the robot's own console port 8889. ONLY works on dev/OSKR robots; production robots refuse. Example: {}.",
			schema(true, nil, nil), func(ctx context.Context, a *App, args Args) (*Result, error) {
				r, err := a.pick(args.Str("serial"))
				if err != nil {
					return nil, err
				}
				u := "http://" + r.IP + ":8889/consolevarset?" + url.Values{"key": {"FakeButtonPressType"}, "value": {"singlePressDetected"}}.Encode()
				req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
				resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
				if err != nil {
					return nil, fmt.Errorf("robot console on %s:8889 unreachable (only dev/OSKR robots expose it): %v", r.IP, err)
				}
				resp.Body.Close()
				return jsonResult(map[string]any{"ok": resp.StatusCode < 300, "http": resp.StatusCode}), nil
			}},
	}
}

func actionResult(r *vectorpb.ActionResult) string {
	if r == nil {
		return "unknown"
	}
	return r.Code.String()
}
