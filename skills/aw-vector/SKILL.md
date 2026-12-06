# aw-vector: drive a paired Vector robot

Use the `vector` MCP tools (`aw__vector__<tool>` on the gateway) when asked to make Vector speak, move, look,
show a camera frame, change a setting or administer the wire-pod that runs him. Read this before the first call.

## First calls

1. `pod_health`: is wire-pod up, is a robot paired (`robots_paired`), when was it last heard from.
2. `get_status`: online, firmware, battery, charger. If it fails, `robot_connection_test` says which layer is broken.
   A failure naming `ExternalInterface` means the pod cannot see the robot's real LAN address: set the app's
   `robot_ip` config.
3. A pod with no robot answers `no robot paired with this pod`. Pairing is browser-only (Web Bluetooth in the app
   window); there is no tool for it and none is planned.

## Picking a tool

- Talk: `say_text` (examples: `{"text":"Dinner is ready"}`). Custom voice: `say_with_voice` (`{"text":"Olá","voice":"pt-PT-RaquelNeural"}`, names from `list_voices`; needs the pod to reach Microsoft's Edge TTS service, and the service sometimes needs a retry, which the tool does itself). Sounds: `play_audio` (base64 WAV). Moves: `list_animations`
  then `play_animation`, or `play_animation_trigger`.
- Move: `drive_wheels` (duration is mandatory and capped at 10 s, motors always stop), `drive_straight`, `turn_in_place`,
  `set_head_angle`, `set_lift_height`, `go_to_charger`, `leave_charger`, `stop` (use it first if anything looks wrong).
  Vector can fall off tables: never drive him without reason, and prefer short moves.
- See: `take_photo` returns a real JPEG as an image. `list_photos`/`get_photo` are the robot's own stored photos.
- Settings: `get_settings` returns the whole jdoc; `set_settings` changes several fields at once; `set_volume`, `mute`,
  `unmute`, `set_location`, `set_timezone`, `set_eye_color` are single-purpose. Settings always go through wire-pod and
  are resynced afterwards. Volume is 0-5.
- Voice assistant: `wirepod_*` tools (weather, LLM, speech language, custom intents, logs).

## Safety rules

- Behavior control is exclusive: if the wire-pod web UI holds it, action tools fail with "behavior control not granted".
  Tell the user instead of retrying in a loop.
- Restore what you change. If you test a setting (volume, location), put the previous value back.
- `delete_photo`, `delete_face`, `wirepod_remove_intent` need `confirm=true`. The three destructive tools need a typed
  confirmation (the exact phrase or the serial) and you must have the user's explicit instruction for each:
  `wirepod_restart` (downtime), `wirepod_delete_bot` (unpairs and deletes the session cert, robot must be re-paired from
  the browser), `wirepod_regenerate_certs` (breaks every paired robot). Never call them to "try things out".
- Never print or store weather/LLM keys; they are masked in tool output.
- `trigger_wake_word` only works on dev/OSKR robots.

## Not offered

Bluetooth pairing/activation, factory reset or wipe, host announcer status, uptime/reboot (SSH-only), distance units.
Say so plainly rather than looking for a workaround.
