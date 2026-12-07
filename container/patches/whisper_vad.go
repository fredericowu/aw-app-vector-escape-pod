package wirepod_whisper

// aw patch: end-of-speech detection with a configurable trailing-silence window.
//
// wire-pod's own SpeechRequest.DetectEndOfSpeech ends the utterance after 23 consecutive inactive VAD
// frames (320 bytes = 10 ms each, so 230 ms of silence). An ordinary pause between clauses is longer
// than that, so a long sentence was cut at its first breath and only the first part was transcribed.
// This copy keeps wire-pod's logic and the same >18 active frames precondition, but reads the silence
// window from AW_STT_END_SILENCE_MS.

import (
	"os"
	"strconv"
	"strings"

	"github.com/kercre123/wire-pod/chipper/pkg/logger"
	sr "github.com/kercre123/wire-pod/chipper/pkg/wirepod/speechrequest"
)

const (
	vadFrameMs        = 10   // SplitVAD yields 320-byte chunks: 160 samples at 16 kHz
	defaultEndSilence = 800  // ms; wire-pod's hardcoded value is 230
	minEndSilence     = 100  // ms
	maxEndSilence     = 5000 // ms
	minActiveFrames   = 18   // wire-pod requires more than this many speech frames before it can end
	startActiveFrames = 5
)

// endSilenceFrames returns the number of consecutive silent 10 ms frames that end an utterance.
func endSilenceFrames() int {
	ms := defaultEndSilence
	if v := strings.TrimSpace(os.Getenv("AW_STT_END_SILENCE_MS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			ms = n
		}
	}
	if ms < minEndSilence {
		ms = minEndSilence
	}
	if ms > maxEndSilence {
		ms = maxEndSilence
	}
	return (ms + vadFrameMs - 1) / vadFrameMs // round up: never wait less than configured
}

// vadStep folds one VAD verdict into the frame counters and reports whether speech has ended.
func vadStep(active bool, activeFrames, inactiveFrames *int, maxInactive int) bool {
	if active {
		*activeFrames++
		*inactiveFrames = 0
	} else {
		*inactiveFrames++
	}
	return *inactiveFrames >= maxInactive && *activeFrames > minActiveFrames
}

// awDetectEndOfSpeech is a drop-in for req.DetectEndOfSpeech().
func awDetectEndOfSpeech(req *sr.SpeechRequest) (bool, bool) {
	maxInactive := endSilenceFrames()
	for _, chunk := range sr.SplitVAD(req.LastAudioChunk) {
		active, err := req.VADInst.Process(16000, chunk)
		if err != nil {
			logger.Println("VAD err:")
			logger.Println(err)
			return true, false
		}
		if vadStep(active, &req.ActiveFrames, &req.InactiveFrames, maxInactive) {
			logger.Println("(Bot " + req.Device + ") End of speech detected.")
			return true, true
		}
	}
	if req.ActiveFrames < startActiveFrames {
		return false, false
	}
	return false, true
}
