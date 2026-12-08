import json
import re
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
M = json.loads((ROOT / "aw-app.json").read_text())


def test_image_is_our_overlay_and_overlay_base_is_pinned_by_digest():
    assert M["runtime"]["image"] == "ghcr.io/fredericowu/aw-app-vector-escape-pod:latest"
    dockerfile = (ROOT / "container" / "Dockerfile").read_text()
    assert re.search(r"^FROM ghcr\.io/kercre123/wire-pod@sha256:[0-9a-f]{64}( AS wirepod)?$", dockerfile, re.M)
    # the final stage extends the pinned stage, not a floating tag
    assert re.search(r"^FROM wirepod$", dockerfile, re.M)


def test_ports_published_for_the_robot_and_ui_port_is_the_proxy_port():
    pub = {(p["container"], p["host"], p.get("protocol", "tcp")) for p in M["runtime"]["publish"]}
    assert pub == {(80, 80, "tcp"), (443, 443, "tcp"), (8084, 8084, "tcp")}
    assert M["runtime"]["port"] == 8080


def test_state_survives_recreation():
    targets = {v["target"]: v for v in M["runtime"]["volumes"]}
    assert set(targets) == {"/data", "/images"}
    assert all(v["source"].startswith("$AW_APP_DATA") and v["mode"] == "rw" for v in targets.values())
    assert "fs:workspace-data" in M["permissions"]
    assert M["runtime"]["env"]["WIREPOD_DATA_DIR"] == "/data"


def test_host_announces_by_default_and_pairing_is_browser_side():
    env = M["runtime"]["env"]
    assert env["WIREPOD_USE_INBUILT_BLE"] == "false"
    assert "${config.disable_mdns}" == env["DISABLE_MDNS"]
    # the upstream entrypoint only honours the WIREPOD_-prefixed names (it writes them into source.sh)
    assert env["WIREPOD_STT_SERVICE"] == "${config.stt_service}" and "WIREPOD_STT_LANGUAGE" in env
    assert "STT_LANGUAGE" not in env and "STT_SERVICE" not in env
    assert M["config_schema"]["properties"]["disable_mdns"]["default"] == "true"


def test_nothing_installation_specific_is_committed():
    text = "".join(p.read_text() for p in ROOT.rglob("*")
                   if p.is_file() and p.suffix in {".json", ".py", ".md"}
                   and ".git" not in p.parts and "tests" not in p.parts)
    # RFC1918 literals other than documentation placeholders would be somebody's LAN
    for m in re.findall(r"\b(?:192\.168|10\.\d+)\.\d+\.\d+\b", text):
        assert m == "192.168.1.50", m
    assert not re.search(r"00405e3c|\bssid\b\s*[:=]", text, re.I)


def test_window_and_skill_files_exist():
    for w in M["contributes"]["windows"]:
        spec = w["body"].get("spec")
        if spec:
            assert (ROOT / spec).is_file()
    for s in M["contributes"]["skills"]:
        assert (ROOT / s["path"]).is_file()


def test_release_build_is_multi_arch_and_the_image_owner_matches():
    build = (ROOT / ".github" / "workflows" / "build.yml").read_text()
    assert 'echo "platforms=linux/amd64,linux/arm64"' in build
    assert "cancel-in-progress: false" in build
    assert "aw-app-vector-escape-pod" in build and "github.repository_owner" in build


def test_env_placeholders_use_the_core_grammar_and_have_schema_defaults():
    """The core only resolves whole-value `${config.<key>}`; `${config.x|literal}` is passed to
    the container verbatim (a literal default is not a source). Defaults come from config_schema."""
    props = M["config_schema"]["properties"]
    for name, value in M["runtime"]["env"].items():
        if "${" not in value:
            continue
        m = re.fullmatch(r"\$\{config\.(\w+)\}", value)
        assert m, f"{name}={value!r} is not a plain ${{config.<key>}} placeholder"
        assert "default" in props[m.group(1)], f"{m.group(1)} needs a schema default"


def test_wire_pod_pages_are_windows_and_nav_opens_the_main_one():
    wins = {w["id"]: w["body"] for w in M["contributes"]["windows"]}
    paths = {i: b["path"] for i, b in wins.items() if b["type"] == "managed_app"}
    # only pages that work cold: /sdkapp/*.html need a ?serial= robot selection (null otherwise)
    assert paths == {
        "vector-escape-pod.main": "/",
        "vector-escape-pod.settings": "/setup.html",
    }
    nav = M["contributes"]["nav"]
    assert [n["opens"] for n in nav] == ["vector-escape-pod.main"] and nav[0]["section"] == "workspace"


def test_vic_cloud_is_baked_in_with_a_checksum_and_installed_by_the_entrypoint():
    df = (ROOT / "container" / "Dockerfile").read_text()
    assert re.search(r"ADD --checksum=sha256:[0-9a-f]{64}\s+\\\s*\n?\s*https://raw\.githubusercontent\.com/kercre123/wire-pod/[0-9a-f]{40}/vector-cloud/build/vic-cloud", df)
    assert "vector-cloud/build/vic-cloud" in (ROOT / "container" / "aw-entrypoint.sh").read_text()


def test_robot_ip_is_a_config_option_wired_to_the_entrypoint():
    assert M["runtime"]["env"]["WIREPOD_ROBOT_IP"] == "${config.robot_ip}"
    assert M["config_schema"]["properties"]["robot_ip"]["default"] == ""
    assert "WIREPOD_ROBOT_IP" in (ROOT / "container" / "aw-entrypoint.sh").read_text()


def test_mcp_server_is_contributed_and_every_tool_is_listed():
    mcp = json.loads((ROOT / "mcp.json").read_text())["mcpServers"]["vector"]
    assert mcp["type"] == "http" and mcp["url"] == "http://aw-app-vector-escape-pod:8765/mcp"
    assert "${" not in json.dumps(mcp)  # static, no credential
    provides = M["contributes"]["mcp"]["provides"]
    src = "".join((ROOT / "container" / "vectormcp" / f).read_text() for f in ("tools_status.go", "tools_robot.go", "tools_admin.go", "tools_behaviors.go", "tools_events.go", "presence.go"))
    declared = set(re.findall(r'\{"([a-z_]+)", "', src)) | set(re.findall(r'(?:setOne|getTool)\("([a-z_]+)"', src))
    declared -= {"default_location", "face_id", "id", "left_mmps", "locale", "name", "number", "serial", "time_zone"}
    assert set(provides) == declared and len(provides) == len(set(provides)) >= 55
    assert M["runtime"]["env"]["VECTORMCP_PORT"] == "8765"
    # the MCP port must never be published
    assert all(p["container"] != 8765 for p in M["runtime"]["publish"])
    assert any(s["id"] == "aw-vector" for s in M["contributes"]["skills"])


def test_readme_tool_table_lists_every_tool():
    readme = (ROOT / "README.md").read_text()
    for t in M["contributes"]["mcp"]["provides"]:
        assert "`%s`" % t in readme, t


def test_image_ships_the_sidecar_and_the_sdk_is_pinned_to_wirepods():
    df = (ROOT / "container" / "Dockerfile").read_text()
    assert "AS vectormcp" in df and "/opt/aw/vectormcp" in df and "go test" in df
    gomod = (ROOT / "container" / "vectormcp" / "go.mod").read_text()
    assert "fforchino/vector-go-sdk v0.0.0-20231108155304-62168f3595d6" in gomod


def test_vector_sonnet_agent_reaches_the_vector_tools_through_an_app_declared_profile():
    c = M["contributes"]
    agent = next(a for a in c["agents"]["agents"] if a["slug"] == "vector-sonnet")
    assert agent["model_slug"] == "claude-runner-sonnet"
    assert agent["disable_harness_tools"] is True
    cfg = next(x for x in c["agents"]["agent_configs"] if x["slug"] == agent["agent_config_slug"])
    ref = cfg["mcp_servers"][0]
    assert ref["server"] == "aw-gateway" and ref["profile"] in c["mcp"]["profiles"]
    prof = c["mcp"]["profiles"][ref["profile"]]
    assert "vector" in prof["upstreams"]
    # the whole tool surface plus load_skill (the prompt's first action)
    assert set(prof["tools_allow"]) == set(c["mcp"]["provides"]) | {"load_skill"}
    prompt = (ROOT / agent["system_prompt_file"]).read_text()
    assert 'load_skill(name="aw-vector")' in prompt


def test_aw_vector_skill_names_every_tool():
    skill = (ROOT / "skills" / "aw-vector" / "SKILL.md").read_text()
    missing = [t for t in M["contributes"]["mcp"]["provides"] if f"`{t}`" not in skill]
    assert missing == []


def test_whisper_stt_config_is_wired_and_the_key_is_secret():
    m = json.loads((ROOT / "aw-app.json").read_text())
    props = m["config_schema"]["properties"]
    assert props["stt_service"]["enum"] == ["vosk", "whisper"] and props["stt_service"]["default"] == "vosk"
    assert props["openai_api_key"]["x-secret"] is True and props["openai_api_key"]["default"] == ""
    assert props["kg_intentgraph"]["default"] == "true"
    env = m["runtime"]["env"]
    assert env["OPENAI_KEY"] == "${config.openai_api_key}"
    assert env["AW_WHISPER_LANGUAGE_MODE"] == "${config.whisper_language_mode}"
    assert props["whisper_language_mode"]["default"] == "auto"
    assert env["AW_KG_INTENTGRAPH"] == "${config.kg_intentgraph}"
    assert props["kg_save_chat"]["default"] == "true"
    assert env["AW_KG_SAVE_CHAT"] == "${config.kg_save_chat}"


def test_tts_settings_are_wired_and_default_to_auto_onyx():
    m = json.loads((ROOT / "aw-app.json").read_text())
    props = m["config_schema"]["properties"]
    assert props["tts_service"]["enum"] == ["auto", "vector", "openai"] and props["tts_service"]["default"] == "auto"
    assert props["tts_voice"]["default"] == "onyx"
    assert set(props["tts_voice"]["enum"]) == {"alloy", "onyx", "fable", "shimmer", "nova", "echo"}
    env = m["runtime"]["env"]
    assert env["AW_TTS_SERVICE"] == "${config.tts_service}" and env["AW_TTS_VOICE"] == "${config.tts_voice}"
    assert "x-secret" not in props["tts_service"], "the TTS key is the Whisper key, no second secret"


def test_dockerfile_applies_the_tts_patch_and_runs_its_tests():
    df = (ROOT / "container" / "Dockerfile").read_text()
    assert "tts-service.patch" in df and "aw_tts.go" in df and "./pkg/wirepod/ttr/" in df
    patch = (ROOT / "container" / "patches" / "tts-service.patch").read_text()
    assert "awOpenAISpeech" in patch and "awTTSFallback" in patch


def test_vector_remote_profile_is_a_narrow_robot_belt_and_voice_profile_can_set_location_and_take_photos():
    profs = M["contributes"]["mcp"]["profiles"]
    remote = profs["vector-remote"]
    assert remote["upstreams"] == ["vector"]
    provides = set(M["contributes"]["mcp"]["provides"])
    assert set(remote["tools_allow"]) <= provides and len(remote["tools_allow"]) == len(set(remote["tools_allow"]))
    # the voice belt only: no driving, speaking or wire-pod admin crosses the federation boundary
    banned = [t for t in remote["tools_allow"] if t.startswith(("drive_", "say_", "wirepod_", "turn_"))]
    assert banned == []
    for t in ("do_behavior", "get_location", "set_location", "robot_connection_test", "take_photo", "get_photo", "list_photos"):
        assert t in remote["tools_allow"], t
    voice = profs["vector-voice"]["tools_allow"]
    for t in ("set_location", "take_photo", "get_photo", "list_photos"):
        assert t in voice, t
    # every robot tool the voice profile allows is reachable through the remote profile
    robot = set(voice) - {"get_current_weather", "get_weather_forecast", "load_skill"}
    assert robot <= set(remote["tools_allow"])


def test_skill_documents_the_federation_runbook_and_the_photo_recipe():
    skill = (ROOT / "skills" / "aw-vector-escape-pod" / "SKILL.md").read_text()
    for needle in ("vector-remote", "external-upstreams", "[[ATTACH:", "image"):
        assert needle in skill, needle


def test_default_vosk_binary_is_built_from_the_patched_source():
    d = (ROOT / "container" / "Dockerfile").read_text()
    assert "patches/intent-match.patch" in d and "./cmd/vosk" in d
    assert "COPY --from=whisper /chipper-vosk /opt/aw/chipper-vosk" in d
    assert "cp /opt/wire-pod/chipper/chipper /opt/aw/chipper-vosk" not in d


def test_fresh_install_defaults_secrets_agent_param_and_deps():
    props = M["config_schema"]["properties"]
    assert props["agent_answers"]["default"] == "true"
    assert props["agent_api_key"]["x-secret"] is True and props["agent_api_key"]["default"] == ""
    assert props["agent_model"]["default"] == "agent/vector"
    agent = next(a for a in M["contributes"]["agents"]["agents"] if a["slug"] == "vector")
    assert agent["params"] == {"resume_by_user": True}
    deps = {d["id"]: d for d in M["dependencies"]["apps"]}
    for app in ("weather", "agents-platform-runners"):
        assert deps[app]["required"] is False and deps[app]["reason"]


def test_selfcheck_is_declared_as_a_doctor_route_on_the_sidecar_port():
    doctor = M["contributes"]["doctor"]
    assert doctor == [{"label": "Escape Pod self-check", "route": "/selfcheck", "port": 8765}]
    assert str(doctor[0]["port"]) == M["runtime"]["env"]["VECTORMCP_PORT"]
    src = (ROOT / "container" / "vectormcp" / "selfcheck.go").read_text()
    assert '"/selfcheck"' in src and '"/selfcheck/live"' in src


def test_event_tools_ride_the_robot_belts_but_never_the_voice_profile_and_the_key_is_secret():
    profs = M["contributes"]["mcp"]["profiles"]
    tools = ("subscribe_events", "unsubscribe_events", "list_event_subscriptions")
    for p in ("vector", "vector-remote"):
        for t in tools:
            assert t in profs[p]["tools_allow"], (p, t)
    for t in tools:
        assert t not in profs["vector-voice"]["tools_allow"], t
    props = M["config_schema"]["properties"]
    assert props["events_api_key"]["x-secret"] is True and props["events_api_key"]["default"] == ""
    assert M["runtime"]["env"]["AW_EVENTS_API_KEY"] == "${config.events_api_key}"


def test_camera_burst_and_step_and_look_ride_the_vector_and_remote_profiles_not_voice():
    profs = M["contributes"]["mcp"]["profiles"]
    for t in ("camera_burst", "step_and_look"):
        assert t in M["contributes"]["mcp"]["provides"], t
        assert t in profs["vector"]["tools_allow"], t
        assert t in profs["vector-remote"]["tools_allow"], t
        assert t not in profs["vector-voice"]["tools_allow"], t


def test_vector_presence_rides_the_robot_belts_and_the_threshold_is_configurable():
    mcp = M["contributes"]["mcp"]
    profs = mcp["profiles"]
    assert "vector_presence" in mcp["provides"]
    for p in ("vector", "vector-remote"):
        assert "vector_presence" in profs[p]["tools_allow"], p
    assert "vector_presence" not in profs["vector-voice"]["tools_allow"]
    assert M["runtime"]["env"]["VECTORMCP_OFFLINE_ALERT_MIN"] == "${config.offline_alert_min}"
    assert M["config_schema"]["properties"]["offline_alert_min"]["default"] == "5"
    src = (ROOT / "container" / "vectormcp" / "presence.go").read_text()
    assert '"vector_presence"' in src and "robot_offline" in src and "robot_online" in src
