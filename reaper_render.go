package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const audioRenderVersion = 3

// REAPER sink configurations, verified with a short dual-output render:
// LAME 128 kbps CBR (quality 2), and FLAC 24-bit (compression level 5).
const mp3CBRConfig = "bDNwbYAAAAAAAAQAAgAAAP////8EAAAAgAAAAAAAAAA="
const masterFLACConfig = "Y2FsZhgAAAAFAAAA"

func renderCopy(data []byte, destination string) ([]byte, error) {
	p, err := parseRPP(data)
	if err != nil {
		return nil, err
	}
	start, end, err := p.bounds()
	if err != nil {
		return nil, err
	}
	// Both outputs share the render sample rate. Preserve the project's channel
	// count and any newer fields, but always render at 48 kHz.
	format := []string{"RENDER_FMT", "0", "2", "48000"}
	if e, ok, err := p.entry("RENDER_FMT"); err != nil {
		return nil, err
	} else if ok {
		format = strings.Fields(p.lines[e.start])
		if len(format) < 4 {
			return nil, fmt.Errorf("invalid RENDER_FMT")
		}
		format[1], format[3] = "0", "48000"
	}
	flags, err := p.renderFlags()
	if err != nil {
		return nil, err
	}
	if flags&(1|2|8|32|64|128|4096) != 0 {
		return nil, fmt.Errorf("select Master mix as REAPER's render source and save the project")
	}
	output, err := rppQuote(destination)
	if err != nil {
		return nil, err
	}
	return p.rewrite(map[string]string{
		"RENDER_FILE":      "  RENDER_FILE " + output + "\n",
		"RENDER_PATTERN":   "",
		"RENDER_RANGE":     fmt.Sprintf("  RENDER_RANGE 0 %.17g %.17g 0 0\n", start, end),
		"RENDER_FMT":       "  " + strings.Join(format, " ") + "\n",
		"RENDER_CFG":       "  <RENDER_CFG\n    " + mp3CBRConfig + "\n  >\n",
		"RENDER_CFG2":      "  <RENDER_CFG2\n    " + masterFLACConfig + "\n  >\n",
		"RENDER_ADDTOPROJ": "  RENDER_ADDTOPROJ 0\n",
		"RENDER_STEMS":     fmt.Sprintf("  RENDER_STEMS %d\n", flags|512),
	})
}

// Track the effective render settings separately from metadata, including the
// fixed output formats and the project's mix/normalization settings.
func audioRenderHash(data []byte) (string, error) {
	copy, err := renderCopy(data, "render.mp3")
	if err != nil {
		return "", err
	}
	p, err := parseRPP(copy)
	if err != nil {
		return "", err
	}
	settings := map[string]string{}
	for _, e := range p.entries {
		if (strings.HasPrefix(e.key, "RENDER_") && e.key != "RENDER_METADATA") || e.key == "SAMPLERATE" {
			settings[e.key] = strings.Join(strings.Fields(strings.Join(p.lines[e.start:e.end], "")), " ")
		}
	}
	encoded, err := json.Marshal(struct {
		Version  int
		Settings map[string]string
	}{audioRenderVersion, settings})
	return digest(encoded), err
}

func renderAudio(ctx context.Context, e episode, report func(videoProgress)) error {
	for _, name := range []string{"reaper", "ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(name); err != nil {
			return err
		}
	}
	state, err := readEpisodeState(filesForVideo(e).state)
	if err != nil {
		return err
	}
	plan, err := planMetadata(e, state)
	if err != nil {
		return err
	}
	// Validate render settings before changing the saved project.
	if _, err := renderCopy(plan.updated, "check.mp3"); err != nil {
		return err
	}
	if err := prepareMetadata(ctx, plan, report); err != nil {
		return err
	}
	e = plan.episode
	files := filesForVideo(e)
	if err := os.MkdirAll(filepath.Dir(files.mp3), 0755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(files.mp3), ".beholder-audio-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	output := filepath.Join(staging, filepath.Base(files.mp3))
	// REAPER gives the secondary output the same basename as the primary.
	master := strings.TrimSuffix(output, filepath.Ext(output)) + ".flac"
	saved, err := os.ReadFile(plan.projectPath)
	if err != nil {
		return err
	}
	renderProject, err := renderCopy(saved, output)
	if err != nil {
		return err
	}
	doc, err := parseRPP(renderProject)
	if err != nil {
		return err
	}
	start, end, err := doc.bounds()
	if err != nil {
		return err
	}
	// A sibling project preserves relative media paths without rewriting sources.
	temp, err := os.CreateTemp(e.directory, ".beholder-render-*.RPP")
	if err != nil {
		return err
	}
	projectPath := temp.Name()
	defer os.Remove(projectPath)
	defer os.Remove(projectPath + "-bak")
	_, writeErr := temp.Write(renderProject)
	closeErr := temp.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	logPath := filepath.Join(filepath.Dir(files.mp3), e.podcast.prefix+"_"+e.id+"_reaper.log")
	log, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.CommandContext(ctx, "reaper", "-newinst", "-nosplash", "-renderproject", projectPath)
	cmd.Dir, cmd.Stdout, cmd.Stderr = e.directory, log, log
	// Cancel only this dedicated instance and any plug-in helper processes it owns.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 3 * time.Second
	report(videoProgress{phase: "Rendering 128 kbps MP3 and 24-bit/48 kHz FLAC master in REAPER…"})
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	started := time.Now()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
wait:
	for {
		select {
		case err = <-done:
			break wait
		case <-ticker.C:
			report(videoProgress{phase: fmt.Sprintf("Rendering MP3 and FLAC master in REAPER… %s elapsed · Esc cancels", time.Since(started).Round(time.Second))})
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("REAPER render failed: %w; see %s", err, logPath)
	}
	report(videoProgress{phase: "Checking the rendered MP3 and FLAC master…"})
	if err := checkRenderedAudio(ctx, output, plan.values, end-start); err != nil {
		return fmt.Errorf("%w; REAPER log: %s", err, logPath)
	}
	if err := checkRenderedMaster(ctx, master, renderProject, end-start); err != nil {
		return fmt.Errorf("%w; REAPER log: %s", err, logPath)
	}
	latest, err := os.ReadFile(plan.projectPath)
	if err != nil {
		return err
	}
	if digest(latest) != digest(saved) {
		return fmt.Errorf("project changed during rendering; save it and retry")
	}
	state, err = readEpisodeState(files.state)
	if err != nil {
		return err
	}
	// Notes/settings/cover may also have changed while REAPER was running.
	pod, known, err := podcastAt(filepath.Dir(e.directory))
	if err != nil {
		return err
	}
	if !known {
		return fmt.Errorf("podcast configuration changed during rendering")
	}
	fresh := e
	fresh.podcast = pod
	if e.notes != "" {
		title, err := titleFromNotes(e.notes)
		if err != nil {
			return err
		}
		if title == "" && e.titleSource == filepath.Base(e.notes) {
			return fmt.Errorf("episode title was removed during rendering")
		}
		if title != "" {
			fresh.title = title
		}
	}
	check, err := planMetadata(fresh, state)
	if err != nil {
		return err
	}
	if !check.current || check.inputHash != plan.inputHash {
		return fmt.Errorf("episode metadata or artwork changed during rendering; retry")
	}
	mp3Stamp, err := stamp(output)
	if err != nil {
		return err
	}
	masterStamp, err := stamp(master)
	if err != nil {
		return err
	}
	renderHash, err := audioRenderHash(saved)
	if err != nil {
		return err
	}
	state.Audio = &audioRecord{Version: audioRenderVersion, InputHash: plan.inputHash, Output: mp3Stamp, Master: &masterStamp, RenderHash: renderHash}
	if err := ctx.Err(); err != nil {
		return err
	}
	return promoteAudioPair(staging, output, master, files, state)
}

// Keep previous outputs until both new files are checked. Roll back the pair
// if either replacement or the state write fails. Backups live outside staging
// so even a failed rollback cannot lose the user's previous renders on cleanup.
func promoteAudioPair(staging, mp3, master string, files videoFiles, state episodeState) (err error) {
	backup, err := os.MkdirTemp(filepath.Dir(staging), ".beholder-audio-backup-")
	if err != nil {
		return err
	}
	type replacement struct {
		source, target, backup string
		existed, installed     bool
	}
	items := []replacement{{source: mp3, target: files.mp3}, {source: master, target: files.master}}
	defer func() {
		var rollback error
		if err != nil {
			for i := len(items) - 1; i >= 0; i-- {
				item := items[i]
				if item.installed {
					if item.existed {
						rollback = errors.Join(rollback, os.Rename(item.backup, item.target))
					} else {
						rollback = errors.Join(rollback, os.Remove(item.target))
					}
				}
			}
		}
		if rollback != nil {
			err = errors.Join(err, fmt.Errorf("restore previous audio: %w; backups retained in %s", rollback, backup))
		} else {
			_ = os.RemoveAll(backup)
		}
	}()
	for i := range items {
		item := &items[i]
		info, statErr := os.Lstat(item.target)
		if statErr == nil {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("audio destination is not a regular file: %s", item.target)
			}
			item.backup = filepath.Join(backup, filepath.Base(item.target))
			if err := os.Link(item.target, item.backup); err != nil {
				return err
			}
			item.existed = true
		} else if !os.IsNotExist(statErr) {
			return statErr
		}
	}
	for i := range items {
		if err := os.Rename(items[i].source, items[i].target); err != nil {
			return err
		}
		items[i].installed = true
	}
	return saveEpisodeState(files.state, state)
}

func checkRenderedMaster(ctx context.Context, path string, project []byte, expectedDuration float64) error {
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name,sample_rate,channels,bits_per_raw_sample:format=duration", "-of", "json", path)
	data, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("REAPER did not produce a readable FLAC master: %w", err)
	}
	var probe struct {
		Streams []struct {
			Codec      string `json:"codec_name"`
			SampleRate string `json:"sample_rate"`
			Channels   int    `json:"channels"`
			Bits       string `json:"bits_per_raw_sample"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	if len(probe.Streams) != 1 || probe.Streams[0].Codec != "flac" || probe.Streams[0].Bits != "24" {
		return fmt.Errorf("FLAC master must contain 24-bit audio")
	}
	audio := probe.Streams[0]
	rate, err := strconv.Atoi(audio.SampleRate)
	if err != nil || rate != 48000 || audio.Channels <= 0 {
		return fmt.Errorf("FLAC master must use 48 kHz and valid channels")
	}
	p, err := parseRPP(project)
	if err != nil {
		return err
	}
	format, exists, err := p.entry("RENDER_FMT")
	if err != nil {
		return err
	}
	if exists {
		fields := strings.Fields(p.lines[format.start])
		if len(fields) < 4 {
			return fmt.Errorf("invalid RENDER_FMT")
		}
		channels, channelErr := strconv.Atoi(fields[2])
		sampleRate, rateErr := strconv.Atoi(fields[3])
		if channelErr != nil || rateErr != nil || channels < 0 || sampleRate < 0 {
			return fmt.Errorf("invalid RENDER_FMT sample rate or channels")
		}
		if (channels > 0 && channels != audio.Channels) || (sampleRate > 0 && sampleRate != rate) {
			return fmt.Errorf("FLAC master does not match the project's render sample rate/channels")
		}
	}
	duration, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil || math.IsNaN(duration) || math.IsInf(duration, 0) || duration <= 0 || math.Abs(duration-expectedDuration) > 0.01 {
		return fmt.Errorf("FLAC master duration %s does not match the %.3fs marker range", probe.Format.Duration, expectedDuration)
	}
	return nil
}

func checkRenderedAudio(ctx context.Context, path string, values map[string]*string, expectedDuration float64) error {
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "stream=codec_name,bit_rate:stream_disposition=attached_pic:format=duration:format_tags=title,album,artist", "-of", "json", path)
	data, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("REAPER did not produce a readable MP3: %w", err)
	}
	var result struct {
		Streams []struct {
			Codec       string `json:"codec_name"`
			BitRate     string `json:"bit_rate"`
			Disposition struct {
				AttachedPic int `json:"attached_pic"`
			}
		} `json:"streams"`
		Format struct {
			Duration string            `json:"duration"`
			Tags     map[string]string `json:"tags"`
		} `json:"format"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	mp3, artwork := false, false
	for _, stream := range result.Streams {
		if stream.Codec == "mp3" && stream.BitRate != "128000" {
			return fmt.Errorf("rendered MP3 must use 128 kbps CBR")
		}
		mp3 = mp3 || stream.Codec == "mp3"
		artwork = artwork || stream.Disposition.AttachedPic == 1
	}
	if !mp3 || !artwork {
		return fmt.Errorf("rendered file is missing MP3 audio or embedded artwork")
	}
	duration, err := strconv.ParseFloat(result.Format.Duration, 64)
	if err != nil || math.IsNaN(duration) || math.IsInf(duration, 0) || duration <= 0 || math.Abs(duration-expectedDuration) > 0.25 {
		return fmt.Errorf("rendered duration %s does not match the %.3fs marker range; check for a cancelled render or REAPER trim/padding/playrate settings", result.Format.Duration, expectedDuration)
	}
	for probeKey, key := range map[string]string{"title": "ID3:TIT2", "album": "ID3:TALB", "artist": "ID3:TPE1"} {
		if values[key] == nil || result.Format.Tags[probeKey] != *values[key] {
			return fmt.Errorf("rendered MP3 has unexpected %s metadata", probeKey)
		}
	}
	return nil
}
