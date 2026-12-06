package main

import (
	"context"
	"encoding/binary"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"golang.org/x/net/websocket"
)

// Reference values produced by the edge-tts Python library (generate_sec_ms_gec_v2) for the same instants.
func TestSecMSGECMatchesReference(t *testing.T) {
	for unix, want := range map[int64]string{
		1765000000: "B538F7BBB3CD8361-E46801D7149FAB338E06D8EE425515989069F4E177D2D6E7B0E7B586BD9F1D86",
		1765000299: "732D1B44B1009E72-210486F4C51FB6D2D9B68881AC7F31858CB2440C3CF1D7813C49B647E742EE81",
		1765000300: "732D1B44B1009E72-210486F4C51FB6D2D9B68881AC7F31858CB2440C3CF1D7813C49B647E742EE81",
		1800000000: "99E54519B490BE5C-E162DB0977FBDCB9B86DD8148BF1BCDC3C0303176CE39852A42B415935C20654",
	} {
		if got := secMSGEC(unix); got != want {
			t.Errorf("secMSGEC(%d) = %s, want %s", unix, got, want)
		}
	}
}

func TestSSMLEscapesText(t *testing.T) {
	s := ssmlFor("pt-PT-RaquelNeural", "+10%", "+0Hz", `a <b> & "c"`)
	if !strings.Contains(s, "a &lt;b&gt; &amp; &#34;c&#34;") || !strings.Contains(s, "<voice name='pt-PT-RaquelNeural'>") {
		t.Fatalf("bad ssml: %s", s)
	}
}

func TestDecodeMP3Fixture(t *testing.T) {
	b, err := os.ReadFile("testdata/hello.mp3")
	if err != nil {
		t.Fatal(err)
	}
	pcm, hz, err := decodeMP3(b)
	if err != nil {
		t.Fatal(err)
	}
	if hz != 24000 || len(pcm) < 24000 {
		t.Fatalf("rate %d samples %d", hz, len(pcm))
	}
	if _, _, err := decodeMP3([]byte("not mp3")); err == nil {
		t.Fatal("garbage decoded")
	}
}

// fakeEdge speaks just enough of the Edge TTS protocol to serve the fixture.
func fakeEdge(t *testing.T, requests *[]string, empty bool) {
	t.Helper()
	mp3b, err := os.ReadFile("testdata/hello.mp3")
	if err != nil {
		t.Fatal(err)
	}
	var calls int32
	srv := httptest.NewServer(websocket.Server{Handshake: func(*websocket.Config, *http.Request) error { return nil },
		Handler: func(ws *websocket.Conn) {
			if ws.Request().URL.Query().Get("Sec-MS-GEC") == "" || ws.Request().URL.Query().Get("TrustedClientToken") != edgeToken {
				return
			}
			var cfg, ssml string
			websocket.Message.Receive(ws, &cfg)
			websocket.Message.Receive(ws, &ssml)
			atomic.AddInt32(&calls, 1)
			*requests = append(*requests, ssml)
			if !empty {
				hdr := "X-RequestId:x\r\nPath:audio\r\nContent-Type:audio/mpeg\r\n"
				frame := make([]byte, 2, 2+len(hdr)+len(mp3b))
				binary.BigEndian.PutUint16(frame, uint16(len(hdr)))
				frame = append(append(frame, hdr...), mp3b...)
				websocket.Message.Send(ws, frame)
			}
			websocket.Message.Send(ws, "X-RequestId:x\r\nPath:turn.end\r\n\r\n{}")
		}})
	t.Cleanup(srv.Close)
	old := edgeWSURL
	edgeWSURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	t.Cleanup(func() { edgeWSURL = old })
}

func TestEdgeSynthesize(t *testing.T) {
	var reqs []string
	fakeEdge(t, &reqs, false)
	b, err := edgeSynthesize(context.Background(), "pt-PT-RaquelNeural", "+0%", "+0Hz", "Olá")
	if err != nil || len(b) == 0 {
		t.Fatalf("%v %d", err, len(b))
	}
	if len(reqs) != 1 || !strings.Contains(reqs[0], "Path:ssml") || !strings.Contains(reqs[0], "Olá") {
		t.Fatalf("ssml request %q", reqs)
	}
}

func TestEdgeSynthesizeNoAudio(t *testing.T) {
	var reqs []string
	fakeEdge(t, &reqs, true)
	oldW := edgeRetryWait
	edgeRetryWait = time.Millisecond
	defer func() { edgeRetryWait = oldW }()
	_, err := edgeSynthesize(context.Background(), "xx-XX-NopeNeural", "+0%", "+0Hz", "hi")
	if err == nil || !strings.Contains(err.Error(), "no audio") {
		t.Fatalf("want no-audio error, got %v", err)
	}
	if len(reqs) != edgeAttempts {
		t.Fatalf("made %d attempts, want %d", len(reqs), edgeAttempts)
	}
}

func (f *fakeRobot) ExternalAudioStreamPlayback(st vectorpb.ExternalInterface_ExternalAudioStreamPlaybackServer) error {
	var bytes, rate, vol uint32
	for {
		m, err := st.Recv()
		if err != nil {
			return nil
		}
		if p := m.GetAudioStreamPrepare(); p != nil {
			rate, vol = p.AudioFrameRate, p.AudioVolume
		}
		if c := m.GetAudioStreamChunk(); c != nil {
			bytes += c.AudioChunkSizeBytes
		}
		if m.GetAudioStreamComplete() != nil {
			f.mu.Lock()
			f.played = append(f.played, [3]uint32{rate, vol, bytes})
			f.mu.Unlock()
			f.rec("audio")
			st.Send(&vectorpb.ExternalAudioStreamResponse{AudioResponseType: &vectorpb.ExternalAudioStreamResponse_AudioStreamPlaybackComplete{
				AudioStreamPlaybackComplete: &vectorpb.ExternalAudioStreamPlaybackComplete{}}})
			return nil
		}
	}
}

func TestSayWithVoicePlaysThroughAudioPath(t *testing.T) {
	var reqs []string
	fakeEdge(t, &reqs, false)
	e := newEnv(t, true)
	r := e.call(t, "say_with_voice", map[string]any{"text": "Olá, tudo bem?", "voice": "pt-PT-RaquelNeural", "rate": "+10%", "volume": 40})
	if r.IsError {
		t.Fatalf("%+v", r.Content)
	}
	e.robot.mu.Lock()
	defer e.robot.mu.Unlock()
	if len(e.robot.played) != 1 || e.robot.played[0][0] != 8000 || e.robot.played[0][1] != 40 || e.robot.played[0][2] < 8000 {
		t.Fatalf("played %v", e.robot.played)
	}
	if !strings.Contains(reqs[0], "rate='+10%'") || !strings.Contains(reqs[0], "pt-PT-RaquelNeural") {
		t.Fatalf("ssml %q", reqs[0])
	}
	if len(e.robot.updates) != 0 {
		t.Fatalf("settings were touched: %v", e.robot.updates)
	}
}

func TestSayWithVoiceRejectsBadInput(t *testing.T) {
	e := newEnv(t, true)
	for _, args := range []map[string]any{
		{"text": ""},
		{"text": "x", "voice": "bad voice'><x"},
		{"text": "x", "rate": "fast"},
		{"text": "x", "pitch": "+5"},
		{"text": "x", "volume": 500},
	} {
		if r := e.call(t, "say_with_voice", args); !r.IsError {
			t.Errorf("%v accepted", args)
		}
	}
}

func TestListVoicesFilters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("Sec-MS-GEC") == "" {
			http.Error(w, "no", 403)
			return
		}
		w.Write([]byte(`[{"ShortName":"pt-PT-RaquelNeural","Gender":"Female","Locale":"pt-PT"},{"ShortName":"pt-BR-AntonioNeural","Gender":"Male","Locale":"pt-BR"},{"ShortName":"en-US-AriaNeural","Gender":"Female","Locale":"en-US"}]`))
	}))
	defer srv.Close()
	old := edgeVoiceURL
	edgeVoiceURL = srv.URL
	defer func() { edgeVoiceURL = old }()
	e := newEnv(t, false)
	r := e.call(t, "list_voices", map[string]any{"locale": "pt-PT"})
	if r.IsError || !strings.Contains(r.Content[0].Text, "Raquel") || strings.Contains(r.Content[0].Text, "Antonio") {
		t.Fatalf("%+v", r)
	}
	r = e.call(t, "list_voices", map[string]any{"locale": "pt"})
	if !strings.Contains(r.Content[0].Text, `"count": 2`) {
		t.Fatalf("%+v", r)
	}
}

var _ = time.Second

func TestEdgeSynthesizeStalledUpgradeHonoursContext(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	go func() { // accept and never answer the upgrade
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	old, oldA := edgeWSURL, edgeAttempts
	edgeWSURL, edgeAttempts = "ws://"+lis.Addr().String(), 1
	defer func() { edgeWSURL, edgeAttempts = old, oldA }()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := edgeSynthesize(ctx, "en-US-AriaNeural", "+0%", "+0Hz", "hi"); err == nil {
		t.Fatal("expected an error")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("stalled upgrade held the call for %v", d)
	}
}
