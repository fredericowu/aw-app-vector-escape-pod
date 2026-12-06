package main

// Edge TTS client: the same websocket protocol Microsoft Edge's "Read aloud" uses, with the
// request-signing token (Sec-MS-GEC) ported from the edge-tts Python library. The service only
// answers MP3 (it returns no audio for raw/riff PCM formats), so the stream is decoded in-process
// with a pure-Go MP3 decoder. The pod image has no Python or ffmpeg, which is why this lives here.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/hajimehoshi/go-mp3"
	"golang.org/x/net/websocket"
)

const (
	edgeToken     = "6A5AA1D4EAFF4E9FB37E23D68491D6F4"
	edgeBase      = "speech.platform.bing.com/consumer/speech/synthesize/readaloud"
	edgeChromium  = "143.0.3650.75"
	edgeGECVers   = "2-" + edgeChromium
	edgeOrigin    = "chrome-extension://jdiccldimpdaibmpdkjnbmckianbfold"
	edgeUA        = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36 Edg/143.0.0.0"
	edgeMaxChunk  = 800 // runes per SSML request; the service caps one request at ~4 KB
	edgeMaxAudioS = 30  // seconds of audio per spoken chunk, same cap as play_audio
)

// Overridable in tests.
var (
	edgeWSURL     = "wss://" + edgeBase + "/edge/v1"
	edgeVoiceURL  = "https://" + edgeBase + "/voices/list"
	edgeNow       = time.Now
	edgeAttempts  = 4
	edgeRetryWait = 700 * time.Millisecond
)

// ---- Sec-MS-GEC token (v2) -------------------------------------------------------------------

var (
	sha256Initial = [8]uint32{0x6A09E667, 0xBB67AE85, 0x3C6EF372, 0xA54FF53A, 0x510E527F, 0x9B05688C, 0x1F83D9AB, 0x5BE0CD19}
	sha256State   = [8]uint32{0xFD9FBEA2, 0x91243CE7, 0xBE499094, 0xCD2E1E0A, 0x6C006F49, 0x04BD35AB, 0xFEB0A7E4, 0x03EFFBD2}
	sha256Sched   = [14]uint32{0xEB24BF9E, 0x1558691F, 0xA0C09EE2, 0x0CFA32BA, 0xA622EE8C, 0xD1DD9491, 0xC0DD25A0, 0xF9E70AB6, 0xF0C31573, 0x7058CE4E, 0x7188E606, 0x00E5AB33, 0xD258B060, 0x72766564}
	sha256K       = [64]uint32{
		0x428A2F98, 0x71374491, 0xB5C0FBCF, 0xE9B5DBA5, 0x3956C25B, 0x59F111F1, 0x923F82A4, 0xAB1C5ED5,
		0xD807AA98, 0x12835B01, 0x243185BE, 0x550C7DC3, 0x72BE5D74, 0x80DEB1FE, 0x9BDC06A7, 0xC19BF174,
		0xE49B69C1, 0xEFBE4786, 0x0FC19DC6, 0x240CA1CC, 0x2DE92C6F, 0x4A7484AA, 0x5CB0A9DC, 0x76F988DA,
		0x983E5152, 0xA831C66D, 0xB00327C8, 0xBF597FC7, 0xC6E00BF3, 0xD5A79147, 0x06CA6351, 0x14292967,
		0x27B70A85, 0x2E1B2138, 0x4D2C6DFC, 0x53380D13, 0x650A7354, 0x766A0ABB, 0x81C2C92E, 0x92722C85,
		0xA2BFE8A1, 0xA81A664B, 0xC24B8B70, 0xC76C51A3, 0xD192E819, 0xD6990624, 0xF40E3585, 0x106AA070,
		0x19A4C116, 0x1E376C08, 0x2748774C, 0x34B0BCB5, 0x391C0CB3, 0x4ED8AA4A, 0x5B9CCA4F, 0x682E6FF3,
		0x748F82EE, 0x78A5636F, 0x84C87814, 0x8CC70208, 0x90BEFFFA, 0xA4506CEB, 0xBEF9A3F7, 0xC67178F2,
	}
	cs64Coef = [14][2]uint32{
		{0xE82E91B1, 0xB32700D0}, {0x44DE24C6, 0x88DFF51D}, {0x3BEB65BC, 0x29514038}, {0xC89C5933, 0xB328CBDF},
		{0x8D1EC211, 0xD405B4D5}, {0x314EF5D5, 0x26E55F3C}, {0xE92491B1, 0x607801C6}, {0xF0A5B9D5, 0x82B2C1FB},
		{0x06064CF3, 0xFA51A3DA}, {0xDA79FA60, 0x207CC464}, {0xBED20560, 0x3C3C74F3}, {0x89F9C9F8, 0xD2D14B61},
		{0x35FA38C6, 0xBB04A2C1}, {0xCB49E3C6, 0xC5626167},
	}
)

const (
	sha256Adjust       = 0xC9DC06A7
	sha256Sigma0Adjust = 0x059C0B80
	sha256Sigma1Adjust = 0x000B92C0
	cs64Factor         = 0x82893933
	cs64Adjust0        = 0xF2F90B1A
	cs64Adjust1        = 0x0B1A0000
)

func rotr(x uint32, n uint) uint32 { return x>>n | x<<(32-n) }
func rol16(x uint32) uint32        { return x<<16 | x>>16 }
func sigma0(x uint32) uint32       { return rotr(x, 7) ^ rotr(x, 18) ^ (x >> 3) }
func sigma1(x uint32) uint32       { return rotr(x, 17) ^ rotr(x, 19) ^ (x >> 10) }

func expandSchedule(w []uint32, first int) []uint32 {
	for i := first; i < 64; i++ {
		w = append(w, sigma1(w[i-2])+w[i-7]+sigma0(w[i-15])+w[i-16])
	}
	return w
}

func sha256Rounds(st [8]uint32, w []uint32, first int) [8]uint32 {
	k := sha256K
	if first == 14 {
		k[14] = sha256Adjust
	}
	a, b, c, d, e, f, g, h := st[0], st[1], st[2], st[3], st[4], st[5], st[6], st[7]
	for i := first; i < 64; i++ {
		t1 := h + (rotr(e, 6) ^ rotr(e, 11) ^ rotr(e, 25)) + (g ^ (e & (f ^ g))) + k[i] + w[i]
		t2 := (rotr(a, 2) ^ rotr(a, 13) ^ rotr(a, 22)) + ((a & b) | (c & (a | b)))
		a, b, c, d, e, f, g, h = t1+t2, a, b, c, d+t1, e, f, g
	}
	return [8]uint32{a, b, c, d, e, f, g, h}
}

func sha256Init(data []byte) [8]uint32 {
	w := make([]uint32, 14, 64)
	w = append(w, uint32(data[0])<<16|uint32(data[1])<<8|uint32(data[2]))
	w = append(w, binary.BigEndian.Uint32(data[3:7]))
	for i := 16; i < 30; i++ {
		v := sha256Sched[i-16]
		if i-2 >= 14 {
			s := sigma1(w[i-2])
			if i == 16 {
				s ^= sha256Sigma1Adjust
			}
			v += s
		}
		if i-7 >= 14 {
			v += w[i-7]
		}
		if i-15 >= 14 {
			s := sigma0(w[i-15])
			if i == 29 {
				s ^= sha256Sigma0Adjust
			}
			v += s
		}
		w = append(w, v)
	}
	w = append(w, sigma1(w[28])+w[23]+sigma0(w[15])+w[14]+sha256Adjust-sha256K[14])
	w = expandSchedule(w, 31)
	work := sha256Rounds(sha256State, w, 14)
	var out [8]uint32
	for i := range out {
		out[i] = sha256Initial[i] + work[i]
	}
	return out
}

func tokenSHA256(data []byte) []byte {
	length := 57 + len(data)
	padded := append([]byte{}, data[7:]...)
	padded = append(padded, 0x80)
	padded = append(padded, make([]byte, ((55-length)%64+64)%64)...)
	var l [8]byte
	binary.BigEndian.PutUint64(l[:], uint64(length)*8)
	padded = append(padded, l[:]...)
	st := sha256Init(data[:7])
	for off := 0; off < len(padded); off += 64 {
		w := make([]uint32, 16, 64)
		for i := range w {
			w[i] = binary.BigEndian.Uint32(padded[off+4*i:])
		}
		w = expandSchedule(w, 16)
		work := sha256Rounds(st, w, 0)
		for i := range st {
			st[i] += work[i]
		}
	}
	out := make([]byte, 32)
	for i, v := range st {
		binary.BigEndian.PutUint32(out[4*i:], v)
	}
	return out
}

func tokenCS64(data, digest []byte) (uint32, uint32) {
	keyA := binary.LittleEndian.Uint32(digest[0:4]) | 1
	keyB := binary.LittleEndian.Uint32(digest[4:8]) | 1
	factors := [2]uint32{keyA * cs64Factor, keyB * cs64Factor}
	var terms, offsets []uint32
	for i, c := range cs64Coef {
		terms = append(terms, c[0]*factors[i%2])
		offsets = append(offsets, c[1])
	}
	buf := append([]byte{0}, data...)
	for len(buf)%8 != 0 { // zero-pad to an even number of 32-bit words
		buf = append(buf, 0)
	}
	for i := 0; i < len(buf)/4; i++ {
		word := binary.LittleEndian.Uint32(buf[4*i:])
		var term, off uint32
		if i%2 == 0 {
			term, off = word*keyA, rol16(word)*0xEF0569FB
		} else {
			term, off = word*keyB, rol16(word)*0xC31713DB
		}
		if i == 0 {
			term += cs64Adjust0 * factors[0]
			off += cs64Adjust1
		}
		terms = append(terms, term)
		offsets = append(offsets, off)
	}
	var swapAcc, swapLast, state, acc uint32
	for i := 0; i < len(terms); i += 2 {
		x, y := terms[i], terms[i+1]
		t := rol16(offsets[i] + x)
		q := t * 0x76F50F34
		swapAcc += rol16(q)*0xC3EFEA97 + q
		t = rol16(offsets[i+1] + y)
		q = t * 0x1881CE3C
		swapLast = rol16(q)*0x35BD1EC9 + q
		swapAcc += swapLast

		state = state*keyA + x
		state = rol16(state) * 0xCF98B111
		state = rol16(state) * 0x87085B9F
		state = rol16(state) * 0x12CEB96D
		state = rol16(state) * 0x257E1D83
		acc += state
		t = state*keyB + y
		t = rol16(t) * 0xA27416F5
		t = rol16(t) * 0xD38396FF
		state = rol16(rol16(t)*0x7C932B89) * 0xBFA49F69
		acc += state
	}
	return swapLast ^ state, swapAcc ^ acc
}

// secMSGEC is the request-signing token for a unix time (seconds), rounded down to 5 minutes.
func secMSGEC(unix int64) string {
	ticks := (unix + 11644473600) / 300 * 300 * 10000000
	data := []byte(fmt.Sprintf("%d%s", ticks, edgeToken))
	digest := tokenSHA256(data)
	a, b := tokenCS64(data, digest)
	var cs [8]byte
	binary.LittleEndian.PutUint32(cs[0:], a)
	binary.LittleEndian.PutUint32(cs[4:], b)
	return strings.ToUpper(hex.EncodeToString(cs[:])) + "-" + strings.ToUpper(hex.EncodeToString(digest))
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- Parameters ------------------------------------------------------------------------------

var (
	voiceRe = regexp.MustCompile(`^[A-Za-z]{2,3}-[A-Za-z0-9-]{2,60}$`)
	rateRe  = regexp.MustCompile(`^[+-]\d{1,3}%$`)
	pitchRe = regexp.MustCompile(`^[+-]\d{1,3}(Hz|%)$`)
)

func ssmlFor(voice, rate, pitch, text string) string {
	var esc bytes.Buffer
	xml.EscapeText(&esc, []byte(text))
	return "<speak version='1.0' xmlns='http://www.w3.org/2001/10/synthesis' xml:lang='en-US'>" +
		"<voice name='" + voice + "'><prosody pitch='" + pitch + "' rate='" + rate + "' volume='+0%'>" +
		esc.String() + "</prosody></voice></speak>"
}

func jsDate() string {
	return edgeNow().UTC().Format("Mon Jan 02 2006 15:04:05") + " GMT+0000 (Coordinated Universal Time)"
}

// ---- Synthesis -------------------------------------------------------------------------------

// edgeSynthesize returns the MP3 bytes for one piece of text. The service intermittently resets the
// connection or ends a turn with no audio (observed on identical requests), so a few attempts are made.
func edgeSynthesize(ctx context.Context, voice, rate, pitch, text string) ([]byte, error) {
	var err error
	for attempt := 0; attempt < edgeAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(edgeRetryWait):
			}
		}
		var b []byte
		if b, err = edgeSynthesizeOnce(ctx, voice, rate, pitch, text); err == nil {
			return b, nil
		}
	}
	return nil, err
}

func edgeSynthesizeOnce(ctx context.Context, voice, rate, pitch, text string) ([]byte, error) {
	u := fmt.Sprintf("%s?TrustedClientToken=%s&ConnectionId=%s&Sec-MS-GEC=%s&Sec-MS-GEC-Version=%s",
		edgeWSURL, edgeToken, randHex(16), secMSGEC(edgeNow().Unix()), edgeGECVers)
	cfg, err := websocket.NewConfig(u, edgeOrigin)
	if err != nil {
		return nil, err
	}
	cfg.Header.Set("Pragma", "no-cache")
	cfg.Header.Set("Cache-Control", "no-cache")
	cfg.Header.Set("User-Agent", edgeUA)
	cfg.Header.Set("Accept-Language", "en-US,en;q=0.9")
	cfg.Header.Set("Cookie", "muid="+strings.ToUpper(randHex(16))+";")
	cfg.Dialer = &net.Dialer{Timeout: 15 * time.Second}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
	}
	// The pinned x/net client has no context support and its upgrade read has no deadline, so run the
	// dial in a goroutine and abandon it (closing a late connection) when the context ends.
	type dialed struct {
		ws  *websocket.Conn
		err error
	}
	ch := make(chan dialed, 1)
	go func() { ws, err := websocket.DialConfig(cfg); ch <- dialed{ws, err} }()
	var ws *websocket.Conn
	select {
	case <-ctx.Done():
		go func() {
			if d := <-ch; d.ws != nil {
				d.ws.Close()
			}
		}()
		return nil, fmt.Errorf("edge tts: connect: %w", ctx.Err())
	case d := <-ch:
		if d.err != nil {
			return nil, fmt.Errorf("edge tts: connect: %w", d.err)
		}
		ws = d.ws
	}
	defer ws.Close()
	dl, _ := ctx.Deadline()
	ws.SetDeadline(dl)
	defer context.AfterFunc(ctx, func() { ws.Close() })()

	cfgMsg := "X-Timestamp:" + jsDate() + "\r\nContent-Type:application/json; charset=utf-8\r\nPath:speech.config\r\n\r\n" +
		`{"context":{"synthesis":{"audio":{"metadataoptions":{"sentenceBoundaryEnabled":"false","wordBoundaryEnabled":"false"},"outputFormat":"audio-24khz-48kbitrate-mono-mp3"}}}}` + "\r\n"
	if err := websocket.Message.Send(ws, cfgMsg); err != nil {
		return nil, fmt.Errorf("edge tts: send config: %w", err)
	}
	ssml := "X-RequestId:" + randHex(16) + "\r\nContent-Type:application/ssml+xml\r\nX-Timestamp:" + jsDate() + "Z\r\nPath:ssml\r\n\r\n" +
		ssmlFor(voice, rate, pitch, text)
	if err := websocket.Message.Send(ws, ssml); err != nil {
		return nil, fmt.Errorf("edge tts: send ssml: %w", err)
	}
	var audio bytes.Buffer
	for {
		var msg []byte
		if err := websocket.Message.Receive(ws, &msg); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("edge tts: receive: %w", err)
		}
		// Text frames and binary frames both arrive as []byte; binary ones start with a 2-byte header length.
		if len(msg) >= 2 {
			if hl := int(binary.BigEndian.Uint16(msg)); hl <= len(msg)-2 && bytes.Contains(msg[2:2+hl], []byte("Path:audio")) {
				audio.Write(msg[2+hl:])
				continue
			}
		}
		if bytes.Contains(msg, []byte("Path:turn.end")) {
			break
		}
	}
	if audio.Len() == 0 {
		return nil, fmt.Errorf("edge tts: no audio received for voice %q (is the voice name valid? see list_voices)", voice)
	}
	return audio.Bytes(), nil
}

// decodeMP3 returns mono 16-bit samples and the sample rate.
func decodeMP3(b []byte) ([]int16, int, error) {
	d, err := mp3.NewDecoder(bytes.NewReader(b))
	if err != nil {
		return nil, 0, fmt.Errorf("decode mp3: %w", err)
	}
	raw, err := io.ReadAll(d) // 16-bit LE stereo (left=right for mono sources)
	if err != nil {
		return nil, 0, fmt.Errorf("decode mp3: %w", err)
	}
	n := len(raw) / 4
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		l := int(int16(binary.LittleEndian.Uint16(raw[4*i:])))
		r := int(int16(binary.LittleEndian.Uint16(raw[4*i+2:])))
		out[i] = int16((l + r) / 2)
	}
	return out, d.SampleRate(), nil
}

// ---- Voice list ------------------------------------------------------------------------------

type edgeVoice struct {
	Name         string `json:"Name"`
	ShortName    string `json:"ShortName"`
	Gender       string `json:"Gender"`
	Locale       string `json:"Locale"`
	FriendlyName string `json:"FriendlyName"`
}

func edgeVoices(ctx context.Context) ([]edgeVoice, error) {
	u := fmt.Sprintf("%s?trustedclienttoken=%s&Sec-MS-GEC=%s&Sec-MS-GEC-Version=%s", edgeVoiceURL, edgeToken, secMSGEC(edgeNow().Unix()), edgeGECVers)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", edgeUA)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Authority", "speech.platform.bing.com")
	req.Header.Set("Cookie", "muid="+strings.ToUpper(randHex(16))+";")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("edge tts: voices: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("edge tts: voices: HTTP %d", resp.StatusCode)
	}
	var v []edgeVoice
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&v); err != nil {
		return nil, fmt.Errorf("edge tts: voices: %w", err)
	}
	return v, nil
}
