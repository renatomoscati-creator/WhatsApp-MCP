package media

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMain lets the test binary stand in for ffmpeg and the engines under
// the arguments the daemon really passes them: see fakeTool.
func TestMain(m *testing.M) {
	if os.Getenv("WHATSAPP_MCP_FAKE_TOOL") == "1" {
		fakeTool()
	}
	os.Exit(m.Run())
}

// fakeAudio is the audio the fake ffmpeg decodes: two seconds.
const fakeAudio = 2 * pcmSecond

// ffmpegPipeHeader is the size of the WAV header ffmpeg writes to a pipe.
const ffmpegPipeHeader = 78

// fakeTool is ffmpeg when its last argument is pipe:1: it writes fakeAudio in
// the format asked for, a WAV with a header as long as ffmpeg's. Otherwise it
// is an engine: it reports its name and the bytes on its stdin, on stdout or,
// as whisper-cli does, in the JSON file -of names.
func fakeTool() {
	args := os.Args[1:]
	if args[len(args)-1] == "pipe:1" {
		switch args[len(args)-2] {
		case "s16le":
		case "wav":
			os.Stdout.Write(make([]byte, ffmpegPipeHeader))
		default:
			os.Exit(2)
		}
		os.Stdout.Write(make([]byte, fakeAudio))
		os.Exit(0)
	}
	in, _ := io.ReadAll(os.Stdin)
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	text := fmt.Sprintf("%s read %d bytes", name, len(in))
	if i := slices.Index(args, "-of"); i >= 0 {
		b, _ := json.Marshal(map[string]any{
			"result":        map[string]string{"language": "it"},
			"transcription": []map[string]string{{"text": text}},
		})
		if err := os.WriteFile(args[i+1]+".json", b, 0o600); err != nil {
			os.Exit(1)
		}
	} else {
		fmt.Println(text)
	}
	os.Exit(0)
}

// Each engine is fed its way: parakeet-cli ffmpeg's samples in a WAV the
// daemon writes, a piece at a time; whisper-cli ffmpeg's own WAV, whole.
func TestRunFeedsEachEngineItsWay(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WHATSAPP_MCP_FAKE_TOOL", "1")
	tools := t.TempDir()
	look := func(name string) (string, error) { return filepath.Join(tools, name), nil }
	for _, tc := range []struct {
		choice, text, lang string
	}{
		{EngineParakeet, fmt.Sprintf("parakeet-cli read %d bytes", len(wavHeader(0))+fakeAudio), ""},
		{EngineWhisper, fmt.Sprintf("whisper-cli read %d bytes", ffmpegPipeHeader+fakeAudio), "it"},
	} {
		tr := &CLITranscriber{Choice: tc.choice, ToolsDir: tools, LookPath: look}
		if err := os.MkdirAll(filepath.Dir(tr.exe()), 0o700); err != nil {
			t.Fatal(err)
		}
		// The engine is the test binary under the engine's name.
		if err := os.Link(self, tr.exe()); err != nil {
			b, err := os.ReadFile(self)
			if err == nil {
				err = os.WriteFile(tr.exe(), b, 0o700)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		text, lang, err := tr.run(ctx, self, filepath.Join(tools, "voice.ogg"), "ogg")
		cancel()
		if err != nil || text != tc.text || lang != tc.lang {
			t.Errorf("%s: %q, lang %q, %v, want %q, lang %q", tc.choice, text, lang, err, tc.text, tc.lang)
		}
	}
}
