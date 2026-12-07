package wirepod_ttr

// aw patch: choose between Vector's built-in (English-only) voice and OpenAI TTS for every spoken reply.
//
//   AW_TTS_SERVICE  vector | openai | auto   (unset: wire-pod's stock behaviour is left untouched)
//   AW_TTS_VOICE    alloy|onyx|fable|shimmer|nova|echo (default onyx)
//   OPENAI_KEY      the same key Whisper uses. Knowledge.Key is deliberately NOT used: here it is the
//                   Agents Platform key, which api.openai.com rejects with 401.
//
// "auto" speaks every reply, English included, with OpenAI. Any OpenAI failure is logged with its
// status (keys redacted), recorded in the TTS status file and answered with the robot voice, so Vector
// never goes silent.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/fforchino/vector-go-sdk/pkg/vector"
	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"github.com/kercre123/wire-pod/chipper/pkg/logger"
)

const (
	awTTSVector = "vector"
	awTTSOpenAI = "openai"
	awTTSAuto   = "auto"

	awTTSTimeout      = 30 * time.Second
	awTTSMaxInput     = 4096
	awTTSDefaultURL   = "https://api.openai.com/v1/audio/speech"
	awTTSDefaultModel = "tts-1"
)

var awVoices = map[string]bool{"alloy": true, "onyx": true, "fable": true, "shimmer": true, "nova": true, "echo": true}

// awTTSActive is true when the app configured a TTS service; otherwise stock wire-pod logic applies.
func awTTSActive() bool { return strings.TrimSpace(os.Getenv("AW_TTS_SERVICE")) != "" }

func awTTSMode() string {
	switch m := strings.ToLower(strings.TrimSpace(os.Getenv("AW_TTS_SERVICE"))); m {
	case awTTSVector, awTTSOpenAI, awTTSAuto:
		return m
	}
	return awTTSAuto
}

// awTTSModel is the OpenAI speech model; AW_TTS_MODEL overrides the default when OpenAI retires it.
func awTTSModel() string {
	if m := strings.TrimSpace(os.Getenv("AW_TTS_MODEL")); m != "" {
		return m
	}
	return awTTSDefaultModel
}

func awTTSVoice() string {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("AW_TTS_VOICE")))
	if awVoices[v] {
		return v
	}
	return "onyx"
}

var awWord = regexp.MustCompile(`[\p{L}']+`)

var awEnglishWords = toSet("the a an and or but is are was were be been am to of in on at for with from this that these those it its i you he she we they my your his her our their me him them what which who how why when where not no yes do does did have has had will would can could should please thanks thank hello hi okay ok there here very so if as by about just now one two three some any more most all than then also up down out over can't don't it's i'm you're that's let's")

// Words that mark a reply as Portuguese, Spanish, French, German or Italian. Each language's list leaves
// out tokens that are also common English words ("a", "me", "do", "on", "in", "no", "so").
var awForeignWords = toSet("não nao você voce vocês é está estou estão tem têm uma um uns umas para com por que quê como mais muito muita obrigado obrigada olá ola oi bom boa dia tarde noite sim também então porque isso isto esse essa aqui agora hoje amanhã ontem fazer posso pode vou vai sou foi são seu sua meu minha dos das nos nas pelo pela ao aos os as " +
	"el la los las un una es son está estoy hola gracias pero porque cómo qué muy también sí " +
	"le les des est sont je tu nous vous bonjour merci très oui non pas pour avec " +
	"der die das und ist nicht ich du wir ihr sie ein eine danke bitte ja nein mit auf " +
	"il lo gli sono sei siamo ciao grazie molto anche per con")

// Letters that English words do not use (café and naïve are the rare exceptions, so one such letter only
// counts as one foreign word, never as a verdict on its own).
const awForeignLetters = "ãõçñßüöäâêôàèìòùáéíóúïœ¿¡"

func toSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// awIsEnglish reports whether text reads as English. Text with no letters at all counts as English, since
// there is nothing to translate and the robot voice can say it.
func awIsEnglish(text string) bool {
	en, foreign := 0, 0
	for _, w := range awWord.FindAllString(strings.ToLower(text), -1) {
		w = strings.Trim(w, "'")
		switch {
		case awEnglishWords[w]:
			en++
		case awForeignWords[w]:
			foreign++
		case strings.ContainsAny(w, awForeignLetters):
			foreign++
		}
	}
	if foreign == 0 && en == 0 {
		// Nothing recognisable ("Tudo bem."): the robot voice mangles anything but English, while OpenAI
		// reads English fine, so any text with letters goes to OpenAI.
		for _, r := range text {
			if unicode.IsLetter(r) {
				return false
			}
		}
	}
	// A mixed reply (a Portuguese sentence with an English word, or the reverse) goes to the engine that can
	// pronounce the foreign part: the robot voice mangles it, OpenAI handles English fine.
	return foreign*2 <= en
}

// awLang is a coarse language tag for the log line: "en" or "other".
func awLang(text string) string {
	if awIsEnglish(text) {
		return "en"
	}
	return "other"
}

// awChooseTTS picks the engine for one reply and says why (the reason is logged).
func awChooseTTS(mode, text, key string) (engine, reason string) {
	switch mode {
	case awTTSVector:
		return awTTSVector, "tts_service=vector"
	case awTTSOpenAI:
		if key == "" {
			return awTTSVector, "tts_service=openai but openai_api_key is empty"
		}
		return awTTSOpenAI, "tts_service=openai"
	}
	// auto: every language, English included, is spoken by OpenAI; the robot voice is only the fallback.
	if key == "" {
		return awTTSVector, "auto: openai_api_key is empty"
	}
	return awTTSOpenAI, "auto: openai for every language"
}

// --- status ------------------------------------------------------------------------------------

type awTTSStatus struct {
	Mode        string `json:"mode"`
	Voice       string `json:"voice"`
	LastEngine  string `json:"last_engine"`
	LastReason  string `json:"last_reason"`
	LastAt      string `json:"last_at"`
	LastError   string `json:"last_error"`
	LastErrorAt string `json:"last_error_at"`
	OpenAI      int    `json:"openai_ok"`
	Fallbacks   int    `json:"fallbacks"`
	Vector      int    `json:"vector"`
}

var (
	awTTSMu    sync.Mutex
	awTTSState awTTSStatus
)

func awTTSStatusPath() string {
	if p := os.Getenv("AW_TTS_STATUS_FILE"); p != "" {
		return p
	}
	return "/data/vectormcp/tts-status.json"
}

func awTTSSave() {
	b, err := json.Marshal(awTTSState)
	if err != nil {
		return
	}
	tmp := awTTSStatusPath() + ".tmp"
	if os.WriteFile(tmp, b, 0600) == nil {
		os.Rename(tmp, awTTSStatusPath())
	}
}

func awTTSRecord(engine, reason string, err error) {
	awTTSMu.Lock()
	defer awTTSMu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	awTTSState.Mode, awTTSState.Voice = awTTSMode(), awTTSVoice()
	awTTSState.LastEngine, awTTSState.LastReason, awTTSState.LastAt = engine, reason, now
	switch {
	case err != nil:
		awTTSState.LastError, awTTSState.LastErrorAt = err.Error(), now
		awTTSState.Fallbacks++
	case engine == awTTSOpenAI:
		awTTSState.OpenAI++
	default:
		awTTSState.Vector++
	}
	awTTSSave()
}

// --- OpenAI --------------------------------------------------------------------------------------

var awKeyLike = regexp.MustCompile(`sk-[A-Za-z0-9*_\-]{3,}`)

// awRedact removes the configured key and anything shaped like an OpenAI key from text about to be
// logged (OpenAI echoes a masked key in its 401 body).
func awRedact(s string) string {
	if k := os.Getenv("OPENAI_KEY"); k != "" {
		s = strings.ReplaceAll(s, k, "[redacted]")
	}
	return awKeyLike.ReplaceAllString(s, "sk-[redacted]")
}

func awSnippet(b []byte) string {
	s := strings.Join(strings.Fields(awRedact(string(b))), " ")
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

// awOpenAISpeech returns raw 24 kHz 16-bit PCM for input, spoken with the configured voice. Every error
// carries the HTTP status and a redacted body snippet; none contains the key.
func awOpenAISpeech(input string) ([]byte, error) {
	key := os.Getenv("OPENAI_KEY")
	if key == "" {
		return nil, fmt.Errorf("openai tts: OPENAI_KEY is empty")
	}
	if len(input) > awTTSMaxInput {
		return nil, fmt.Errorf("openai tts: reply is %d bytes, over the %d limit", len(input), awTTSMaxInput)
	}
	url := os.Getenv("AW_TTS_URL")
	if url == "" {
		url = awTTSDefaultURL
	}
	body, _ := json.Marshal(map[string]any{
		"model": awTTSModel(), "input": input, "voice": awTTSVoice(), "response_format": "pcm",
	})
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("openai tts: build request: %s", awRedact(err.Error()))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := (&http.Client{Timeout: awTTSTimeout}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("openai tts: http request: %s", awRedact(err.Error()))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("openai tts: status=%d read response: %s", resp.StatusCode, awRedact(err.Error()))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("openai tts: status=%d detail=%s", resp.StatusCode, awSnippet(data))
	}
	// The wire-pod resampler works on groups of three 16-bit samples and panics on shorter input.
	if len(data) < 6 || len(data)%2 != 0 {
		return nil, fmt.Errorf("openai tts: status=%d invalid PCM length: %d bytes", resp.StatusCode, len(data))
	}
	return data, nil
}

// awSelectTTS decides the engine for input and logs the decision. legacy is wire-pod's own condition,
// used unchanged when the app configured no tts_service.
func awSelectTTS(input string, legacy bool) string {
	if !awTTSActive() {
		if legacy {
			return awTTSOpenAI
		}
		return awTTSVector
	}
	engine, reason := awChooseTTS(awTTSMode(), input, os.Getenv("OPENAI_KEY"))
	logger.Println(fmt.Sprintf("[tts] engine=%s voice=%s reason=%q", engine, awTTSVoice(), reason))
	if engine == awTTSVector {
		awTTSRecord(engine, reason, nil)
	}
	return engine
}

// awPlaybackError is the robot saying it could not play audio that OpenAI already produced.
type awPlaybackError struct{ msg string }

func (e *awPlaybackError) Error() string { return e.msg }

// awTTSFallback decides what DoSayText does after an OpenAI attempt: fallback=true means speak the reply with
// the robot voice, otherwise return ret. A playback failure on a non-English reply is never sent to the robot
// voice (it reads Portuguese with its English voice, unintelligibly): the chunk is dropped and logged. English,
// and OpenAI itself failing (no key, network), keep the robot-voice fallback.
func awTTSFallback(input string, err error) (fallback bool, ret error) {
	if !awTTSActive() {
		return false, err
	}
	var pb *awPlaybackError
	if errors.As(err, &pb) && !awIsEnglish(input) {
		logger.Println(fmt.Sprintf("[tts] dropping chunk (lang=%s): %s", awLang(input), awRedact(err.Error())))
		awTTSRecord(awTTSOpenAI, "chunk dropped after playback failure", err)
		return false, nil
	}
	awTTSDone(awTTSOpenAI, err)
	return err != nil, err
}

// awTTSDone logs and records the outcome of an OpenAI attempt; a non-nil err means the caller falls back.
func awTTSDone(engine string, err error) {
	if !awTTSActive() {
		return
	}
	if err != nil {
		logger.Println("[tts] engine=robot fallback=true reason=" + fmt.Sprintf("%q", awRedact(err.Error())))
		awTTSRecord(awTTSVector, "fallback after openai failure", err)
		return
	}
	awTTSRecord(engine, "ok", nil)
}

// awAudioStream is the part of the robot's ExternalAudioStreamPlayback stream that awPlayPCM uses.
type awAudioStream interface {
	Send(*vectorpb.ExternalAudioStreamRequest) error
	CloseSend() error
	Recv() (*vectorpb.ExternalAudioStreamResponse, error)
}

// awPlayPCM streams 16 kHz chunks to the robot and waits for its verdict. Unlike the stock player it
// returns send errors and the robot's explicit playback failure. A stream that ends or goes quiet after all
// audio was sent counts as played: falling back to the robot voice then would speak the reply twice. pace is the delay between chunks.
func awPlayPCM(st awAudioStream, chunks [][]byte, pace, wait time.Duration) error {
	send := func(r *vectorpb.ExternalAudioStreamRequest) error { return st.Send(r) }
	if err := send(&vectorpb.ExternalAudioStreamRequest{AudioRequestType: &vectorpb.ExternalAudioStreamRequest_AudioStreamPrepare{
		AudioStreamPrepare: &vectorpb.ExternalAudioStreamPrepare{AudioFrameRate: 16000, AudioVolume: 100}}}); err != nil {
		return fmt.Errorf("robot playback: prepare: %w", err)
	}
	for _, c := range chunks {
		if err := send(&vectorpb.ExternalAudioStreamRequest{AudioRequestType: &vectorpb.ExternalAudioStreamRequest_AudioStreamChunk{
			AudioStreamChunk: &vectorpb.ExternalAudioStreamChunk{AudioChunkSizeBytes: 1024, AudioChunkSamples: c}}}); err != nil {
			return fmt.Errorf("robot playback: chunk: %w", err)
		}
		time.Sleep(pace)
	}
	if err := send(&vectorpb.ExternalAudioStreamRequest{AudioRequestType: &vectorpb.ExternalAudioStreamRequest_AudioStreamComplete{
		AudioStreamComplete: &vectorpb.ExternalAudioStreamComplete{}}}); err != nil {
		return fmt.Errorf("robot playback: complete: %w", err)
	}
	st.CloseSend()
	done := make(chan error, 1)
	go func() {
		for {
			m, err := st.Recv()
			if m.GetAudioStreamPlaybackComplete() != nil {
				done <- nil
				return
			}
			if m.GetAudioStreamPlaybackFailyer() != nil {
				done <- &awPlaybackError{"robot reported audio playback failure"}
				return
			}
			if err != nil {
				if err == io.EOF {
					// All audio was sent and the robot closed the stream without a verdict: it played.
					// An error here would trigger the robot-voice fallback and speak the reply twice.
					logger.Println("[tts] robot closed the stream without confirming playback; treating as played")
					done <- nil
					return
				}
				done <- fmt.Errorf("robot playback: %w", err)
				return
			}
		}
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(wait):
		// Same reason as EOF above: every chunk went out, so a missing verdict must not cause a second voice.
		logger.Println(fmt.Sprintf("[tts] no playback confirmation within %s; treating as played", wait))
		return nil
	}
}

var awSpeakMu sync.Mutex

// awRetryDelay is the pause before the one retry of a failed robot playback.
const awRetryDelay = 700 * time.Millisecond

// awSpeakPCM plays 24 kHz PCM from OpenAI on the robot (aw patch, used instead of the stock player). Streams
// are serialised so a later chunk never opens while the previous one is still playing, and a robot-reported
// playback failure is retried once on a fresh stream.
func awSpeakPCM(robot *vector.Vector, speech []byte) error {
	awSpeakMu.Lock()
	defer awSpeakMu.Unlock()
	chunks := downsample24kTo16k(speech)
	total := 0
	for _, c := range chunks {
		total += len(c)
	}
	wait := pcmLength(make([]byte, total)) + 15*time.Second
	return awRetryPlayback(func() error {
		// The deadline covers Send as well as the wait for the verdict, so a robot that stops reading
		// cannot hold awSpeakMu (and every other reply) forever.
		ctx, cancel := context.WithTimeout(context.Background(), wait+10*time.Second)
		defer cancel()
		st, err := robot.Conn.ExternalAudioStreamPlayback(ctx)
		if err != nil {
			return err
		}
		return awPlayPCM(st, chunks, 25*time.Millisecond, wait)
	}, awRetryDelay)
}

// awRetryPlayback runs play, and once more after delay when the robot reported a playback failure.
func awRetryPlayback(play func() error, delay time.Duration) error {
	err := play()
	var pb *awPlaybackError
	if errors.As(err, &pb) {
		logger.Println("[tts] robot reported playback failure; retrying the stream once")
		time.Sleep(delay)
		err = play()
	}
	return err
}
