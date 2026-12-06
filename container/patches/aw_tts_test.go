package wirepod_ttr

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsEnglish(t *testing.T) {
	cases := map[string]bool{
		"The weather today is sunny and warm.":                    true,
		"I don't know, but I can find out for you.":               true,
		"It is a nice day.":                                       true,
		"Hello! How are you?":                                     true,
		"Olá! Hoje está um dia muito bonito, você não acha?":      false,
		"Não sei, mas posso descobrir para você.":                 false,
		"A capital do Brasil é Brasília.":                         false,
		"Claro, eu posso ajudar com isso agora.":                  false,
		"Hola, ¿cómo estás? Muy bien, gracias.":                   false,
		"Bonjour, je suis très content.":                          false,
		"Ich bin nicht sicher, aber danke.":                       false,
		"こんにちは":                                                  false,
		"42":                                                      true,
		"":                                                        true,
		"Brasília is the capital of Brazil.":                      true,
	}
	for text, want := range cases {
		if got := awIsEnglish(text); got != want {
			t.Errorf("awIsEnglish(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestChooseTTS(t *testing.T) {
	pt, en := "Olá, tudo bem com você?", "Hello, how are you?"
	cases := []struct{ mode, text, key, want string }{
		{"vector", pt, "k", awTTSVector},
		{"openai", en, "k", awTTSOpenAI},
		{"openai", en, "", awTTSVector},
		{"auto", pt, "k", awTTSOpenAI},
		{"auto", en, "k", awTTSVector},
		{"auto", pt, "", awTTSVector},
	}
	for _, c := range cases {
		if got, why := awChooseTTS(c.mode, c.text, c.key); got != c.want || why == "" {
			t.Errorf("awChooseTTS(%q,%q,key=%v) = %q (%s), want %q", c.mode, c.text, c.key != "", got, why, c.want)
		}
	}
}

func TestModeAndVoiceDefaults(t *testing.T) {
	t.Setenv("AW_TTS_SERVICE", "")
	if awTTSActive() {
		t.Fatal("unset AW_TTS_SERVICE must leave wire-pod's stock behaviour")
	}
	t.Setenv("AW_TTS_SERVICE", "bogus")
	if !awTTSActive() || awTTSMode() != awTTSAuto {
		t.Fatalf("unknown value must behave as auto, got %q", awTTSMode())
	}
	t.Setenv("AW_TTS_VOICE", "")
	if awTTSVoice() != "nova" {
		t.Fatal("default voice must be nova")
	}
	t.Setenv("AW_TTS_VOICE", "Onyx")
	if awTTSVoice() != "onyx" {
		t.Fatal("voice is case-insensitive")
	}
	t.Setenv("AW_TTS_VOICE", "robot")
	if awTTSVoice() != "nova" {
		t.Fatal("unknown voice must fall back to nova")
	}
}

func fakeTTS(t *testing.T, code int, body string, got *string, auth *string) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*got, *auth = string(b), r.Header.Get("Authorization")
		w.WriteHeader(code)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AW_TTS_URL", srv.URL)
	t.Setenv("AW_TTS_STATUS_FILE", filepath.Join(t.TempDir(), "tts.json"))
	t.Setenv("OPENAI_KEY", "sk-test-secret-0001")
	t.Setenv("AW_TTS_SERVICE", "auto")
	t.Setenv("AW_TTS_VOICE", "shimmer")
	awTTSState = awTTSStatus{}
}

func TestOpenAISpeechUsesOpenAIKeyAndVoice(t *testing.T) {
	var got, auth string
	fakeTTS(t, 200, "\x01\x02\x03\x04", &got, &auth)
	data, err := awOpenAISpeech("Olá")
	if err != nil || len(data) != 4 {
		t.Fatalf("data=%d err=%v", len(data), err)
	}
	if auth != "Bearer sk-test-secret-0001" {
		t.Fatalf("must authenticate with OPENAI_KEY, got %q", auth)
	}
	var req map[string]any
	if json.Unmarshal([]byte(got), &req) != nil || req["voice"] != "shimmer" || req["response_format"] != "pcm" || req["input"] != "Olá" {
		t.Fatalf("bad request body: %s", got)
	}
}

func TestOpenAISpeechFailureIsRedactedAndRecorded(t *testing.T) {
	var got, auth string
	fakeTTS(t, 401, `{"error":{"message":"Incorrect API key provided: sk-test-secret-0001. sk-proj-abcdef"}}`, &got, &auth)
	_, err := awOpenAISpeech("Olá")
	if err == nil || !strings.Contains(err.Error(), "status=401") {
		t.Fatalf("want a status=401 error, got %v", err)
	}
	if strings.Contains(err.Error(), "secret-0001") || strings.Contains(err.Error(), "abcdef") {
		t.Fatalf("key leaked into the error: %v", err)
	}
	awTTSDone(awTTSOpenAI, err)
	raw, rerr := os.ReadFile(os.Getenv("AW_TTS_STATUS_FILE"))
	if rerr != nil {
		t.Fatal(rerr)
	}
	var st awTTSStatus
	json.Unmarshal(raw, &st)
	if st.Fallbacks != 1 || st.LastEngine != awTTSVector || !strings.Contains(st.LastError, "status=401") || strings.Contains(string(raw), "secret-0001") {
		t.Fatalf("status not recorded/redacted: %s", raw)
	}
}

func TestOpenAISpeechRejectsEmptyKeyAndOversizeInput(t *testing.T) {
	var got, auth string
	fakeTTS(t, 200, "\x01\x02", &got, &auth)
	t.Setenv("OPENAI_KEY", "")
	if _, err := awOpenAISpeech("Olá"); err == nil {
		t.Fatal("empty key must fail")
	}
	t.Setenv("OPENAI_KEY", "sk-test-secret-0001")
	if _, err := awOpenAISpeech(strings.Repeat("a", awTTSMaxInput+1)); err == nil {
		t.Fatal("oversize input must fail so the robot voice takes over")
	}
	if got != "" {
		t.Fatal("no request may be sent for rejected input")
	}
}

func TestSelectTTSLegacyWhenNotConfigured(t *testing.T) {
	t.Setenv("AW_TTS_SERVICE", "")
	if awSelectTTS("Olá, você está bem?", false) != awTTSVector {
		t.Fatal("stock condition false must stay on the robot voice")
	}
	if awSelectTTS("Hello", true) != awTTSOpenAI {
		t.Fatal("stock condition true must keep wire-pod's OpenAI path")
	}
}

func TestSelectTTSAutoPortuguese(t *testing.T) {
	var got, auth string
	fakeTTS(t, 200, "\x01\x02", &got, &auth)
	if awSelectTTS("Olá, você está bem?", false) != awTTSOpenAI {
		t.Fatal("auto + Portuguese reply must use OpenAI")
	}
	if awSelectTTS("Hello there, my friend.", false) != awTTSVector {
		t.Fatal("auto + English reply must use the robot voice")
	}
}
