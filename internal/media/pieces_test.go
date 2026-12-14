package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// testPCM is seconds of loud noise as 16 kHz mono 16-bit PCM, silent for
// 400 ms from each of the pauses (in seconds).
func testPCM(seconds int, pauses ...int) []byte {
	pcm := make([]byte, seconds*pcmSecond)
	x := uint32(1)
	for i := 0; i < len(pcm); i += 2 {
		x = x*1664525 + 1013904223
		binary.LittleEndian.PutUint16(pcm[i:], uint16(int16(x>>16)/4))
	}
	for _, p := range pauses {
		clear(pcm[p*pcmSecond : p*pcmSecond+pcmSecond*2/5])
	}
	return pcm
}

// shortReads returns at most 4097 bytes a read: an odd count, as a pipe may.
type shortReads struct{ r io.Reader }

func (s shortReads) Read(p []byte) (int, error) { return s.r.Read(p[:min(len(p), 4097)]) }

// cut collects the lengths of the pieces of pcm and checks they are pcm.
func cut(t *testing.T, pcm []byte) []int {
	t.Helper()
	var lengths []int
	var whole []byte
	err := pieces(shortReads{bytes.NewReader(pcm)}, func(p []byte) error {
		lengths = append(lengths, len(p))
		whole = append(whole, p...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(whole, pcm[:len(pcm)&^1]) {
		t.Fatalf("the pieces are not the audio: %d bytes of %d", len(whole), len(pcm))
	}
	return lengths
}

// Long audio is cut in its pauses, so no word is cut in two.
func TestPiecesCutInThePauses(t *testing.T) {
	pauses := []int{100, 220, 340, 460}
	lengths := cut(t, testPCM(600, pauses...))
	if len(lengths) != len(pauses)+1 {
		t.Fatalf("pieces of %v bytes, want %d pieces", lengths, len(pauses)+1)
	}
	at := 0
	for i, p := range pauses {
		at += lengths[i]
		if at <= p*pcmSecond || at >= p*pcmSecond+pcmSecond*2/5 {
			t.Errorf("cut %d is at %.2f s, outside the pause at %d s", i+1, float64(at)/pcmSecond, p)
		}
	}
}

// Audio without a pause is cut all the same, within the bounds.
func TestPiecesBounds(t *testing.T) {
	for _, seconds := range []int{180, 181, 300, 1200} {
		lengths := cut(t, testPCM(seconds))
		for i, n := range lengths {
			last := i == len(lengths)-1
			switch {
			case n%2 != 0:
				t.Errorf("%d s: piece %d splits a sample", seconds, i+1)
			case !last && (n < pieceMin || n > pieceMax):
				t.Errorf("%d s: piece %d is %.2f s", seconds, i+1, float64(n)/pcmSecond)
			case last && (n < pieceTail || n >= pieceMax+pieceTail):
				t.Errorf("%d s: the last piece is %.2f s", seconds, float64(n)/pcmSecond)
			}
		}
		if len(lengths) < 2 {
			t.Errorf("%d s: %d piece", seconds, len(lengths))
		}
	}
}

// Audio shorter than pieceMax+pieceTail is one piece; none is no piece.
func TestPiecesShortAudio(t *testing.T) {
	if lengths := cut(t, testPCM(179)); len(lengths) != 1 {
		t.Errorf("179 s: pieces of %v bytes, want one", lengths)
	}
	if lengths := cut(t, []byte{1, 2, 3}); len(lengths) != 1 || lengths[0] != 2 {
		t.Errorf("3 bytes: pieces of %v bytes, want one of 2", lengths)
	}
	for _, pcm := range [][]byte{nil, {1}} {
		if lengths := cut(t, pcm); len(lengths) != 0 {
			t.Errorf("%d bytes: pieces of %v bytes, want none", len(pcm), lengths)
		}
	}
}

func helper(t *testing.T) (exe string, args func(role string) []string) {
	t.Helper()
	t.Setenv("WHATSAPP_MCP_PIPELINE_HELPER", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe, func(role string) []string { return []string{"-test.run=^TestPipelineHelperProcess$", "--", role} }
}

// The engine runs once for each piece, on a WAV that states its size, and the
// texts come back in order.
func TestTranscribePiecesJoinsTheTexts(t *testing.T) {
	exe, args := helper(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	text, err := transcribePieces(ctx, exe, args("ffmpeg-pcm"), exe, args("engine-measures"))
	if want := "100.25 119.99 120.01 119.99 139.76"; err != nil || text != want {
		t.Fatalf("text %q, %v, want %q", text, err, want)
	}
	// A piece without speech adds nothing, and is no failure.
	text, err = transcribePieces(ctx, exe, args("ffmpeg-pcm"), exe, args("engine-silent"))
	if err != nil || text != "" {
		t.Fatalf("silence: %q, %v", text, err)
	}
	text, err = transcribePieces(ctx, exe, args("ffmpeg-decodes"), exe, args("engine-warns"))
	if err != nil || text != "ok" {
		t.Fatalf("warnings: %q, %v", text, err)
	}
}

// As pipeline does, transcribePieces names the cause: a failing ffmpeg, or
// an engine that fails on a piece, which also ends an ffmpeg still decoding.
func TestTranscribePiecesReportsTheCause(t *testing.T) {
	exe, args := helper(t)
	for _, tc := range []struct {
		ffmpeg, engine, want string
	}{
		{"ffmpeg-fails", "engine-measures", "ffmpeg failed: exit status 1: Invalid data found when processing input"},
		{"ffmpeg-truncated", "engine-measures", "ffmpeg failed: exit status 1: Invalid data found when processing input"},
		{"ffmpeg-truncated", "engine-fails", "ffmpeg failed: exit status 1: Invalid data found when processing input"},
		{"ffmpeg-truncated", "engine-unreadable", "ffmpeg failed: exit status 1: Invalid data found when processing input"},
		{"ffmpeg-pcm", "engine-fails-late", "failed to process audio"},
		{"ffmpeg-pcm", "engine-leaves", "it quit before it read the audio"},
		{"ffmpeg-decodes", "no-such-engine", "start no-such-engine: "},
		{"ffmpeg-empty", "engine-measures", errNoAudio.Error()},
		{"ffmpeg-streams", "engine-fails", "failed to load model"},
		{"ffmpeg-pcm", "engine-fails", "failed to load model"},
		{"ffmpeg-decodes", "engine-unreadable", "failed: read_audio_data: failed to open audio data from stdin (Unknown error); error: failed to read audio file '-'"},
		{"ffmpeg-decodes", "whisper-unreadable", "exit status 11: read_audio_data: failed to open audio data from stdin (Unknown error); error: failed to read audio file '-'; error: 1 input file(s) failed"},
		{"ffmpeg-streams", "engine-quits", "failed to read audio file"},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		engine := exe
		if tc.engine == "no-such-engine" {
			engine = tc.engine
		}
		_, err := transcribePieces(ctx, exe, args(tc.ffmpeg), engine, args(tc.engine))
		if ctx.Err() != nil {
			t.Errorf("%s | %s: did not end", tc.ffmpeg, tc.engine)
		}
		cancel()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s | %s: error %v, want it to name %q", tc.ffmpeg, tc.engine, err, tc.want)
		}
	}
	if _, err := transcribePieces(context.Background(), exe, args("ffmpeg-empty"), exe, args("engine-measures")); !errors.Is(err, errNoAudio) {
		t.Errorf("no audio: error %v", err)
	}
}

// A deadline ends an engine that hangs, and the ffmpeg that waits on it.
func TestTranscribePiecesEndsAtTheDeadline(t *testing.T) {
	exe, args := helper(t)
	for _, ffmpeg := range []string{"ffmpeg-pcm", "ffmpeg-streams", "ffmpeg-decodes"} {
		const deadline = 4 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		start := time.Now()
		_, err := transcribePieces(ctx, exe, args(ffmpeg), exe, args("engine-hangs"))
		took := time.Since(start)
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
		cancel()
		// It ends at the deadline: not before, which is another failure, and
		// not when the engine would.
		if err == nil || !timedOut || took < deadline || took > 30*time.Second {
			t.Errorf("%s: error %v after %s", ffmpeg, err, took.Round(100*time.Millisecond))
		}
	}
}

// The header parakeet-cli reads, byte for byte: 2 s of 16 kHz mono 16-bit PCM.
func TestWAVHeader(t *testing.T) {
	want := []byte{
		'R', 'I', 'F', 'F', 0x24, 0xfa, 0x00, 0x00, 'W', 'A', 'V', 'E',
		'f', 'm', 't', ' ', 16, 0, 0, 0, 1, 0, 1, 0,
		0x80, 0x3e, 0x00, 0x00, 0x00, 0x7d, 0x00, 0x00, 2, 0, 16, 0,
		'd', 'a', 't', 'a', 0x00, 0xfa, 0x00, 0x00,
	}
	if got := wavHeader(64000); !bytes.Equal(got, want) {
		t.Errorf("header % x, want % x", got, want)
	}
}

// Whatever way the reader ends, the pieces are the audio read; a read that
// fails ends pieces with its error, before the last piece.
func TestPiecesReaders(t *testing.T) {
	pcm := testPCM(301)[:301*pcmSecond-1]
	var whole []byte
	collect := func(p []byte) error { whole = append(whole, p...); return nil }
	if err := pieces(iotest.DataErrReader(bytes.NewReader(pcm)), collect); err != nil || !bytes.Equal(whole, pcm[:len(pcm)-1]) {
		t.Errorf("EOF with the last bytes: %d bytes of %d, %v", len(whole), len(pcm), err)
	}
	whole = nil
	broken := errors.New("broken")
	err := pieces(io.MultiReader(bytes.NewReader(pcm), iotest.ErrReader(broken)), collect)
	if !errors.Is(err, broken) || len(whole) >= len(pcm)-pieceTail {
		t.Errorf("failing read: %d bytes of %d, %v", len(whole), len(pcm), err)
	}
}
