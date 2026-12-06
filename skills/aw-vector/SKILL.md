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

## Tool catalog (60 tools, v0.10.0)

Names are bare; on the gateway they appear as `aw__vector__<name>` or `<workspace>__vector__<name>`. Robot tools
act on the one paired robot unless several are paired; then pass `serial` (see Safety). Args in `code` are required unless marked optional.

### Status and pod health
- `pod_health`: pod, not robot. wire-pod up, listeners 80/443/8084/8080, redirect proxy, robot IP, last contact. Call first on any failure.
- `list_robots`: paired robots (serial, name, IP, activation).
- `robot_connection_test`: three-layer path test (TCP 443, gRPC, wire-pod); names the NAT failure explicitly.
- `get_status`: online, serial, firmware, battery, charger, picked-up, cliff, touch, head angle, lift height, pose.
- `get_battery`: level, voltage, charging, on-platform flags.
- `get_sensors`: picked up/held, cliff, touch, proximity, motion, wheel speeds, accelerometer, gyro.
- `get_lifetime_stats`: uptime, distance driven, battery cycles.

### Settings (all go through wire-pod, then resync)
- `get_settings`: the whole RobotSettings jdoc (volume, eye color, location, time zone, clock, units, locale, wake button).
- `set_settings`: several fields at once, only passed ones change: `master_volume` 0-5, `eye_color`, `eye_hue`+`eye_saturation` (0-1), `locale`, `default_location`, `time_zone`, `clock_24_hour`, `temp_is_fahrenheit`, `button_wakeword` (hey_vector|alexa).
- `set_volume`: `level` 0-5.
- `mute` / `unmute`: volume 0 / restore the level `mute` remembered (3 if none).
- `set_eye_color`: `eye_color` preset 0-6 or teal/orange/yellow/lime/blue/purple/green.
- `set_location`: `default_location` city used for weather, e.g. "Berlin, Germany".
- `set_timezone`: `time_zone` IANA name, e.g. America/Sao_Paulo.

### Speech and audio
- `say_text`: speak in Vector's own voice. `text` (over 600 chars is split), optional `duration_scalar` 0.5-2.
- `say_with_voice`: speak in an Edge TTS neural voice. `text`, optional `voice` (default en-US-AriaNeural), `rate` ("+20%"), `pitch` ("+5Hz"). Needs the pod to reach Microsoft's service; retries itself.
- `list_voices`: Edge TTS voices; optional `locale` prefix (pt, pt-PT) and `filter` (name/gender).
- `play_audio`: play a WAV. `wav_base64` (16-bit PCM, under ~20 s), optional `volume` 0-100.

### Motion, animation, behavior
- `list_animations`: animation names; optional `filter` substring (hundreds exist, always filter).
- `play_animation`: `name`, optional `loops`.
- `play_animation_trigger`: `name` (trigger picks a variant, e.g. GreetAfterLongTime), optional `loops`.
- `drive_wheels`: `left_mmps`, `right_mmps` (-150..150), `duration_s` 0.1-10; stops automatically.
- `drive_straight`: `distance_mm` -1000..1000, optional `speed_mmps` 1-150 (default 80).
- `turn_in_place`: `degrees` -360..360 (positive = left), optional `speed_deg_per_s` 10-180.
- `set_head_angle`: `degrees` -22 (down) to 45 (up).
- `set_lift_height`: `height_mm` 32 (down) to 92 (up).
- `go_to_charger`: drive onto the charger (needs it in view, up to a minute). `leave_charger`: drive off.
- `stop`: emergency stop, zero motors, release behavior control.
- `trigger_intent`: `intent`, as if the robot heard it (e.g. intent_system_sleep).
- `trigger_wake_word`: fake a button press; dev/OSKR robots only.

### Camera, photos, faces
- `take_photo`: live camera frame as an image; optional `high_resolution`.
- `list_photos`: stored photos (id, timestamp). `get_photo`: `id` returned as an image.
- `delete_photo`: `id`, `confirm=true`.
- `list_faces`: learned faces (id, name, last seen). `rename_face`: `face_id`, `old_name`, `new_name`.
- `delete_face`: `face_id`, `confirm=true`. `enroll_face`: `name`; the person must look at Vector.
- `set_mirror_mode`: `enable` true/false, shows the camera feed on his face.

### wire-pod admin, read-only
- `wirepod_get_config`: whole API config, keys masked. `wirepod_get_weather`, `wirepod_get_knowledge_graph`, `wirepod_get_stt`: one section each.
- `wirepod_list_intents`: custom intents, numbered (the number is used by edit/remove).
- `wirepod_version`: installed vs latest (needs internet).
- `wirepod_logs`: tail the log; optional `lines` (default 100, max 1000), `debug`.

### wire-pod admin, changes
- `wirepod_set_weather`: `provider` (openweathermap.org, weatherapi.com, or empty to disable), optional `key`.
- `wirepod_set_knowledge_graph`: `config` object with only the fields to change (provider, key, model, endpoint, ...).
- `wirepod_set_stt`: `language` (en-US, pt-BR). With vosk it may download a model (poll the status); with the whisper service it only sets the language hint. The service and OpenAI key are app settings (`stt_service`, `openai_api_key`), not tool arguments.
- `wirepod_get_stt`: service, language, `openai_key_configured`, and for whisper the last STT error and counters (never the key).
- `wirepod_add_intent`: `name`, `description`, `utterances[]`, `intent`. `wirepod_edit_intent`: `number` + fields to change.
- `wirepod_remove_intent`: `number`, `confirm=true`.
- `wirepod_clear_chats`: forget the LLM conversation history.
- `wirepod_set_bot_name`: `name` (empty clears), display name only.
- `wirepod_disconnect_robot`: drop the live SDK connection; it reconnects on next use, pairing untouched.

### Destructive (typed confirmation, explicit user instruction each time)
- `wirepod_restart`: `confirm` exactly `RESTART WIREPOD`. 10-30 s of downtime.
- `wirepod_delete_bot`: `serial` and `confirm` equal to the serial. Unpairs and deletes the session cert; re-pairing needs the browser.
- `wirepod_regenerate_certs`: `confirm` exactly `REGENERATE CERTS`. Every paired robot stops trusting the pod.

## Safety rules

- Behavior control is exclusive: if the wire-pod web UI holds it, action tools fail with "behavior control not granted".
  Tell the user instead of retrying in a loop.
- Restore what you change. If you test a setting (volume, location), put the previous value back.
- `delete_photo`, `delete_face`, `wirepod_remove_intent` need `confirm=true`. The three destructive tools need a typed
  confirmation (the exact phrase or the serial) and you must have the user's explicit instruction for each:
  `wirepod_restart` (downtime), `wirepod_delete_bot` (unpairs and deletes the session cert, robot must be re-paired from
  the browser), `wirepod_regenerate_certs` (breaks every paired robot). Never call them to "try things out".
- Robot selection: with one paired robot every tool targets it. With several paired, use `list_robots` to identify the
  intended robot and pass its `serial` to robot tools (without it they fail with `several robots are paired (...); pass
  serial`). Check the `effective_ip` values first: if several robots share one effective IP because `robot_ip` is
  configured, stop and tell the user that override supports one robot per pod.
- Never print or store weather/LLM keys; they are masked in tool output.
- `trigger_wake_word` only works on dev/OSKR robots.

## Not offered

Bluetooth pairing/activation, factory reset or wipe, host announcer status, uptime/reboot (SSH-only), distance units.
Say so plainly rather than looking for a workaround.
