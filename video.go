package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Bump when the palette algorithm or fixed encoding settings change.
const videoRecipeVersion = 1

type fileStamp struct {
	Size     int64 `json:"size"`
	Modified int64 `json:"modified_ns"`
}

func stamp(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fileStamp{}, fmt.Errorf("%s is not a non-empty regular file", path)
	}
	return fileStamp{info.Size(), info.ModTime().UnixNano()}, nil
}

type videoInputs struct {
	Recipe    int       `json:"recipe"`
	Audio     fileStamp `json:"audio"`
	Cover     fileStamp `json:"cover"`
	ColorMode string    `json:"color_mode"`
	// Source format is part of freshness so older MP3/WAV videos are regenerated.
	AudioSource string `json:"audio_source,omitempty"`
}

type videoRecord struct {
	Inputs videoInputs `json:"inputs"`
	Output fileStamp   `json:"output"`
	Color  string      `json:"color"`
}

type episodeState struct {
	Video       videoRecord        `json:"video"`
	Posts       *postsRecord       `json:"posts,omitempty"`
	Preparation *preparationRecord `json:"preparation,omitempty"`
	Audio       *audioRecord       `json:"audio,omitempty"`
	Upload      *uploadRecord      `json:"upload,omitempty"`
	BlogCopy    *blogCopyRecord    `json:"blog_copy,omitempty"`
	Share       *shareRecord       `json:"nextcloud_share,omitempty"`
}

type videoFiles struct{ mp3, master, cover, output, state string }

func filesForVideo(e episode) videoFiles {
	base := e.podcast.prefix + "_" + e.id
	return videoFiles{
		mp3:    filepath.Join(e.directory, "output", base+"_final.mp3"),
		master: filepath.Join(e.directory, "output", base+"_final.flac"),
		cover:  filepath.Join(e.directory, base+"_video.png"),
		output: filepath.Join(e.directory, "output", base+"_visualized.mp4"),
		state:  filepath.Join(e.directory, ".beholder.json"),
	}
}

func inputsForVideo(e episode) (videoInputs, error) {
	files := filesForVideo(e)
	color := strings.ToLower(e.podcast.spectrumColor)
	if color == "" {
		color = "auto"
	}
	inputs := videoInputs{Recipe: videoRecipeVersion, ColorMode: color, AudioSource: "final.flac"}
	var err error
	if inputs.Audio, err = stamp(files.master); err != nil {
		return inputs, err
	}
	if inputs.Cover, err = stamp(files.cover); err != nil {
		return inputs, err
	}
	return inputs, nil
}

func videoIsCurrent(e episode) bool {
	files := filesForVideo(e)
	data, err := os.ReadFile(files.state)
	if err != nil {
		return false
	}
	var state episodeState
	if json.Unmarshal(data, &state) != nil {
		return false
	}
	inputs, err := inputsForVideo(e)
	if err != nil || inputs != state.Video.Inputs {
		return false
	}
	output, err := stamp(files.output)
	return err == nil && output == state.Video.Output
}

type videoProgress struct {
	phase, color              string
	fraction, speed, duration float64
}

func (p videoProgress) String() string {
	if p.duration == 0 {
		return p.phase
	}
	filled := int(max(0, min(1, p.fraction)) * 20)
	text := fmt.Sprintf("Video [%s%s] %3.0f%%", strings.Repeat("█", filled), strings.Repeat("░", 20-filled), p.fraction*100)
	if p.speed > 0 && p.fraction < 1 {
		eta := time.Duration((1-p.fraction)*p.duration/p.speed) * time.Second
		text += fmt.Sprintf(" · %.1fx · ~%s left", p.speed, eta.Round(time.Second))
	}
	return text
}

func audioDuration(ctx context.Context, path string) (float64, error) {
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "format=duration:stream=index", "-of", "json", path)
	data, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, fmt.Errorf("inspect video audio source: %w", err)
	}
	var probe struct {
		Streams []struct {
			Index int `json:"index"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return 0, err
	}
	duration, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil || duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) || len(probe.Streams) == 0 {
		return 0, fmt.Errorf("could not determine audio duration in %s", path)
	}
	return duration, nil
}

func generateVideo(ctx context.Context, e episode, report func(videoProgress)) error {
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(name); err != nil {
			return fmt.Errorf("%s is required for video generation: %w", name, err)
		}
	}
	inputs, err := inputsForVideo(e)
	if err != nil {
		return err
	}
	files := filesForVideo(e)
	report(videoProgress{phase: "Reading audio and choosing a spectrum color…"})
	audio := files.master
	duration, err := audioDuration(ctx, audio)
	if err != nil {
		return err
	}
	size, color, err := coverPalette(files.cover)
	if err != nil {
		return err
	}
	if inputs.ColorMode != "auto" {
		color = inputs.ColorMode
	}
	if !hexColor.MatchString(color) {
		return fmt.Errorf("invalid spectrum color %q", color)
	}
	if size.X < 16 || size.Y < 16 {
		return fmt.Errorf("video cover is too small: %dx%d", size.X, size.Y)
	}
	width, height := (size.X+1)/2*2, (size.Y+1)/2*2
	barHeight := max(2, height*160/1080/2*2)
	bins := max(1, width/10)
	grid := max(2, width/bins)
	if err := ctx.Err(); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(files.output), ".beholder-video-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	temporaryVideo := filepath.Join(staging, "video.mp4")
	// Loop the decoded cover, rather than decoding the PNG for every frame.
	// Explicit alpha in the gaps also supports dark spectrum colors on light art.
	filter := fmt.Sprintf("[0:v:0]loop=loop=-1:size=1:start=0,pad=%d:%d:0:0:black[background];"+
		"[1:a:0]showfreqs=s=%dx%d:mode=bar:rate=25:ascale=log:fscale=log:win_size=2048:averaging=4:colors=0x%s,"+
		"scale=%d:%d:flags=neighbor,format=rgba,drawgrid=w=%d:h=%d:t=2:c=black@0:replace=1,vflip[bars];"+
		"[background][bars]overlay=x=0:y=0:shortest=1[video]", width, height, bins, barHeight, color[1:], width, barHeight, grid, barHeight)
	cmd := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-nostdin", "-nostats", "-loglevel", "error", "-n",
		"-framerate", "25", "-i", files.cover, "-i", audio,
		"-filter_complex_threads", "2", "-filter_complex", filter,
		"-map", "[video]", "-map", "1:a:0", "-map_metadata", "1", "-map_chapters", "-1",
		"-c:v", "libx264", "-threads", "4", "-preset", "veryfast", "-crf", "20", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "160k", "-t", strconv.FormatFloat(duration, 'f', 6, 64), "-shortest", "-movflags", "+faststart",
		"-stats_period", "0.5", "-progress", "pipe:1", temporaryVideo)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	progress := videoProgress{phase: "Generating video", color: color, duration: duration}
	report(progress)
	if err := cmd.Start(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		key, value, _ := strings.Cut(scanner.Text(), "=")
		switch key {
		case "out_time_us":
			if us, err := strconv.ParseFloat(value, 64); err == nil {
				progress.fraction = max(0, min(.99, us/1e6/duration))
			}
		case "speed":
			progress.speed, _ = strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(value), "x"), 64)
		case "progress":
			report(progress)
		}
	}
	if scanner.Err() != nil {
		_ = cmd.Process.Kill()
	}
	err = cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if scanner.Err() != nil {
		return scanner.Err()
	}
	currentInputs, err := inputsForVideo(e)
	if err != nil {
		return err
	}
	if currentInputs != inputs {
		return fmt.Errorf("audio or cover changed during rendering; run the next step again")
	}
	output, err := stamp(temporaryVideo)
	if err != nil {
		return err
	}
	state, err := readEpisodeState(files.state)
	if err != nil {
		return err
	}
	state.Video = videoRecord{Inputs: inputs, Output: output, Color: color}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	temporaryState := filepath.Join(staging, "state.json")
	if err := os.WriteFile(temporaryState, append(data, '\n'), 0644); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(temporaryVideo, files.output); err != nil {
		return err
	}
	if err := os.Rename(temporaryState, files.state); err != nil {
		return err
	}
	progress.fraction = 1
	report(progress)
	return nil
}
