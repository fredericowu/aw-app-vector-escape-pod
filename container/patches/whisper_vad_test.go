package wirepod_whisper

import "testing"

// feed runs a pattern of VAD verdicts (true = speech) through vadStep and returns the frame index
// at which speech ended, or -1.
func feed(pattern []bool, maxInactive int) int {
	a, i := 0, 0
	for n, active := range pattern {
		if vadStep(active, &a, &i, maxInactive) {
			return n
		}
	}
	return -1
}

func run(v bool, n int) []bool {
	out := make([]bool, n)
	for k := range out {
		out[k] = v
	}
	return out
}

func TestEndSilenceFramesDefaultsAndClamps(t *testing.T) {
	t.Setenv("AW_STT_END_SILENCE_MS", "")
	if got := endSilenceFrames(); got != defaultEndSilence/vadFrameMs {
		t.Fatalf("default: got %d", got)
	}
	for env, want := range map[string]int{"1200": 120, "5": 10, "999999": 500, "junk": 80, "109": 11} {
		t.Setenv("AW_STT_END_SILENCE_MS", env)
		if got := endSilenceFrames(); got != want {
			t.Fatalf("%q: got %d want %d", env, got, want)
		}
	}
}

// A 400 ms pause inside a sentence ended the utterance under wire-pod's 230 ms window and must not
// under the configured one.
func TestMidSentencePauseDoesNotEndSpeech(t *testing.T) {
	var p []bool
	p = append(p, run(true, 60)...)
	p = append(p, run(false, 40)...) // 400 ms breath
	p = append(p, run(true, 60)...)
	if feed(p, 23) == -1 {
		t.Fatal("sanity: wire-pod's 230 ms window should have cut this utterance")
	}
	t.Setenv("AW_STT_END_SILENCE_MS", "")
	if at := feed(p, endSilenceFrames()); at != -1 {
		t.Fatalf("cut at frame %d inside a sentence", at)
	}
}

func TestTrailingSilenceEndsSpeech(t *testing.T) {
	p := append(run(true, 60), run(false, 200)...)
	if at := feed(p, 80); at != 139 {
		t.Fatalf("want end at frame 139 (80 silent frames after speech), got %d", at)
	}
}

func TestSilenceBeforeSpeechNeverEnds(t *testing.T) {
	if at := feed(run(false, 1000), 80); at != -1 {
		t.Fatalf("ended with no speech at %d", at)
	}
}
