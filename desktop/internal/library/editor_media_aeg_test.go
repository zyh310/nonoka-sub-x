package library

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Ricori/nonoka-x/desktop/internal/testsupport"
)

func TestAegStreamingExportKeepsRotatedVFRAndAudioOnTheCutClock(t *testing.T) {
	root := t.TempDir()
	service, err := New(filepath.Join(root, "library"))
	if err != nil {
		t.Fatal(err)
	}
	testsupport.UseMediaTools(t, service.root)

	source := filepath.Join(root, "source.mp4")
	rotated := filepath.Join(root, "rotated.mp4")
	runAegExportTestTool(t, "ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "color=c=blue:s=64x40:r=25:d=1.6,drawbox=y=0:w=iw:h=ih/2:color=red:t=fill",
		"-f", "lavfi", "-i", `aevalsrc=if(between(t\,0.32\,0.50)+between(t\,0.74\,0.94)\,0.5*sin(2*PI*1000*t)\,0):s=48000:d=0.95`,
		"-vf", `select=not(eq(mod(n\,5)\,1))`, "-fps_mode", "passthrough",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", source)
	runAegExportTestTool(t, "ffmpeg", "-v", "error",
		"-itsoffset", "0.25", "-display_rotation", "90", "-i", source, "-i", source,
		"-map", "0:v:0", "-map", "1:a:0", "-c", "copy", rotated)

	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cancelledProbe, stopProbe := context.WithCancel(ctx)
	stopProbe()
	if _, err := probeAegExportInput(cancelledProbe, ffprobe, rotated); err == nil || err.Error() != "已取消" {
		t.Fatalf("cancelled input probe returned %v", err)
	}
	video, err := probeAegExportInput(ctx, ffprobe, rotated)
	if err != nil {
		t.Fatal(err)
	}
	if video.width != 40 || video.height != 64 || math.Abs(video.videoOffset-.25) > 1e-6 || !video.hasAudio {
		t.Fatalf("rotated fixture should have a quarter-second video edit and portrait display: %+v", video)
	}
	const id = "loc_001122334455"
	service.entries = []Entry{{ID: id, SourcePath: rotated, Duration: 1.6}}
	frameTimes, err := service.VideoFrameTimes(id)
	if err != nil {
		t.Fatal(err)
	}
	// The final piece falls entirely outside the input audio.
	pieces := []Range{{T0: .025, T1: .195}, {T0: .525, T1: .615}, {T0: 1.065, T1: 1.135}}
	samples, err := planAegFrameSamples(frameTimes, pieces)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	if err := writeAegAudioGraph(work, pieces, video.videoOffset); err != nil {
		t.Fatal(err)
	}
	job := aegEditorExportJob{
		audio: rotated, audioOffset: video.videoOffset, pieces: pieces, hasAudio: true,
		crf: 0, preset: "ultrafast", audioArgs: []string{"-c:a", "aac"},
		container: exportContainers["mp4"], output: filepath.Join(root, "out.mp4"), duration: .330,
	}
	var renderTimes []float64
	composite := func(width, height int, timestamp float64, frame []byte) ([]byte, error) {
		renderTimes = append(renderTimes, timestamp)
		if width != 40 || height != 64 || len(frame) != width*height*4 {
			return nil, errors.New("compositor received coded dimensions instead of rotated dimensions")
		}
		return frame, nil
	}
	if err := service.runAegEditorExport(ctx, ffmpeg, work, rotated, video, frameTimes, samples, composite, job, id); err != nil {
		t.Fatal(err)
	}

	// The first and last frames of each kept interval overlap the cut points.
	wantPTS := []float64{0, .055, .095, .135, .170, .205, .245, .260, .275, .315}
	if !equalFloatSlicesWithin(renderTimes, wantPTS, .001001) {
		t.Fatalf("rendered ASS times = %v, want %v", renderTimes, wantPTS)
	}
	var timing struct {
		Packets []struct {
			PTS string `json:"pts_time"`
		}
		Streams []struct {
			Duration string
		}
	}
	probed := runAegExportTestTool(t, ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=duration:packet=pts_time", "-of", "json", job.output)
	if err := json.Unmarshal(probed, &timing); err != nil {
		t.Fatal(err)
	}
	var pts []float64
	for _, packet := range timing.Packets {
		value, ok := parseAegExportTime(packet.PTS)
		if !ok {
			t.Fatalf("invalid video packet timestamp: %s", packet.PTS)
		}
		pts = append(pts, value)
	}
	if !equalFloatSlicesWithin(pts, wantPTS, .001001) || len(timing.Streams) != 1 || timing.Streams[0].Duration != "0.330000" {
		t.Fatalf("encoded VFR times or final video duration differ: %v, %+v", pts, timing.Streams)
	}

	rgb := runAegExportTestTool(t, ffmpeg, "-v", "error", "-i", job.output,
		"-map", "0:v:0", "-frames:v", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "pipe:1")
	if len(rgb) != 40*64*3 || rgb[0] < 190 || rgb[2] > 40 || rgb[39*3] > 40 || rgb[39*3+2] < 190 {
		t.Fatalf("expected a portrait frame with red on the left and blue on the right")
	}
	pcm := decodeS16LE(runAegExportTestTool(t, ffmpeg, "-v", "error", "-i", job.output,
		"-map", "0:a:0", "-ar", "48000", "-ac", "1", "-f", "s16le", "pipe:1"))
	for _, check := range []struct {
		at   int
		tone bool
	}{{20, false}, {100, true}, {220, true}, {300, false}} {
		start := check.at * 48
		end := start + 480
		if len(pcm) < end {
			t.Fatalf("audio missing at %d ms of the joined clip", check.at)
		}
		var peak int
		for _, sample := range pcm[start:end] {
			peak = max(peak, int(sample), -int(sample))
		}
		if (check.tone && peak < 6000) || (!check.tone && peak > 1000) {
			t.Fatalf("audio peak at %d ms = %d, expected tone = %t", check.at, peak, check.tone)
		}
	}
	audioTimeline := runAegExportTestTool(t, ffprobe, "-v", "error", "-select_streams", "a:0",
		"-show_entries", "packet=pts", "-of", "csv=p=0", job.output)
	previous := int64(-2048)
	for _, line := range strings.Fields(string(audioTimeline)) {
		presentation, err := strconv.ParseInt(strings.TrimRight(line, ","), 10, 64)
		if err != nil || presentation-previous != 1024 {
			t.Fatalf("expected continuous AAC packet timestamps; got %q after %d", line, previous)
		}
		previous = presentation
	}
	entries, err := os.ReadDir(work)
	if err != nil || len(entries) != 1 || entries[0].Name() != "audio_graph.txt" {
		t.Fatalf("streaming export wrote intermediate frames: %v (%v)", entries, err)
	}

	t.Run("preroll and cancellation", func(t *testing.T) {
		preroll := filepath.Join(root, "preroll.mp4")
		runAegExportTestTool(t, ffmpeg, "-v", "error", "-ss", "0.30", "-i", source, "-c", "copy", preroll)
		packets := runAegExportTestTool(t, ffprobe, "-v", "error", "-select_streams", "v:0",
			"-show_entries", "packet=flags", "-of", "csv=p=0", preroll)
		if !strings.Contains(string(packets), "D") {
			t.Fatal("fixture has no discard packets in its MP4 edit-list preroll")
		}
		service.entries[0].SourcePath = preroll
		times, err := service.VideoFrameTimes(id)
		if err != nil {
			t.Fatal(err)
		}
		clip := []Range{{T0: 0, T1: .20}}
		frames, err := planAegFrameSamples(times, clip)
		if err != nil {
			t.Fatal(err)
		}
		input, err := probeAegExportInput(ctx, ffprobe, preroll)
		if err != nil {
			t.Fatal(err)
		}
		prerollJob := aegEditorExportJob{
			pieces: clip, crf: 0, preset: "ultrafast", container: exportContainers["mp4"],
			output: filepath.Join(root, "preroll-out.mp4"), duration: .2,
		}
		identity := func(_, _ int, _ float64, pixels []byte) ([]byte, error) { return pixels, nil }
		if err := service.runAegEditorExport(ctx, ffmpeg, work, preroll, input, times, frames, identity, prerollJob, id); err != nil {
			t.Fatal(err)
		}
		interrupt, stop := context.WithCancel(ctx)
		defer stop()
		prerollJob.output = filepath.Join(root, "failed-encoder.mp4")
		prerollJob.encoder = exportEncoder{
			hardware: true,
			args:     func(int, string) []string { return []string{"-c:v", "invalid-aeg-test-encoder"} },
		}
		if err := service.runAegEditorExport(ctx, ffmpeg, work, preroll, input, times, frames, identity, prerollJob, id); err == nil || !strings.Contains(err.Error(), "invalid-aeg-test-encoder") {
			t.Fatalf("failed encoder returned %v", err)
		}
		prerollJob.encoder = softwareExportEncoder
		prerollJob.output = filepath.Join(root, "cancelled.mp4")
		cancelRender := func(_, _ int, _ float64, pixels []byte) ([]byte, error) {
			stop()
			return pixels, nil
		}
		if err := service.runAegEditorExport(interrupt, ffmpeg, work, preroll, input, times, frames, cancelRender, prerollJob, id); !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted stream returned %v, want context.Canceled", err)
		}
	})
}

func runAegExportTestTool(t *testing.T, tool string, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, tool, args...)
	output, err := command.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("%s: %v: %s", filepath.Base(tool), err, exit.Stderr)
		}
		t.Fatalf("%s: %v", filepath.Base(tool), err)
	}
	return output
}
