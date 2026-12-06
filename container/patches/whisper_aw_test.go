package wirepod_whisper

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kercre123/wire-pod/chipper/pkg/vars"
)

func fakeOpenAI(t *testing.T, code int, body string, got *string) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*got = string(b)
		w.WriteHeader(code)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AW_WHISPER_URL", srv.URL)
	t.Setenv("AW_STT_STATUS_FILE", filepath.Join(t.TempDir(), "s.json"))
	t.Setenv("OPENAI_KEY", "sk-test-secret-0001")
	vars.UpdateConfig(func(c *vars.APIConfig) { c.STT.Language = "pt-BR" })
	state = status{}
}

func TestLanguageFieldOmittedInAutoModeAndSentWhenPinned(t *testing.T) {
	var got string
	fakeOpenAI(t, 200, `{"text":"Oi"}`, &got)
	if _, err := makeOpenAIReq([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, `name="language"`) {
		t.Fatal("auto mode must not declare a language")
	}
	t.Setenv("AW_WHISPER_LANGUAGE_MODE", "pinned")
	if _, err := makeOpenAIReq([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, `name="language"`) || !strings.Contains(got, "\r\n\r\npt\r\n") {
		t.Fatalf("pinned mode must send language=pt, got %q", got)
	}
}

func TestErrorsAreLoggedRedactedAndRecorded(t *testing.T) {
	var got string
	fakeOpenAI(t, 401, `{"error":{"message":"Incorrect API key provided: sk-test-secret-0001."}}`, &got)
	_, err := makeOpenAIReq([]byte("x"))
	if err == nil || !strings.Contains(err.Error(), "status=401") || strings.Contains(err.Error(), "secret-0001") {
		t.Fatalf("want redacted 401, got %v", err)
	}
	if state.Errors != 1 || !strings.Contains(state.LastError, "401") {
		t.Fatalf("not recorded: %+v", state)
	}
	fakeOpenAI(t, 200, `{"text":"  "}`, &got)
	if _, err := makeOpenAIReq([]byte("x")); err == nil || !strings.Contains(err.Error(), "empty transcript") {
		t.Fatalf("empty transcript must be an error, got %v", err)
	}
	fakeOpenAI(t, 200, `not json`, &got)
	if _, err := makeOpenAIReq([]byte("x")); err == nil || !strings.Contains(err.Error(), "decode response") {
		t.Fatalf("bad json must be an error, got %v", err)
	}
}

func TestStatusSurvivesARestart(t *testing.T) {
	var got string
	fakeOpenAI(t, 401, `{}`, &got)
	makeOpenAIReq([]byte("x"))
	state = status{} // a new process
	Init()
	if state.Errors != 1 {
		t.Fatalf("Init must reload the saved status, got %+v", state)
	}
}
