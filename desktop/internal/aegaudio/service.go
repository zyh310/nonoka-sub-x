package aegaudio

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Ricori/nonoka-x/desktop/internal/managedtools"
)

type Source struct {
	Path           string
	ProtectedPaths []string
}

type SourceResolver func(mediaID string) (Source, error)

type Service struct {
	dataDirectory     string
	resolveSource     SourceResolver
	chooseDestination func() (string, error)
}

type audioFormat struct {
	sampleRate   int
	channels     int
	delaySamples int64
}

func New(dataDirectory string, resolveSource SourceResolver, chooseDestination func() (string, error)) *Service {
	return &Service{dataDirectory: dataDirectory, resolveSource: resolveSource, chooseDestination: chooseDestination}
}

// SaveAudioClip prompts for a destination and exports the selected interval as PCM WAV.
func (s *Service) SaveAudioClip(mediaID string, startMS, endMS int64) error {
	if s == nil || s.resolveSource == nil {
		return errors.New("音频来源不可用")
	}
	if startMS < 0 || endMS < 0 {
		return errors.New("音频剪辑时间范围无效")
	}
	if s.chooseDestination == nil {
		return errors.New("音频剪辑保存对话框不可用")
	}
	destination, err := s.chooseDestination()
	if err != nil || destination == "" {
		return err
	}
	// Keep the exact path confirmed by the native dialog, including its overwrite check.
	if !strings.EqualFold(filepath.Ext(destination), ".wav") {
		return errors.New("音频剪辑必须保存为 .wav 文件")
	}
	return s.saveAudioClip(mediaID, destination, startMS, endMS)
}

func (s *Service) saveAudioClip(mediaID, destination string, startMS, endMS int64) error {
	source, err := s.resolveSource(mediaID)
	if err != nil {
		return fmt.Errorf("读取音频来源失败：%w", err)
	}
	if strings.TrimSpace(source.Path) == "" {
		return errors.New("音频来源不可用")
	}
	if err := refuseSourceOverwrite(source, destination); err != nil {
		return err
	}

	format, err := s.probeAudioFormat(source.Path)
	if err != nil {
		return err
	}
	outputRate := format.sampleRate
	for outputRate < 32000 {
		outputRate *= 2
	}
	startSample, err := sampleIndex(startMS, outputRate)
	if err != nil {
		return err
	}
	endSample, err := sampleIndex(endMS, outputRate)
	if err != nil {
		return err
	}
	timelineEndSample, err := sampleIndex(max(startMS, endMS), format.sampleRate)
	if err != nil {
		return err
	}
	if outputRate > format.sampleRate {
		if timelineEndSample == math.MaxInt64 {
			return errors.New("音频剪辑时间超出可保存范围")
		}
		// The native sample doubler requests one source sample past an odd output boundary.
		timelineEndSample++
	}
	decodeEndSample, err := sourceEndSample(timelineEndSample, format.delaySamples)
	if err != nil {
		return err
	}

	workspace, err := os.MkdirTemp("", "aeg-audio-clip-*")
	if err != nil {
		return fmt.Errorf("准备音频剪辑临时目录失败：%w", err)
	}
	defer os.RemoveAll(workspace)

	rawPath := filepath.Join(workspace, "decoded.s16le")
	if err := s.decodeAudio(source.Path, format, decodeEndSample, rawPath); err != nil {
		return err
	}
	info, err := os.Stat(rawPath)
	if err != nil {
		return fmt.Errorf("读取解码音频大小失败：%w", err)
	}
	frameBytes := int64(format.channels * 2)
	if info.Size()%frameBytes != 0 {
		return errors.New("解码音频包含不完整样本帧")
	}
	alignment := planAudioAlignment(info.Size()/frameBytes, timelineEndSample, format.delaySamples)
	frames := alignment.silenceFrames + alignment.sourceFrames
	if _, err := pcmByteSize(frames, frameBytes); err != nil {
		return err
	}
	// Check the largest doubled PCM before multiplying its frame count. Use the
	// decoded length so short sources still clamp at EOF, even for long requests.
	bytesPerSourceFrame := int64(outputRate/format.sampleRate) * 2
	normalizedBytes, err := pcmByteSize(frames, bytesPerSourceFrame)
	if err != nil {
		return err
	}
	sampleCount := normalizedBytes / 2
	startSample = min(startSample, sampleCount)
	endSample = min(max(startSample, endSample), sampleCount)
	dataSize, err := wavDataSize(startSample, endSample)
	if err != nil {
		return err
	}

	if format.delaySamples != 0 {
		alignedPath := filepath.Join(workspace, "aligned.s16le")
		if err := alignAudioToTimeline(rawPath, alignedPath, alignment, frameBytes); err != nil {
			return fmt.Errorf("对齐源音频时间失败：%w", err)
		}
		_ = os.Remove(rawPath)
		rawPath = alignedPath
	}
	normalizedPath, err := normalizeAudio(rawPath, frames, format)
	if err != nil {
		return fmt.Errorf("规范化音频样本失败：%w", err)
	}
	return writeWAV(destination, normalizedPath, outputRate, startSample, dataSize)
}

func (s *Service) probeAudioFormat(source string) (audioFormat, error) {
	probe, err := managedtools.Find(s.dataDirectory, "ffprobe")
	if err != nil {
		return audioFormat{}, errors.New("创建音频剪辑需要 ffprobe")
	}
	command := exec.Command(probe,
		"-v", "error", "-show_entries", "stream=codec_type,sample_rate,channels,start_time,start_pts,time_base:stream_disposition=attached_pic", "-of", "json", source,
	)
	configureCommand(command)
	var stderr strings.Builder
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		if message := strings.TrimSpace(stderr.String()); message != "" {
			return audioFormat{}, fmt.Errorf("读取音频格式失败：%s", message)
		}
		return audioFormat{}, fmt.Errorf("读取音频格式失败：%w", err)
	}
	type probedStream struct {
		CodecType   string          `json:"codec_type"`
		SampleRate  string          `json:"sample_rate"`
		Channels    int             `json:"channels"`
		StartTime   string          `json:"start_time"`
		StartPTS    json.RawMessage `json:"start_pts"`
		TimeBase    string          `json:"time_base"`
		Disposition struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	}
	var result struct {
		Streams []probedStream `json:"streams"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		return audioFormat{}, fmt.Errorf("解析音频格式失败：%w", err)
	}
	var audioStream *probedStream
	var videoStream *probedStream
	for index := range result.Streams {
		stream := &result.Streams[index]
		if stream.CodecType == "audio" && audioStream == nil {
			audioStream = stream
		}
		if stream.CodecType == "video" && stream.Disposition.AttachedPic == 0 && videoStream == nil {
			videoStream = stream
		}
	}
	if audioStream == nil {
		return audioFormat{}, errors.New("媒体没有可用音轨")
	}
	rate := 0
	if _, err := fmt.Sscan(audioStream.SampleRate, &rate); err != nil || rate < 1 || rate > 384000 {
		return audioFormat{}, errors.New("媒体音频采样率无效")
	}
	channels := audioStream.Channels
	if channels < 1 || channels > 64 {
		return audioFormat{}, errors.New("媒体音频声道数无效")
	}
	delaySamples := int64(0)
	if videoStream != nil {
		audioStartSample, err := timestampSample(audioStream.StartPTS, audioStream.TimeBase, audioStream.StartTime, rate)
		if err != nil {
			return audioFormat{}, fmt.Errorf("无法确定音频相对首个视频帧的时间：%w", err)
		}
		videoStartSample, err := timestampSample(videoStream.StartPTS, videoStream.TimeBase, videoStream.StartTime, rate)
		if err != nil {
			return audioFormat{}, fmt.Errorf("无法确定首个视频帧的时间：%w", err)
		}
		if videoStartSample < 0 && audioStartSample > math.MaxInt64+videoStartSample ||
			videoStartSample > 0 && audioStartSample < math.MinInt64+videoStartSample {
			return audioFormat{}, errors.New("音频延迟超出可处理范围")
		}
		delaySamples = audioStartSample - videoStartSample
	}
	return audioFormat{sampleRate: rate, channels: channels, delaySamples: delaySamples}, nil
}

func timestampSample(startPTS json.RawMessage, timeBase, startTime string, sampleRate int) (int64, error) {
	ptsText := strings.TrimSpace(string(startPTS))
	if len(ptsText) >= 2 && ptsText[0] == '"' && ptsText[len(ptsText)-1] == '"' {
		var value string
		if json.Unmarshal(startPTS, &value) == nil {
			ptsText = value
		}
	}
	if pts, err := strconv.ParseInt(ptsText, 10, 64); err == nil {
		parts := strings.Split(timeBase, "/")
		if len(parts) == 2 {
			numerator, numeratorErr := strconv.ParseInt(parts[0], 10, 64)
			denominator, denominatorErr := strconv.ParseInt(parts[1], 10, 64)
			if numeratorErr == nil && denominatorErr == nil && numerator > 0 && denominator > 0 {
				samples := new(big.Int).SetInt64(pts)
				samples.Mul(samples, big.NewInt(numerator))
				samples.Mul(samples, big.NewInt(int64(sampleRate)))
				samples.Quo(samples, big.NewInt(denominator))
				if !samples.IsInt64() {
					return 0, errors.New("媒体时间戳超出可处理范围")
				}
				return samples.Int64(), nil
			}
		}
	}
	seconds, err := strconv.ParseFloat(startTime, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return 0, errors.New("媒体时间戳不可用")
	}
	scaled := math.Trunc(seconds * float64(sampleRate))
	if scaled >= float64(math.MaxInt64) || scaled <= float64(math.MinInt64) {
		return 0, errors.New("媒体时间戳超出可处理范围")
	}
	return int64(scaled), nil
}

func sourceEndSample(timelineEndSample, delaySamples int64) (int64, error) {
	if timelineEndSample <= 0 {
		return 0, nil
	}
	if delaySamples > 0 {
		if delaySamples >= timelineEndSample {
			return 0, nil
		}
		return timelineEndSample - delaySamples, nil
	}
	if delaySamples == math.MinInt64 || timelineEndSample > math.MaxInt64+delaySamples {
		return 0, errors.New("音频剪辑时间超出可保存范围")
	}
	return timelineEndSample - delaySamples, nil
}

type audioAlignment struct {
	silenceFrames int64
	sourceStart   int64
	sourceFrames  int64
}

func planAudioAlignment(decodedFrames, timelineEnd, delay int64) audioAlignment {
	if delay == 0 {
		return audioAlignment{sourceFrames: decodedFrames}
	}
	if delay > 0 {
		silence := min(delay, timelineEnd)
		return audioAlignment{silenceFrames: silence, sourceFrames: min(decodedFrames, timelineEnd-silence)}
	}
	// Cap the skipped prefix at EOF before negating the delay (which may be MinInt64).
	start := -max(delay, -decodedFrames)
	return audioAlignment{sourceStart: start, sourceFrames: min(decodedFrames-start, timelineEnd)}
}

func pcmByteSize(frames, frameBytes int64) (int64, error) {
	if frames > math.MaxInt64/frameBytes {
		return 0, errors.New("音频 PCM 大小超出可保存范围")
	}
	return frames * frameBytes, nil
}

func alignAudioToTimeline(rawPath, alignedPath string, alignment audioAlignment, frameBytes int64) error {
	temporary, err := os.Create(alignedPath)
	if err != nil {
		return err
	}
	defer temporary.Close()
	zeros := make([]byte, 64*1024)
	remainingSilenceBytes := alignment.silenceFrames * frameBytes
	for remainingSilenceBytes > 0 {
		count := min(int64(len(zeros)), remainingSilenceBytes)
		if _, err := temporary.Write(zeros[:count]); err != nil {
			return err
		}
		remainingSilenceBytes -= count
	}
	if alignment.sourceFrames > 0 {
		input, err := os.Open(rawPath)
		if err != nil {
			return err
		}
		defer input.Close()
		if _, err := input.Seek(alignment.sourceStart*frameBytes, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(temporary, input, alignment.sourceFrames*frameBytes); err != nil {
			return err
		}
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	return temporary.Close()
}

func (s *Service) decodeAudio(source string, format audioFormat, endSample int64, destination string) error {
	ffmpeg, err := managedtools.Find(s.dataDirectory, "ffmpeg")
	if err != nil {
		return errors.New("创建音频剪辑需要 ffmpeg")
	}
	output, err := os.Create(destination)
	if err != nil {
		return fmt.Errorf("准备音频解码失败：%w", err)
	}
	defer output.Close()
	args := []string{
		"-hide_banner", "-nostdin", "-v", "error", "-i", source,
		"-af", fmt.Sprintf("atrim=end_sample=%d", endSample),
		"-map", "0:a:0", "-vn", "-sn", "-dn",
		"-ar", fmt.Sprint(format.sampleRate), "-ac", fmt.Sprint(format.channels),
		"-acodec", "pcm_s16le", "-f", "s16le", "-",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	command := exec.CommandContext(ctx, ffmpeg, args...)
	configureCommand(command)
	command.Stdout = output
	var stderr strings.Builder
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		if message := strings.TrimSpace(stderr.String()); message != "" {
			return fmt.Errorf("解码音频失败：%s", message)
		}
		return fmt.Errorf("解码音频失败：%w", err)
	}
	if err := output.Sync(); err != nil {
		return fmt.Errorf("保存解码音频失败：%w", err)
	}
	return nil
}

// All paths belong to the export workspace. Release each stage as soon as
// its successor succeeds, leaving the caller's workspace cleanup as fallback.
func normalizeAudio(rawPath string, frames int64, format audioFormat) (string, error) {
	workspace := filepath.Dir(rawPath)
	current := rawPath
	if format.channels > 1 {
		mono := filepath.Join(workspace, "mono.s16le")
		if err := downmixToMono(current, mono, frames, format.channels); err != nil {
			return "", err
		}
		_ = os.Remove(current)
		current = mono
	}
	for format.sampleRate < 32000 {
		doubled := filepath.Join(workspace, fmt.Sprintf("double-%d.s16le", format.sampleRate*2))
		if err := doubleSamples(current, doubled, frames); err != nil {
			return "", err
		}
		_ = os.Remove(current)
		current = doubled
		frames *= 2
		format.sampleRate *= 2
	}
	return current, nil
}

func downmixToMono(source, destination string, frames int64, channels int) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.Create(destination)
	if err != nil {
		return err
	}
	frameBytes := channels * 2
	blockFrames := (64 * 1024) / frameBytes
	interleaved := make([]byte, blockFrames*frameBytes)
	mono := make([]byte, blockFrames*2)
	for remaining := frames; remaining > 0; {
		count := int(min(remaining, int64(blockFrames)))
		if _, err := io.ReadFull(input, interleaved[:count*frameBytes]); err != nil {
			output.Close()
			return err
		}
		for index := 0; index < count; index++ {
			frame := interleaved[index*frameBytes:]
			var total int64
			for offset := 0; offset < frameBytes; offset += 2 {
				total += int64(int16(binary.LittleEndian.Uint16(frame[offset:])))
			}
			binary.LittleEndian.PutUint16(mono[index*2:], uint16(total/int64(channels)))
		}
		if _, err := output.Write(mono[:count*2]); err != nil {
			output.Close()
			return err
		}
		remaining -= int64(count)
	}
	return output.Close()
}

func doubleSamples(source, destination string, frames int64) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.Create(destination)
	if err != nil {
		return err
	}
	writer := bufio.NewWriterSize(output, 64*1024)
	reader := bufio.NewReaderSize(input, 64*1024)
	if frames == 0 {
		if err := writer.Flush(); err != nil {
			output.Close()
			return err
		}
		return output.Close()
	}
	var currentBytes [2]byte
	if _, err := io.ReadFull(reader, currentBytes[:]); err != nil {
		output.Close()
		return err
	}
	current := int16(binary.LittleEndian.Uint16(currentBytes[:]))
	for index := int64(0); index < frames; index++ {
		next := int16(0)
		if index+1 < frames {
			var nextBytes [2]byte
			if _, err := io.ReadFull(reader, nextBytes[:]); err != nil {
				output.Close()
				return err
			}
			next = int16(binary.LittleEndian.Uint16(nextBytes[:]))
		}
		if err := binary.Write(writer, binary.LittleEndian, current); err != nil {
			output.Close()
			return err
		}
		midpoint := int16((int32(current) + int32(next)) / 2)
		if err := binary.Write(writer, binary.LittleEndian, midpoint); err != nil {
			output.Close()
			return err
		}
		current = next
	}
	if err := writer.Flush(); err != nil {
		output.Close()
		return err
	}
	return output.Close()
}

func sampleIndex(milliseconds int64, sampleRate int) (int64, error) {
	rate := int64(sampleRate)
	if milliseconds > (math.MaxInt64-999)/rate {
		return 0, errors.New("音频剪辑时间超出可保存范围")
	}
	return (milliseconds*rate + 999) / 1000, nil
}

func wavDataSize(startSample, endSample int64) (int64, error) {
	if startSample < 0 || endSample < startSample || endSample > math.MaxInt64/2 {
		return 0, errors.New("音频剪辑时间超出可保存范围")
	}
	if endSample-startSample > (math.MaxUint32-36)/2 {
		return 0, errors.New("WAV 剪辑超过 RIFF 文件大小上限")
	}
	return (endSample - startSample) * 2, nil
}

func writeWAV(destination, pcmPath string, sampleRate int, startSample, dataSize int64) error {
	pcm, err := os.Open(pcmPath)
	if err != nil {
		return fmt.Errorf("打开规范化音频失败：%w", err)
	}
	defer pcm.Close()
	if _, err := pcm.Seek(startSample*2, io.SeekStart); err != nil {
		return fmt.Errorf("定位音频剪辑样本失败：%w", err)
	}

	temporary, err := os.CreateTemp(filepath.Dir(destination), ".aeg-audio-*.part")
	if err != nil {
		return fmt.Errorf("准备 WAV 文件失败：%w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	var header [44]byte
	copy(header[0:4], "RIFF")
	binary.LittleEndian.PutUint32(header[4:8], uint32(dataSize+36))
	copy(header[8:16], "WAVEfmt ")
	binary.LittleEndian.PutUint32(header[16:20], 16)
	binary.LittleEndian.PutUint16(header[20:22], 1)
	binary.LittleEndian.PutUint16(header[22:24], 1)
	binary.LittleEndian.PutUint32(header[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(header[28:32], uint32(sampleRate*2))
	binary.LittleEndian.PutUint16(header[32:34], 2)
	binary.LittleEndian.PutUint16(header[34:36], 16)
	copy(header[36:40], "data")
	binary.LittleEndian.PutUint32(header[40:44], uint32(dataSize))
	if _, err := temporary.Write(header[:]); err != nil {
		temporary.Close()
		return fmt.Errorf("写入 WAV 头失败：%w", err)
	}
	if _, err := io.CopyN(temporary, pcm, dataSize); err != nil {
		temporary.Close()
		return fmt.Errorf("写入 WAV 音频失败：%w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("保存 WAV 文件失败：%w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("关闭 WAV 文件失败：%w", err)
	}
	if err := os.Rename(temporaryPath, destination); err != nil {
		return fmt.Errorf("替换 WAV 文件失败：%w", err)
	}
	return nil
}

func refuseSourceOverwrite(source Source, destination string) error {
	destinationPath, destinationErr := filepath.Abs(destination)
	paths := append([]string{source.Path}, source.ProtectedPaths...)
	for _, path := range paths {
		if path == "" {
			continue
		}
		sourcePath, sourceErr := filepath.Abs(path)
		if sourceErr == nil && destinationErr == nil {
			samePath := filepath.Clean(sourcePath) == filepath.Clean(destinationPath)
			if runtime.GOOS == "windows" {
				samePath = strings.EqualFold(filepath.Clean(sourcePath), filepath.Clean(destinationPath))
			}
			if samePath {
				return errors.New("不能将音频剪辑覆盖当前媒体")
			}
		}
		if sourceInfo, err := os.Stat(path); err == nil {
			if destinationInfo, err := os.Stat(destination); err == nil && os.SameFile(sourceInfo, destinationInfo) {
				return errors.New("不能将音频剪辑覆盖当前媒体")
			}
		}
	}
	return nil
}
