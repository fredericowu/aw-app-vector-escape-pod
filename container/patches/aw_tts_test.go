package wirepod_ttr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
)

func TestIsEnglish(t *testing.T) {
	cases := map[string]bool{
		"The weather today is sunny and warm.":               true,
		"I don't know, but I can find out for you.":          true,
		"It is a nice day.":                                  true,
		"Hello! How are you?":                                true,
		"Olá! Hoje está um dia muito bonito, você não acha?": false,
		"Não sei, mas posso descobrir para você.":            false,
		"A capital do Brasil é Brasília.":                    false,
		"Claro, eu posso ajudar com isso agora.":             false,
		"Hola, ¿cómo estás? Muy bien, gracias.":              false,
		"Bonjour, je suis très content.":                     false,
		"Ich bin nicht sicher, aber danke.":                  false,
		"こんにちは":                                              false,
		"42":                                                 true,
		"":                                                   true,
		"Brasília is the capital of Brazil.":                 true,
		"Tudo bem.":                                          false,
		"Pronto!":                                            false,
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
		{"auto", en, "k", awTTSOpenAI},
		{"auto", pt, "", awTTSVector},
		{"auto", en, "", awTTSVector},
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
	if awTTSVoice() != "onyx" {
		t.Fatal("default voice must be onyx")
	}
	t.Setenv("AW_TTS_VOICE", "Echo")
	if awTTSVoice() != "echo" {
		t.Fatal("voice is case-insensitive")
	}
	t.Setenv("AW_TTS_VOICE", "robot")
	if awTTSVoice() != "onyx" {
		t.Fatal("unknown voice must fall back to onyx")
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
	fakeTTS(t, 200, "\x01\x02\x03\x04\x05\x06", &got, &auth)
	data, err := awOpenAISpeech("Olá")
	if err != nil || len(data) != 6 {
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
	if awSelectTTS("Hello there, my friend.", false) != awTTSOpenAI {
		t.Fatal("auto + English reply must use OpenAI too")
	}
}

func TestOpenAISpeechRejectsPCMTooShortForTheResampler(t *testing.T) {
	var got, auth string
	t.Setenv("OPENAI_KEY", "sk-test-secret-0001")
	for _, body := range []string{"\x01\x02", "\x01\x02\x03\x04", "\x01\x02\x03\x04\x05"} {
		fakeTTS(t, 200, body, &got, &auth)
		if _, err := awOpenAISpeech("Olá"); err == nil || !strings.Contains(err.Error(), "invalid PCM length") {
			t.Errorf("%d-byte audio must be rejected, got %v", len(body), err)
		}
	}
	fakeTTS(t, 200, "\x01\x02\x03\x04\x05\x06", &got, &auth)
	if _, err := awOpenAISpeech("Olá"); err != nil {
		t.Fatalf("one full three-sample group is valid: %v", err)
	}
}

func TestSpeechModelDefaultsAndOverride(t *testing.T) {
	var got, auth string
	t.Setenv("OPENAI_KEY", "sk-test-secret-0001")
	fakeTTS(t, 200, "\x01\x02\x03\x04\x05\x06", &got, &auth)
	if _, err := awOpenAISpeech("Olá"); err != nil || !strings.Contains(got, `"model":"tts-1"`) {
		t.Fatalf("default model: err=%v body=%s", err, got)
	}
	t.Setenv("AW_TTS_MODEL", "gpt-4o-mini-tts")
	if _, err := awOpenAISpeech("Olá"); err != nil || !strings.Contains(got, `"model":"gpt-4o-mini-tts"`) {
		t.Fatalf("AW_TTS_MODEL must override: err=%v body=%s", err, got)
	}
}

type fakeStream struct {
	sendErr  error
	sendAt   int // fail the nth Send (1-based); 0 = never
	sends    int
	resp     []*vectorpb.ExternalAudioStreamResponse
	recvErr  error
	recvWait chan struct{}
}

func (f *fakeStream) Send(*vectorpb.ExternalAudioStreamRequest) error {
	f.sends++
	if f.sendAt != 0 && f.sends == f.sendAt {
		return f.sendErr
	}
	return nil
}
func (f *fakeStream) CloseSend() error { return nil }
func (f *fakeStream) Recv() (*vectorpb.ExternalAudioStreamResponse, error) {
	if f.recvWait != nil {
		<-f.recvWait
	}
	if len(f.resp) == 0 {
		return nil, f.recvErr
	}
	m := f.resp[0]
	f.resp = f.resp[1:]
	return m, nil
}

func playbackMsg(complete bool) *vectorpb.ExternalAudioStreamResponse {
	if complete {
		return &vectorpb.ExternalAudioStreamResponse{AudioResponseType: &vectorpb.ExternalAudioStreamResponse_AudioStreamPlaybackComplete{
			AudioStreamPlaybackComplete: &vectorpb.ExternalAudioStreamPlaybackComplete{}}}
	}
	return &vectorpb.ExternalAudioStreamResponse{AudioResponseType: &vectorpb.ExternalAudioStreamResponse_AudioStreamPlaybackFailyer{
		AudioStreamPlaybackFailyer: &vectorpb.ExternalAudioStreamPlaybackFailure{}}}
}

func TestPlayPCMReportsRobotOutcome(t *testing.T) {
	chunks := [][]byte{make([]byte, 1024), make([]byte, 1024)}
	cases := []struct {
		name    string
		st      *fakeStream
		wantErr string
	}{
		{"played", &fakeStream{resp: []*vectorpb.ExternalAudioStreamResponse{playbackMsg(true)}}, ""},
		{"robot reports failure", &fakeStream{resp: []*vectorpb.ExternalAudioStreamResponse{playbackMsg(false)}}, "playback failure"},
		{"chunk send fails", &fakeStream{sendAt: 2, sendErr: errors.New("rpc broken")}, "rpc broken"},
		{"prepare send fails", &fakeStream{sendAt: 1, sendErr: errors.New("rpc broken")}, "prepare"},
		{"stream ends with no verdict (already played)", &fakeStream{recvErr: io.EOF}, ""},
		{"robot never answers (already played)", &fakeStream{recvWait: make(chan struct{})}, ""},
	}
	for _, c := range cases {
		err := awPlayPCM(c.st, chunks, 0, 50*time.Millisecond)
		if c.wantErr == "" && err != nil || c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
			t.Errorf("%s: err=%v, want %q", c.name, err, c.wantErr)
		}
	}
}

func TestTTSFallbackDecision(t *testing.T) {
	t.Setenv("AW_TTS_SERVICE", "auto")
	t.Setenv("AW_TTS_STATUS_FILE", t.TempDir()+"/status.json")
	pb := &awPlaybackError{"robot reported audio playback failure"}
	net := errors.New("openai tts: http request: dial tcp: i/o timeout")
	pt, en := "Tudo bem, obrigado pela pergunta.", "Everything is fine, thank you for asking."
	cases := []struct {
		name         string
		text         string
		err          error
		wantFallback bool
		wantRetErr   bool
	}{
		{"ok", pt, nil, false, false},
		{"non-English playback failure is dropped, never the robot voice", pt, pb, false, false},
		{"wrapped playback failure is dropped too", pt, fmt.Errorf("x: %w", pb), false, false},
		{"English playback failure falls back", en, pb, true, true},
		{"openai network failure falls back (non-English)", pt, net, true, true},
		{"openai network failure falls back (English)", en, net, true, true},
	}
	for _, c := range cases {
		fb, ret := awTTSFallback(c.text, c.err)
		if fb != c.wantFallback || (ret != nil) != c.wantRetErr {
			t.Errorf("%s: fallback=%v ret=%v, want fallback=%v retErr=%v", c.name, fb, ret, c.wantFallback, c.wantRetErr)
		}
	}
	t.Setenv("AW_TTS_SERVICE", "")
	if fb, ret := awTTSFallback(pt, pb); fb || ret != pb {
		t.Errorf("legacy mode must return the error untouched, got fallback=%v ret=%v", fb, ret)
	}
}

func TestRetryPlaybackOnce(t *testing.T) {
	pb := &awPlaybackError{"robot reported audio playback failure"}
	for _, c := range []struct {
		name  string
		errs  []error
		calls int
		want  error
	}{
		{"first try ok", []error{nil}, 1, nil},
		{"playback failure then ok", []error{pb, nil}, 2, nil},
		{"playback failure twice gives up", []error{pb, pb, nil}, 2, pb},
		{"other error is not retried", []error{errors.New("rpc broken"), nil}, 1, nil},
	} {
		n := 0
		err := awRetryPlayback(func() error { e := c.errs[n]; n++; return e }, 0)
		if n != c.calls {
			t.Errorf("%s: %d calls, want %d", c.name, n, c.calls)
		}
		if c.name == "other error is not retried" {
			if err == nil {
				t.Errorf("%s: want error", c.name)
			}
		} else if err != c.want {
			t.Errorf("%s: err=%v want %v", c.name, err, c.want)
		}
	}
}

func TestPlayPCMFailureIsATypedPlaybackError(t *testing.T) {
	st := &fakeStream{resp: []*vectorpb.ExternalAudioStreamResponse{playbackMsg(false)}}
	err := awPlayPCM(st, [][]byte{make([]byte, 1024)}, 0, 50*time.Millisecond)
	var pb *awPlaybackError
	if !errors.As(err, &pb) {
		t.Fatalf("robot playback failure must be an *awPlaybackError (retry/drop decisions key on it), got %T %v", err, err)
	}
}
