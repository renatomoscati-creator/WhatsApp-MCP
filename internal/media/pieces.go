package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/vukappa4/whatsapp-mcp/internal/childproc"
)

// parakeet-cli's memory grows with the audio it is given at once: 1.6 GB for
// one minute, 2.4 GB for three, 8.7 GB for nine. It is therefore fed pieces
// shorter than pieceMax+pieceTail, one run after the other, so a run stays
// under 2.5 GB however long the audio is. Never hand it a whole file.
//
// Its text is better the more audio it hears at once, so the pieces are as
// long as that memory allows: a voice note of under three minutes is one
// piece.
const (
	pcmRate   = 16000       // samples a second ffmpeg decodes to
	pcmSecond = pcmRate * 2 // bytes a second: mono, 16 bits a sample

	// A cut falls between pieceMin and pieceMax, where the audio is quietest.
	pieceMin = 90 * pcmSecond
	pieceMax = 150 * pcmSecond
	// A cut is made only with pieceTail of audio after pieceMax, so no piece
	// but a whole short audio is shorter than pieceTail.
	pieceTail = 30 * pcmSecond

	// The quietest place is the quietFrames run of frames with the least
	// energy: 300 ms, a pause between words.
	quietFrame  = pcmSecond / 50 // 20 ms
	quietFrames = 15
)

// pieces reads 16 kHz mono 16-bit PCM from r and calls yield with one piece
// after the other, each at most pieceMax long but the last, which is shorter
// than pieceMax+pieceTail. Together the pieces are the whole audio. yield must
// not keep pcm. Only pieceMax+pieceTail of audio is held at a time.
func pieces(r io.Reader, yield func(pcm []byte) error) error {
	buf := make([]byte, 0, pieceMax+pieceTail+64<<10)
	chunk := make([]byte, 64<<10)
	for {
		n, err := r.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if err != nil && err != io.EOF {
			return err
		}
		for len(buf) >= pieceMax+pieceTail {
			cut := pieceMin + quietest(buf[pieceMin:pieceMax])
			// The capacity ends with the piece: the audio after it is not yield's.
			if err := yield(buf[:cut:cut]); err != nil {
				return err
			}
			buf = append(buf[:0], buf[cut:]...)
		}
		if err == io.EOF {
			// Half a sample at the end is no audio.
			if buf = buf[:len(buf)&^1]; len(buf) > 0 {
				return yield(buf)
			}
			return nil
		}
	}
}

// quietest returns the offset in pcm, on a sample, of the middle of its
// quietest quietFrames frames: the last of them when several are as quiet, so
// the piece is as long as it may be.
// pcm holds at least quietFrames frames.
func quietest(pcm []byte) int {
	energy := make([]uint64, len(pcm)/quietFrame)
	for i := range energy {
		frame := pcm[i*quietFrame : (i+1)*quietFrame]
		for j := 0; j < len(frame); j += 2 {
			s := int64(int16(binary.LittleEndian.Uint16(frame[j:])))
			energy[i] += uint64(s * s)
		}
	}
	var sum, least uint64
	first := 0
	for i, e := range energy {
		sum += e
		if i < quietFrames-1 {
			continue
		}
		if i >= quietFrames {
			sum -= energy[i-quietFrames]
		}
		if i == quietFrames-1 || sum <= least {
			least, first = sum, i-quietFrames+1
		}
	}
	return first*quietFrame + quietFrames*quietFrame/2
}

// wavHeader is the header of a WAV file of n bytes of 16 kHz mono 16-bit PCM.
// It states the true sizes, which a WAV that ffmpeg writes to a pipe does not.
func wavHeader(n int) []byte {
	h := make([]byte, 0, 44)
	h = append(h, "RIFF"...)
	h = binary.LittleEndian.AppendUint32(h, uint32(36+n))
	h = append(h, "WAVEfmt "...)
	h = binary.LittleEndian.AppendUint32(h, 16)        // fmt chunk size
	h = binary.LittleEndian.AppendUint16(h, 1)         // PCM
	h = binary.LittleEndian.AppendUint16(h, 1)         // mono
	h = binary.LittleEndian.AppendUint32(h, pcmRate)   // samples a second
	h = binary.LittleEndian.AppendUint32(h, pcmSecond) // bytes a second
	h = binary.LittleEndian.AppendUint16(h, 2)         // bytes a sample
	h = binary.LittleEndian.AppendUint16(h, 16)        // bits a sample
	h = append(h, "data"...)
	return binary.LittleEndian.AppendUint32(h, uint32(n))
}

var errNoAudio = errors.New("ffmpeg decoded no audio")

// ffmpegOutput reads ffmpeg's stdout and ends with ffmpeg's own failure, if
// it failed, in place of io.EOF: the audio's end is then known to be whole
// before its last piece reaches the engine.
type ffmpegOutput struct {
	r    io.Reader
	wait func() error
}

func (o ffmpegOutput) Read(p []byte) (int, error) {
	n, err := o.r.Read(p)
	if err == io.EOF {
		if werr := o.wait(); werr != nil {
			return n, werr
		}
	}
	return n, err
}

// transcribePieces runs ffmpeg once, which decodes to PCM on its stdout, and
// the engine once for each piece of that audio, fed as WAV on stdin. It
// returns the pieces' texts joined by spaces. It reports the cause: an engine
// that fails on a piece is the engine's failure, and an ffmpeg that fails is
// ffmpeg's, whatever the engine would make of the audio it left. One failure
// fails the whole audio: a text with a hole is no transcript.
//
// ffmpeg waits on its full pipe while the engine runs, so it holds the file
// open until the last piece is read: on Windows the file cannot be renamed or
// removed meanwhile.
func transcribePieces(ctx context.Context, ffmpeg string, ffmpegArgs []string, engine string, engineArgs []string) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ff := exec.CommandContext(ctx, ffmpeg, ffmpegArgs...)
	childproc.Background(ff)
	ff.WaitDelay = 5 * time.Second
	ffErr := &tailBuffer{n: 2048}
	ff.Stderr = ffErr
	pcm, err := ff.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := ff.Start(); err != nil {
		return "", fmt.Errorf("start %s: %w", filepath.Base(ffmpeg), err)
	}
	waited := false
	var waitErr error
	wait := func() error {
		if !waited {
			waited = true
			if err := ff.Wait(); err != nil {
				waitErr = fmt.Errorf("ffmpeg failed: %v: %s", err, lastLine(ffErr.String()))
			}
		}
		return waitErr
	}
	// However this ends, with a panic in a piece too, ffmpeg ends and is
	// waited for: after a failing engine it still decodes, blocked on its
	// full pipe.
	defer func() {
		cancel()
		_ = wait()
	}()
	var texts []string
	decoded := false
	err = pieces(ffmpegOutput{pcm, wait}, func(piece []byte) error {
		decoded = true
		out, err := runEngine(ctx, engine, engineArgs, piece)
		if err != nil {
			return err
		}
		// No text is a piece without speech.
		if s := strings.TrimSpace(string(out)); s != "" {
			texts = append(texts, s)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if !decoded {
		return "", errNoAudio
	}
	return strings.Join(texts, " "), nil
}

// runEngine runs the engine on one piece of PCM and returns its stdout. An
// engine that leaves audio unread failed, whatever it reports; audio that
// fits the pipe's own buffer, a second or two, counts as read.
func runEngine(ctx context.Context, engine string, args []string, pcm []byte) ([]byte, error) {
	c := exec.CommandContext(ctx, engine, args...)
	childproc.Background(c)
	c.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	log := &engineLog{tail: tailBuffer{n: 2048}}
	audio := bytes.NewReader(pcm)
	c.Stdin = io.MultiReader(bytes.NewReader(wavHeader(len(pcm))), audio)
	c.Stdout, c.Stderr = &out, log
	if err := c.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", filepath.Base(engine), err)
	}
	err := c.Wait()
	switch {
	case err != nil:
		return nil, fmt.Errorf("%s failed: %v: %s", filepath.Base(engine), err, log.cause())
	case log.failed:
		return nil, fmt.Errorf("%s failed: %s", filepath.Base(engine), log.cause())
	case audio.Len() > 0:
		return nil, fmt.Errorf("%s failed: it quit before it read the audio", filepath.Base(engine))
	}
	return out.Bytes(), nil
}
