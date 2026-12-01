package main

import (
	"context"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// A short real render covers the user-visible transition, state reuse and a
// cancelled replacement. It never touches the user's podcast directories.
func TestVideoWorkflow(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is not installed")
		}
	}
	root := t.TempDir()
	directory := filepath.Join(root, "test show", "ep_1")
	output := filepath.Join(directory, "output")
	if err := os.MkdirAll(output, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(directory), "podcast.json"), []byte(`{"name":"Test show","prefix":"ep"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "ep_1-notes.md"), []byte("# A test episode\n"), 0644); err != nil {
		t.Fatal(err)
	}
	wav := filepath.Join(directory, "recording.wav")
	put(t, wav, "original recording")
	cover := filepath.Join(directory, "ep_1_video.png")
	writeCover := func(c color.Color) {
		t.Helper()
		img := image.NewRGBA(image.Rect(0, 0, 320, 180))
		draw.Draw(img, img.Bounds(), &image.Uniform{color.Black}, image.Point{}, draw.Src)
		draw.Draw(img, image.Rect(50, 60, 270, 170), &image.Uniform{c}, image.Point{}, draw.Src)
		f, err := os.Create(cover)
		if err != nil {
			t.Fatal(err)
		}
		if err := png.Encode(f, img); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	writeCover(color.RGBA{140, 143, 210, 255})
	square, err := os.ReadFile(cover)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "ep_1.png"), square, 0644); err != nil {
		t.Fatal(err)
	}
	audio := filepath.Join(output, "ep_1_final.mp3")
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-c:a", "libmp3lame", audio)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("audio fixture: %v: %s", err, data)
	}
	master := filepath.Join(output, "ep_1_final.flac")
	cmd = exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=880:duration=3", "-c:a", "flac", "-ar", "48000", "-sample_fmt", "s32", "-bits_per_raw_sample", "24", "-metadata", "title=FLAC master video", master)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("master fixture: %v: %s", err, data)
	}
	legacy := filepath.Join(output, "ep_1_final.mp4")
	if err := os.WriteFile(legacy, []byte("existing REAPER video"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := config{root: root, blog: filepath.Join(root, "blog")}
	if err := os.MkdirAll(cfg.blog, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.blog, "config.toml"), []byte("baseURL = 'https://example.test'\nauthor = 'test'\n[permalinks]\nblog = '/:slugorcontentbasename/'\n"), 0644); err != nil {
		t.Fatal(err)
	}
	data := scan(cfg)
	if len(data.episodes) != 1 || data.episodes[0].stage != ready {
		t.Fatalf("expected Rendered: %+v", data)
	}
	m := newDashboard(cfg)
	model, _ := m.Update(data)
	m = model.(dashboard)
	model, next := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = model.(dashboard)
	if m.job == nil {
		t.Fatal("Enter did not start a pipeline action")
	}
	defer func() {
		if m.job != nil {
			m.job.cancel()
			<-m.job.done
		}
	}()
	sawProgress := false
	for next != nil {
		msg := next()
		if p, ok := msg.(progressMsg); ok && p.progress.duration > 0 {
			sawProgress = true
		}
		model, next = m.Update(msg)
		m = model.(dashboard)
	}
	if !sawProgress || m.noticeError || m.job != nil {
		t.Fatalf("pipeline failed: %s (progress %v)", m.notice, sawProgress)
	}
	e := m.rows()[0]
	if e.stage != publishable {
		t.Fatalf("expected Ready to publish, got %s", e.stage)
	}
	blogDestination := filepath.Join(cfg.blog, "content", "blog", "ep-1")
	if _, err := os.Stat(blogDestination); !os.IsNotExist(err) {
		t.Fatalf("video generation wrote to Hugo: %v", err)
	}
	if !fileExists(filepath.Join(directory, "blog", "index.md")) || !fileExists(wav) {
		t.Fatal("local drafts or source recordings missing after preparation")
	}
	files := filesForVideo(e)
	before, err := stamp(files.output)
	if err != nil {
		t.Fatal(err)
	}
	probe := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name,width,height", "-of", "compact", files.output)
	if data, err := probe.Output(); err != nil || !strings.Contains(string(data), "codec_name=h264") || !strings.Contains(string(data), "codec_name=aac") || !strings.Contains(string(data), "width=320|height=180") {
		t.Fatalf("unexpected video: %v: %s", err, data)
	}
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(p videoProgress) {
		if p.duration > 0 || strings.Contains(p.phase, "Preparing blog") {
			t.Error("transfer regenerated local assets")
		}
	}); err != nil {
		t.Fatal(err)
	}
	if scan(cfg).episodes[0].stage != transferred || contents(t, wav) != "original recording" || !fileExists(master) {
		t.Fatal("storage-disabled transfer did not finish blog copy while preserving source and master audio")
	}
	blogBefore := contents(t, filepath.Join(blogDestination, "index.md"))
	after, _ := stamp(files.output)
	if before != after {
		t.Fatal("unchanged video was overwritten")
	}
	if err := os.WriteFile(filepath.Join(directory, "ep_1-notes.md"), []byte("# A test episode\n\nUpdated description.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if scan(cfg).episodes[0].stage != transferred {
		t.Fatal("notes change invalidated existing drafts")
	}
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(p videoProgress) {
		t.Error("notes change repeated completed work")
	}); err != nil {
		t.Fatal(err)
	}
	after, _ = stamp(files.output)
	if before != after || scan(cfg).episodes[0].stage != transferred {
		t.Fatal("notes change did not preserve completed work")
	}
	if contents(t, filepath.Join(blogDestination, "index.md")) != blogBefore {
		t.Fatal("notes change affected the transferred blog")
	}
	changedColor := e
	changedColor.podcast.spectrumColor = "#ffffff"
	if videoIsCurrent(changedColor) {
		t.Fatal("color change did not invalidate video")
	}
	writeCover(color.RGBA{238, 190, 90, 255})
	if videoIsCurrent(e) || scan(cfg).episodes[0].stage != ready {
		t.Fatal("changed cover did not return episode to Rendered")
	}
	ctx, cancel := context.WithCancel(context.Background())
	err = generateVideo(ctx, e, func(p videoProgress) {
		if p.fraction > 0 {
			cancel()
		}
	})
	cancel()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	after, _ = stamp(files.output)
	if before != after {
		t.Fatal("cancelled replacement overwrote the previous video")
	}
	if paths, _ := filepath.Glob(filepath.Join(output, ".beholder-video-*")); len(paths) != 0 {
		t.Fatalf("temporary render left behind: %v", paths)
	}
	if data, _ := os.ReadFile(legacy); string(data) != "existing REAPER video" {
		t.Fatal("REAPER video was modified")
	}
	state, err := readEpisodeState(files.state)
	if err != nil || state.Posts == nil {
		t.Fatalf("posts state missing: %v", err)
	}
	postsHash := state.Posts.InputHash
	if err := generateVideo(context.Background(), e, func(videoProgress) {}); err != nil {
		t.Fatal(err)
	}
	state, err = readEpisodeState(files.state)
	if err != nil || state.Posts == nil || state.Posts.InputHash != postsHash {
		t.Fatalf("video regeneration erased posts state: %v", err)
	}
	// The FLAC is longer than the MP3 and has its own title, proving that it
	// supplies both the video soundtrack and the spectrum's timing.
	duration, err := audioDuration(context.Background(), files.output)
	if err != nil || duration < 2.95 || duration > 3.1 {
		t.Fatalf("video did not use the FLAC duration: %.3f, %v", duration, err)
	}
	probe = exec.Command("ffprobe", "-v", "error", "-show_entries", "format_tags=title", "-of", "compact", files.output)
	if data, err := probe.Output(); err != nil || !strings.Contains(string(data), "FLAC master video") {
		t.Fatalf("master metadata missing from video: %s, %v", data, err)
	}
	state, err = readEpisodeState(files.state)
	if err != nil || state.Video.Inputs.AudioSource != "final.flac" {
		t.Fatalf("master source was not recorded: %v", err)
	}
	put(t, files.mp3, "changed MP3 is independent of the video master")
	if !videoIsCurrent(e) {
		t.Fatal("changing only the MP3 invalidated a master-based video")
	}
	put(t, master, "a changed master")
	if videoIsCurrent(e) {
		t.Fatal("changed master did not invalidate its video")
	}
}

func TestPaletteFallback(t *testing.T) {
	for _, c := range []color.Color{color.White, color.Black} {
		img := image.NewRGBA(image.Rect(0, 0, 192, 108))
		draw.Draw(img, img.Bounds(), &image.Uniform{c}, image.Point{}, draw.Src)
		chosen := chooseSpectrumColor(img)
		if c == color.White && chosen != "#141414" {
			t.Errorf("white cover: %s", chosen)
		}
		if c == color.Black && chosen != "#f2f2f2" {
			t.Errorf("black cover: %s", chosen)
		}
	}
}
