package library

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Ricori/nonoka-x/desktop/internal/managedtools"
)

// FrameCompositor burns an editor's already output-time-mapped ASS into one
// decoded presentation frame. Aeg supplies the pinned VSFilterMod renderer.
type FrameCompositor func(width, height int, seconds float64, frame []byte) ([]byte, error)
type AegRendererFactory func() (FrameCompositor, func(), error)

type aegFrameSample struct {
	frameIndex int
	seconds    float64
	duration   float64
}

// ExportAegVideoPieces renders and encodes the current Aeg ASS snapshot. The
// package function keeps the callback out of Wails' service binding surface.
func ExportAegVideoPieces(
	service *Service,
	id, defaultName string,
	pieces []Range,
	crf int,
	preset string,
	scaleH int,
	abr, container string,
	gpu bool,
	prepareRenderer AegRendererFactory,
) (ExportResult, error) {
	if service == nil || prepareRenderer == nil {
		return ExportResult{}, errors.New("Aeg video compositor is unavailable")
	}
	return service.exportAegVideoPieces(id, defaultName, pieces, crf, preset, scaleH, abr, container, gpu, prepareRenderer)
}

func (s *Service) exportAegVideoPieces(
	id, defaultName string,
	pieces []Range,
	crf int,
	preset string,
	scaleH int,
	abr, container string,
	gpu bool,
	prepareRenderer AegRendererFactory,
) (ExportResult, error) {
	if !validID(id) || len(pieces) == 0 || prepareRenderer == nil {
		return ExportResult{}, errors.New("invalid Aeg video export request")
	}
	entry, err := s.entryByID(id)
	if err != nil {
		return ExportResult{}, err
	}
	if entry.AudioOnly {
		return ExportResult{}, errAudioOnlyExport
	}
	videoSource := s.cachedPath(id)
	if videoSource == "" {
		videoSource = entry.SourcePath
	}
	if !fileExists(videoSource) {
		return ExportResult{}, errors.New("local media is unavailable")
	}
	pieces = joinPieces(normalizePieces(pieces, entry.Duration))
	if len(pieces) == 0 {
		return ExportResult{}, errors.New("video export range is empty")
	}
	if crf < 0 || crf > 51 {
		crf = 21
	}
	if !editorExportPresets[preset] {
		preset = "medium"
	}
	if scaleH != 0 && (scaleH < 240 || scaleH > 4320) {
		scaleH = 0
	}
	format := exportContainerFor(container)
	audioSource := exportAudioSource(entry, videoSource)
	audioArgs := editorExportAudioArgs(abr, format, len(pieces) > 1)

	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if s.exportCancels == nil {
		s.exportCancels = make(map[string]context.CancelFunc)
	}
	if _, running := s.exportCancels[id]; running {
		s.mu.Unlock()
		cancel()
		return ExportResult{}, errors.New("video export is already running")
	}
	s.exportCancels[id] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.exportCancels, id)
		s.mu.Unlock()
		cancel()
	}()
	composite, closeRenderer, err := prepareRenderer()
	if err != nil {
		return ExportResult{}, err
	}
	if closeRenderer != nil {
		defer closeRenderer()
	}
	if composite == nil {
		return ExportResult{}, errors.New("Aeg video compositor is unavailable")
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return ExportResult{}, errors.New("已取消")
	}

	app, window := s.exportDialogWindow()
	if app == nil || window == nil {
		return ExportResult{}, errors.New("application window is not ready")
	}
	name := strings.TrimSpace(filepath.Base(defaultName))
	if name == "" || name == "." {
		name = strings.TrimSuffix(entry.Title, filepath.Ext(entry.Title)) + " - 字幕"
	}
	name = exportFileName(name, format)
	output, err := app.Dialog.SaveFile().SetFilename(name).AddFilter(format.label, "*"+format.ext).AttachToWindow(window).PromptForSingleSelection()
	if dialogCancelled(err) {
		err = nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return ExportResult{}, errors.New("已取消")
	}
	if err != nil || output == "" {
		return ExportResult{}, err
	}
	if !strings.EqualFold(filepath.Ext(output), format.ext) {
		output += format.ext
	}
	if samePath(videoSource, output) || samePath(audioSource, output) {
		return ExportResult{}, errors.New("export destination must not overwrite source video")
	}

	ffmpeg, err := managedtools.Find(s.root, "ffmpeg")
	if err != nil {
		return ExportResult{}, errors.New("ffmpeg is required to export embedded subtitles")
	}
	work, err := os.MkdirTemp(filepath.Join(s.root, "temporary"), "aeg-export-")
	if err != nil {
		if mkErr := os.MkdirAll(filepath.Join(s.root, "temporary"), 0o700); mkErr != nil {
			return ExportResult{}, mkErr
		}
		work, err = os.MkdirTemp(filepath.Join(s.root, "temporary"), "aeg-export-")
	}
	if err != nil {
		return ExportResult{}, err
	}
	defer os.RemoveAll(work)

	frameTimes, err := s.VideoFrameTimes(id)
	if err != nil {
		return ExportResult{}, err
	}
	probe, err := managedtools.Find(s.root, "ffprobe")
	if err != nil {
		return ExportResult{}, errors.New("ffprobe is required to export embedded subtitles")
	}
	video, err := probeAegExportInput(ctx, probe, videoSource)
	if err != nil {
		return ExportResult{}, err
	}
	samples, err := planAegFrameSamples(frameTimes, pieces)
	if err != nil {
		return ExportResult{}, err
	}

	audio := video
	if !samePath(videoSource, audioSource) {
		audio, err = probeAegExportInput(ctx, probe, audioSource)
		if err != nil {
			return ExportResult{}, err
		}
	}
	if audio.hasAudio && len(pieces) > 1 {
		if err := writeAegAudioGraph(work, pieces, audio.videoOffset); err != nil {
			return ExportResult{}, err
		}
	}

	partial := output + ".part" + format.ext
	jobID := "exp_" + id
	duration := piecesDuration(pieces)
	var used exportEncoder
	var failures []string
	for _, encoder := range s.exportEncoders(gpu) {
		if err := ctx.Err(); err != nil {
			return ExportResult{}, errors.New("已取消")
		}
		_ = os.Remove(partial)
		s.emitMediaProgress(MediaProgress{ID: jobID, Stage: "export", Phase: "render", Total: duration, Encoder: encoder.label, Output: output})
		job := aegEditorExportJob{
			audio: audioSource, pieces: pieces, hasAudio: audio.hasAudio, audioOffset: audio.videoOffset,
			scaleH: scaleH, crf: crf, preset: preset, encoder: encoder, audioArgs: audioArgs,
			container: format, output: partial, duration: duration,
		}
		runErr := s.runAegEditorExport(ctx, ffmpeg, work, videoSource, video, frameTimes, samples, composite, job, jobID)
		if runErr == nil {
			used = encoder
			break
		}
		_ = os.Remove(partial)
		if errors.Is(ctx.Err(), context.Canceled) {
			return ExportResult{}, errors.New("已取消")
		}
		var frameErr aegExportFrameError
		if errors.As(runErr, &frameErr) {
			return ExportResult{}, fmt.Errorf("export video: %w", frameErr)
		}
		message := runErr.Error()
		if format.name == "mp4" && abr == "copy" && strings.Contains(message, "not currently supported in container") {
			return ExportResult{}, errors.New("源音轨的编码放不进 MP4，请改用 MKV 容器，或改为重新编码音频")
		}
		failures = append(failures, encoder.label+": "+message)
	}
	if used.args == nil {
		return ExportResult{}, fmt.Errorf("export video: %s", strings.TrimPrefix(failures[len(failures)-1], softwareExportEncoder.label+": "))
	}
	s.rememberExportEncoder(used)
	s.emitMediaProgress(MediaProgress{ID: jobID, Stage: "export", Phase: "encode", Done: duration, Total: duration, Encoder: used.label})
	if err := os.Rename(partial, output); err != nil {
		_ = os.Remove(partial)
		return ExportResult{}, err
	}
	stat, err := os.Stat(output)
	if err != nil {
		return ExportResult{}, err
	}
	return ExportResult{Path: output, Size: stat.Size(), Encoder: used.label}, nil
}

func planAegFrameSamples(frameTimes []float64, pieces []Range) ([]aegFrameSample, error) {
	if len(frameTimes) == 0 || len(pieces) == 0 {
		return nil, errors.New("video frame index is empty")
	}
	samples := make([]aegFrameSample, 0)
	outputOffset := 0.0
	for _, piece := range pieces {
		if !finite(piece.T0) || !finite(piece.T1) || piece.T0 < 0 || piece.T1 <= piece.T0 {
			return nil, errors.New("invalid Aeg video export range")
		}
		first := sort.SearchFloat64s(frameTimes, piece.T0)
		if first == len(frameTimes) {
			first = len(frameTimes) - 1
		} else if frameTimes[first] > piece.T0 && first > 0 {
			first--
		}
		added := false
		for index := first; index < len(frameTimes) && frameTimes[index] < piece.T1; index++ {
			start := math.Max(piece.T0, frameTimes[index])
			end := piece.T1
			if index+1 < len(frameTimes) {
				end = math.Min(end, frameTimes[index+1])
			}
			if end <= start {
				continue
			}
			samples = append(samples, aegFrameSample{
				frameIndex: index,
				seconds:    outputOffset + start - piece.T0,
				duration:   end - start,
			})
			added = true
		}
		if !added {
			return nil, errors.New("video export range contains no decoded frames")
		}
		outputOffset += piece.T1 - piece.T0
	}
	return samples, nil
}

type aegExportInput struct {
	width, height int
	videoOffset   float64
	hasAudio      bool
}

// FFmpeg auto-rotates the decoder output, but ffprobe reports coded dimensions.
// The audio seek origin is the container start, whereas the Aeg frame index
// and ASS start at the first video presentation time (including MP4 edits).
func probeAegExportInput(ctx context.Context, ffprobe, path string) (aegExportInput, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command := exec.CommandContext(probeCtx, ffprobe, "-v", "error", "-show_entries",
		"format=start_time:stream=codec_type,width,height,start_time:stream_side_data=rotation", "-of", "json", path)
	configureMediaCommand(command)
	output, err := command.Output()
	if errors.Is(ctx.Err(), context.Canceled) {
		return aegExportInput{}, errors.New("已取消")
	}
	if err != nil {
		if probeCtx.Err() != nil {
			err = probeCtx.Err()
		}
		return aegExportInput{}, fmt.Errorf("probe Aeg export input: %w", err)
	}
	var info struct {
		Format struct {
			Start string `json:"start_time"`
		} `json:"format"`
		Streams []struct {
			Type     string `json:"codec_type"`
			Width    int    `json:"width"`
			Height   int    `json:"height"`
			Start    string `json:"start_time"`
			SideData []struct {
				Rotation float64 `json:"rotation"`
			} `json:"side_data_list"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &info); err != nil {
		return aegExportInput{}, fmt.Errorf("decode Aeg export input: %w", err)
	}
	var result aegExportInput
	for _, stream := range info.Streams {
		if stream.Type == "audio" {
			result.hasAudio = true
		}
		if stream.Type != "video" || result.width != 0 {
			continue
		}
		result.width, result.height = stream.Width, stream.Height
		if videoStart, ok := parseAegExportTime(stream.Start); ok {
			formatStart, _ := parseAegExportTime(info.Format.Start)
			result.videoOffset = max(0, videoStart-formatStart)
		}
		for _, data := range stream.SideData {
			if math.Abs(math.Abs(math.Remainder(data.Rotation, 180))-90) < 1 {
				result.width, result.height = result.height, result.width
				break
			}
		}
	}
	return result, nil
}

func parseAegExportTime(value string) (float64, bool) {
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || !finite(parsed) {
		return 0, false
	}
	return parsed, true
}

type aegFramePipeError struct{ error }
type aegExportFrameError struct{ error }

func (s *Service) runAegEditorExport(
	ctx context.Context,
	ffmpeg, work, source string,
	video aegExportInput,
	frameTimes []float64,
	samples []aegFrameSample,
	composite FrameCompositor,
	job aegEditorExportJob,
	jobID string,
) error {
	encodeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	command := exec.CommandContext(encodeCtx, ffmpeg, buildAegEditorExportArgs(job, video, samples[len(samples)-1])...)
	command.Dir = work
	configureMediaCommand(command)
	stdin, err := command.StdinPipe()
	if err != nil {
		return err
	}
	defer stdin.Close()
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		return err
	}

	renderErr := s.renderAegFrames(ctx, ffmpeg, source, video.width, video.height,
		frameTimes, samples, composite, stdin, job.duration, jobID)
	var writeErr aegFramePipeError
	if renderErr != nil && !errors.As(renderErr, &writeErr) {
		cancel()
	}
	_ = stdin.Close()
	if renderErr == nil {
		s.emitMediaProgress(MediaProgress{ID: jobID, Stage: "export", Phase: "encode",
			Done: job.duration, Total: job.duration, Encoder: job.encoder.label})
	}
	encodeErr := command.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if renderErr != nil && !errors.As(renderErr, &writeErr) {
		return aegExportFrameError{renderErr}
	}
	if encodeErr != nil {
		if message := strings.TrimSpace(stderr.String()); message != "" {
			return errors.New(message)
		}
		return encodeErr
	}
	return renderErr
}

func (s *Service) renderAegFrames(
	ctx context.Context,
	ffmpeg, source string,
	width, height int,
	frameTimes []float64,
	samples []aegFrameSample,
	composite FrameCompositor,
	output io.Writer,
	totalDuration float64,
	jobID string,
) error {
	frameBytes := int64(width) * int64(height) * 4
	if width <= 0 || height <= 0 || frameBytes <= 0 || frameBytes > 256<<20 {
		return errors.New("invalid video frame dimensions")
	}
	if err := writeAegFrameStreamHeader(output, width, height); err != nil {
		return aegFramePipeError{err}
	}

	decodeCtx, decodeCancel := context.WithCancel(ctx)
	defer decodeCancel()
	expectedFrames := len(frameTimes)
	decodeArgs := []string{"-v", "error", "-nostdin", "-i", source, "-map", "0:v:0",
		"-fps_mode", "passthrough", "-pix_fmt", "bgr0", "-f", "rawvideo"}
	// When the last kept piece ends early, never decode the unused tail.
	if lastFrame := samples[len(samples)-1].frameIndex + 1; lastFrame < expectedFrames {
		expectedFrames = lastFrame
		decodeArgs = append(decodeArgs, "-frames:v", strconv.Itoa(expectedFrames))
	}
	command := exec.CommandContext(decodeCtx, ffmpeg, append(decodeArgs, "pipe:1")...)
	configureMediaCommand(command)
	stdout, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		return err
	}
	defer stdout.Close()
	commandWaited := false
	defer func() {
		if !commandWaited {
			decodeCancel()
			_ = command.Wait()
		}
	}()

	frame := make([]byte, int(frameBytes))
	frameIndex, sampleIndex := 0, 0
	lastProgress := time.Time{}
	for {
		_, readErr := io.ReadFull(stdout, frame)
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("decode source video frame: %w", readErr)
		}
		if frameIndex >= expectedFrames {
			return errors.New("decoded video frame count differs from the indexed source")
		}
		for sampleIndex < len(samples) && samples[sampleIndex].frameIndex == frameIndex {
			if err := ctx.Err(); err != nil {
				return err
			}
			sample := samples[sampleIndex]
			composited, err := composite(width, height, sample.seconds, frame)
			if err != nil {
				return fmt.Errorf("VSFilterMod frame composition: %w", err)
			}
			if len(composited) != len(frame) {
				return errors.New("VSFilterMod returned an invalid video frame")
			}
			if err := writeAegFrameStreamSample(output, sample, composited); err != nil {
				return aegFramePipeError{err}
			}
			sampleIndex++
			if sampleIndex == len(samples) || time.Since(lastProgress) >= 150*time.Millisecond {
				done := min(totalDuration, sample.seconds+sample.duration)
				s.emitMediaProgress(MediaProgress{ID: jobID, Stage: "export", Phase: "render", Done: done, Total: totalDuration})
				lastProgress = time.Now()
			}
		}
		frameIndex++
	}
	commandErr := command.Wait()
	commandWaited = true
	if commandErr != nil {
		if message := strings.TrimSpace(stderr.String()); message != "" {
			return fmt.Errorf("decode source video: %s", message)
		}
		return fmt.Errorf("decode source video: %w", commandErr)
	}
	if frameIndex != expectedFrames || sampleIndex != len(samples) {
		return errors.New("decoded video frame count differs from the indexed source")
	}
	return nil
}

type aegEditorExportJob struct {
	audio       string
	pieces      []Range
	hasAudio    bool
	audioOffset float64
	scaleH      int
	crf         int
	preset      string
	encoder     exportEncoder
	audioArgs   []string
	container   exportContainer
	output      string
	duration    float64
}

func writeAegAudioGraph(work string, pieces []Range, audioOffset float64) error {
	var graph strings.Builder
	inputs := strings.Builder{}
	for index, piece := range pieces {
		length := piece.T1 - piece.T0
		fade := math.Min(joinFadeSeconds, length/4)
		start := aegExportSeconds(piece.T0 + audioOffset)
		end := aegExportSeconds(piece.T1 + audioOffset)
		duration := aegExportSeconds(length)
		// Keep the audio on the piece's clock. Resetting to STARTPTS would
		// move the first audible sample earlier if audio starts after the cut.
		fmt.Fprintf(&graph,
			"[1:a]atrim=start=%s:end=%s,asetpts=PTS-(%s)/TB,aresample=async=1:first_pts=0,apad=whole_dur=%s,atrim=duration=%s,asetpts=N/SR/TB,afade=t=in:d=%s,afade=t=out:st=%s:d=%s[a%d];",
			start, end, start, duration, duration, formatFloat(fade), formatFloat(length-fade), formatFloat(fade), index)
		fmt.Fprintf(&inputs, "[a%d]", index)
	}
	fmt.Fprintf(&graph, "%sconcat=n=%d:v=0:a=1[ac]", inputs.String(), len(pieces))
	return os.WriteFile(filepath.Join(work, "audio_graph.txt"), []byte(graph.String()), 0o600)
}

func buildAegEditorExportArgs(job aegEditorExportJob, video aegExportInput, lastFrame aegFrameSample) []string {
	args := []string{"-v", "error", "-nostdin", "-y", "-f", "matroska", "-i", "pipe:0"}
	if job.audio != "" && job.hasAudio {
		if len(job.pieces) == 1 {
			args = append(args, "-ss", aegExportSeconds(job.pieces[0].T0+job.audioOffset), "-t", aegExportSeconds(job.pieces[0].T1-job.pieces[0].T0), "-i", job.audio)
		} else {
			args = append(args, "-i", job.audio, "-/filter_complex", "audio_graph.txt")
		}
	}
	if job.scaleH > 0 {
		args = append(args, "-vf", fmt.Sprintf("scale=-2:%d,setsar=1", job.scaleH))
	}
	args = append(args, "-fps_mode", "passthrough", "-enc_time_base:v", fmt.Sprintf("1:%d", aegFrameTimeBase), "-map", "0:v:0")
	if job.audio != "" && job.hasAudio {
		if len(job.pieces) > 1 {
			args = append(args, "-map", "[ac]")
		} else {
			audioMap := "1:a:0?"
			if job.container.allAudio {
				audioMap = "1:a?"
			}
			args = append(args, "-map", audioMap)
		}
	}
	encoder := job.encoder
	if encoder.args == nil {
		encoder = softwareExportEncoder
	}
	encoderArgs := encoder.args(job.crf, job.preset)
	if !encoder.hardware && (job.scaleH%2 != 0 || (job.scaleH == 0 && (video.width%2 != 0 || video.height%2 != 0))) {
		encoderArgs = softwareExportArgs(job.crf, job.preset, "yuv444p") // x264 requires even dimensions for 4:2:0.
	}
	args = append(args, "-sn", "-dn")
	args = append(args, encoderArgs...)
	// Ordered packets keep DTS intervals on the presentation clock. Some
	// hardware encoders drop input durations, so set the terminal packet's
	// duration explicitly from the cut.
	lastPTS, lastDuration := aegFrameSampleTicks(lastFrame)
	args = append(args, "-bf", "0", "-bsf:v",
		fmt.Sprintf("setts=duration='if(eq(PTS,%d),%d,DURATION)'", lastPTS, lastDuration))
	args = append(args, job.audioArgs...)
	args = append(args, "-t", aegExportSeconds(job.duration), "-f", job.container.muxer, job.output)
	return args
}

func aegExportSeconds(seconds float64) string {
	return strconv.FormatFloat(seconds, 'f', 6, 64)
}
