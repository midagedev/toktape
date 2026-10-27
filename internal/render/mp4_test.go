package render

import (
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/tui"
)

func TestMP4(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not on PATH; mp4 rendering is an exec of it and cannot be exercised here")
	}
	out := filepath.Join(t.TempDir(), "clip.mp4")
	// Four frames at a small cell: enough for libx264 to produce a real file
	// without rendering a full clip inside a unit test.
	if err := MP4(tui.ExampleTape(), Options{FPS: 2, Duration: 2 * time.Second, FontSize: 10}, out); err != nil {
		t.Fatalf("MP4: %v", err)
	}
	fi, err := os.Stat(out)
	if err != nil {
		t.Fatalf("stat %s: %v", out, err)
	}
	if fi.Size() == 0 {
		t.Error("the mp4 is empty")
	}
}

func TestMP4LeavesNoFramesBehind(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not on PATH")
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "clip.mp4")
	if err := MP4(tui.ExampleTape(), Options{FPS: 2, Duration: time.Second, FontSize: 10}, out); err != nil {
		t.Fatalf("MP4: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The mp4 is the artifact; the PNGs it was built from go to a temporary
	// directory of their own and are removed.
	if len(entries) != 1 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("the output directory holds %v, want only the mp4", names)
	}
}

// TestMP4Soundtrack: the default mp4 has one AAC stereo stream at the
// soundtrack's rate, and its length matches the picture. Mute has no audio
// stream. Blocks a video-only mp4 shipping as the default, a muted render
// that still muxes the WAV, and -shortest hiding a length drift.
func TestMP4Soundtrack(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not on PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe is not on PATH")
	}
	// A short clip on the smallest grid: the assertion is the streams, and a
	// full 1920×1080 example render would only make the probe wait.
	opts := Options{FPS: 30, Duration: time.Second, FontSize: 10, Width: tui.MinWidth, Height: tui.MinHeight}
	tp := tui.ExampleTape()

	t.Run("default", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "clip.mp4")
		if err := MP4(tp, opts, out); err != nil {
			t.Fatal(err)
		}
		streams := probeStreams(t, out)
		audio := 0
		var vDur, aDur float64
		var haveV, haveA bool
		for _, s := range streams {
			switch s.CodecType {
			case "audio":
				audio++
				if s.CodecName != "aac" || s.SampleRate != "48000" || s.Channels != 2 {
					t.Errorf("audio stream = %s %s Hz %d ch, want aac 48000 Hz 2 ch",
						s.CodecName, s.SampleRate, s.Channels)
				}
				if d, err := strconv.ParseFloat(s.Duration, 64); err == nil {
					aDur, haveA = d, true
				}
			case "video":
				if d, err := strconv.ParseFloat(s.Duration, 64); err == nil {
					vDur, haveV = d, true
				}
			}
		}
		if audio != 1 {
			t.Fatalf("%d audio streams, want 1", audio)
		}
		if !haveV || !haveA {
			t.Fatalf("durations video %v audio %v, want both", haveV, haveA)
		}
		if math.Abs(vDur-aDur) >= 0.1 {
			t.Errorf("video %.3fs and audio %.3fs differ by %.3fs", vDur, aDur, math.Abs(vDur-aDur))
		}
	})

	t.Run("mute", func(t *testing.T) {
		opts := opts
		opts.Mute = true
		out := filepath.Join(t.TempDir(), "clip.mp4")
		if err := MP4(tp, opts, out); err != nil {
			t.Fatal(err)
		}
		for _, s := range probeStreams(t, out) {
			if s.CodecType == "audio" {
				t.Fatalf("muted mp4 has an audio stream (%s)", s.CodecName)
			}
		}
	})
}

type probedStream struct {
	CodecType  string `json:"codec_type"`
	CodecName  string `json:"codec_name"`
	SampleRate string `json:"sample_rate"`
	Channels   int    `json:"channels"`
	Duration   string `json:"duration"`
}

func probeStreams(t *testing.T, path string) []probedStream {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_streams", "-of", "json", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var got struct {
		Streams []probedStream `json:"streams"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("ffprobe json: %v\n%s", err, out)
	}
	return got.Streams
}

func TestWithAggReportsAMissingBinaryClearly(t *testing.T) {
	if _, err := exec.LookPath("agg"); err == nil {
		t.Skip("agg is installed; this test pins the message when it is not")
	}
	err := WithAgg([]byte("{\"version\":2}\n"), filepath.Join(t.TempDir(), "out.gif"))
	if err == nil {
		t.Fatal("WithAgg succeeded without agg on PATH")
	}
	// The message has to name the missing tool and the way out of it, or the
	// user is left reading "exec: not found" about a program they never asked
	// for.
	if !strings.Contains(err.Error(), "agg") || !strings.Contains(err.Error(), "GIF") {
		t.Errorf("error is %q, want it to name agg and point at GIF", err)
	}
}

func TestWithAggRejectsAnEmptyRecording(t *testing.T) {
	if _, err := exec.LookPath("agg"); err != nil {
		t.Skip("agg is not on PATH")
	}
	if err := WithAgg(nil, filepath.Join(t.TempDir(), "out.gif")); err == nil {
		t.Error("WithAgg accepted an empty recording")
	}
}
