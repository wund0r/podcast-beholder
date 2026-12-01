package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestUploadDestinationsAndConfig(t *testing.T) {
	for _, tc := range []struct{ show, id, directory, audio, cover string }{
		{"vodim", "79", "vodim/3-79", "vodim_3-79.mp3", "vodim_3-79_logo.png"},
		{"zp", "122", "zp/122", "zp_122.mp3", "zp_122_logo.png"},
		{"vodim", "s4", "vodim/3-s4", "vodim_3-s4.mp3", "vodim_3-s4_logo.png"},
	} {
		t.Run(tc.show+tc.id, func(t *testing.T) {
			_, e := postFixture(t, tc.show, tc.id)
			p, err := planUpload(e)
			if err != nil {
				t.Fatal(err)
			}
			if p.destination.Host != "wundor@cloudsdale.eq.testchamber.one" || p.destination.Directory != "/srv/rpgbasement/data/podcast/"+tc.directory || filepath.Base(p.destination.Audio) != tc.audio || filepath.Base(p.destination.Cover) != tc.cover {
				t.Fatalf("script naming changed: %+v", p.destination)
			}
			if p.cover != filepath.Join(e.directory, e.podcast.prefix+"_"+e.id+".png") {
				t.Fatal("must upload the original square PNG")
			}
		})
	}
	directory := filepath.Join(t.TempDir(), "vodim")
	put(t, filepath.Join(directory, "podcast.json"), `{"storage":{"host":"test-storage"}}`)
	pod, _, err := podcastAt(directory)
	if err != nil {
		t.Fatal(err)
	}
	if pod.storage.Host != "test-storage" || pod.storage.Podcast != "vodim" {
		t.Fatalf("partial storage override: %+v", pod.storage)
	}
	defaults, _, err := podcastAt(filepath.Join(t.TempDir(), "vodim"))
	if err != nil || defaults.storage.Host != "wundor@cloudsdale.eq.testchamber.one" {
		t.Fatal("override mutated shared defaults")
	}
	put(t, filepath.Join(directory, "podcast.json"), `{"storage":null}`)
	pod, _, err = podcastAt(directory)
	if err != nil || pod.storage != nil {
		t.Fatal("storage opt-out failed")
	}
	put(t, filepath.Join(directory, "podcast.json"), `{"storage":{"host":"-oProxyCommand=bad"}}`)
	if _, _, err := podcastAt(directory); err == nil {
		t.Fatal("SSH option accepted as a host")
	}
}

// Exercise the actual argument construction and remote shell commands, while
// substituting local executables so tests never connect to a storage server.
func uploadTestTransport(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "transfers.log")
	t.Setenv("BEHOLDER_UPLOAD_LOG", log)
	t.Setenv("BEHOLDER_UPLOAD_MODE", "success")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	put(t, filepath.Join(bin, "ssh"), `#!/bin/sh
set -e
while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do shift; done
shift
[ "$1" = "test-storage" ] || exit 97
shift
exec /bin/sh -c "$1"
`)
	put(t, filepath.Join(bin, "scp"), `#!/bin/sh
set -e
src=''
dst=''
for arg do src="$dst"; dst="$arg"; done
case "$dst" in test-storage:*) dst=${dst#test-storage:} ;; *) exit 97 ;; esac
printf 'scp:%s\n' "$src" >> "$BEHOLDER_UPLOAD_LOG"
case "$src" in
  *.mp3)
    if [ "$BEHOLDER_UPLOAD_MODE" = fail ]; then printf partial > "$dst"; exit 3; fi
    if [ "$BEHOLDER_UPLOAD_MODE" = cancel ]; then printf partial > "$dst"; sleep 30; exit 3; fi
    ;;
esac
cp -- "$src" "$dst"
`)
	for _, name := range []string{"ssh", "scp"} {
		if err := os.Chmod(filepath.Join(bin, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	return log
}

func uploadFixture(t *testing.T) (config, episode) {
	t.Helper()
	cfg, e := postFixture(t, "zp", "122")
	root := filepath.Join(t.TempDir(), "storage with 'quotes'")
	settings, _ := json.Marshal(map[string]any{"storage": storageConfig{Host: "test-storage", Root: root, Podcast: "zp"}})
	put(t, filepath.Join(filepath.Dir(e.directory), "podcast.json"), string(settings))
	pod, _, err := podcastAt(filepath.Dir(e.directory))
	if err != nil {
		t.Fatal(err)
	}
	e.podcast = pod
	return cfg, e
}

func TestUploadWorkflowRetryAndReadiness(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	log := uploadTestTransport(t)
	cfg, e := uploadFixture(t)
	wav := filepath.Join(e.directory, "recording.wav")
	put(t, wav, "original recording")
	// Supply a current video; the first action should only generate local drafts.
	cover, _ := os.ReadFile(filepath.Join(e.directory, "zp_122.png"))
	if err := os.WriteFile(filesForVideo(e).cover, cover, 0644); err != nil {
		t.Fatal(err)
	}
	put(t, filesForVideo(e).output, "existing spectrum video")
	inputs, err := inputsForVideo(e)
	if err != nil {
		t.Fatal(err)
	}
	video, _ := stamp(filesForVideo(e).output)
	state := episodeState{Video: videoRecord{Inputs: inputs, Output: video}}
	if err := saveEpisodeState(filesForVideo(e).state, state); err != nil {
		t.Fatal(err)
	}
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {}); err != nil {
		t.Fatalf("local preparation: %v", err)
	}
	if got := scan(cfg).episodes[0].stage; got != publishable {
		t.Fatalf("expected Ready to publish, got %s", got)
	}
	blogDestination := filepath.Join(cfg.blog, "content", "blog", "zp-122")
	if _, err := os.Stat(blogDestination); !os.IsNotExist(err) {
		t.Fatalf("local generation wrote to Hugo: %v", err)
	}
	if fileExists(log) {
		t.Fatal("local generation uploaded media")
	}
	if !fileExists(wav) {
		t.Fatal("scanning deleted an episode WAV")
	}
	p, err := planUpload(e)
	if err != nil {
		t.Fatal(err)
	}
	put(t, p.destination.Audio, "previously published audio")
	t.Setenv("BEHOLDER_UPLOAD_MODE", "fail")
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {}); err == nil {
		t.Fatal("failed upload reported success")
	}
	if contents(t, wav) != "original recording" {
		t.Fatal("failed upload changed the source WAV")
	}
	if _, err := os.Stat(blogDestination); !os.IsNotExist(err) {
		t.Fatalf("failed upload copied the blog: %v", err)
	}
	if contents(t, p.destination.Audio) != "previously published audio" {
		t.Fatal("failed transfer replaced the published MP3")
	}
	if contents(t, p.destination.Cover) != string(cover) {
		t.Fatal("square cover missing")
	}
	state, err = readEpisodeState(filesForVideo(e).state)
	if err != nil {
		t.Fatal(err)
	}
	if state.Upload == nil || state.Upload.Inputs.Cover != p.inputs.Cover || state.Upload.Inputs.Audio == p.inputs.Audio {
		t.Fatal("per-file upload state incorrect")
	}
	postsHash := state.Posts.InputHash
	t.Setenv("BEHOLDER_UPLOAD_MODE", "success")
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(progress videoProgress) {
		if progress.duration > 0 || strings.Contains(progress.phase, "Preparing blog") {
			t.Error("retry regenerated local assets")
		}
	}); err != nil {
		t.Fatal(err)
	}
	if got := scan(cfg).episodes[0].stage; got != transferred {
		t.Fatalf("expected Transferred, got %s", got)
	}
	if contents(t, wav) != "original recording" {
		t.Fatal("successful transfer changed the source WAV")
	}
	if contents(t, p.destination.Audio) != contents(t, p.audio) {
		t.Fatal("wrong uploaded MP3")
	}
	if count := strings.Count(contents(t, log), "scp:"); count != 3 {
		t.Fatalf("retry should skip cover: %d transfers", count)
	}
	state, err = readEpisodeState(filesForVideo(e).state)
	if err != nil || state.Posts.InputHash != postsHash || state.Video.Output != video {
		t.Fatal("upload damaged video/posts state")
	}
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) { t.Error("ready episode performed work") }); err != nil {
		t.Fatal(err)
	}
	put(t, wav, "left over from an older release")
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(progress videoProgress) {
		t.Errorf("transferred episode performed work: %s", progress.phase)
	}); err != nil {
		t.Fatal(err)
	}
	if contents(t, wav) != "left over from an older release" {
		t.Fatal("revisiting a transferred episode changed the source WAV")
	}
	put(t, e.notes, "# 122: О \"море\" и героях\n\nNew announcement text.\n")
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {}); err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(contents(t, log), "scp:"); count != 3 {
		t.Fatal("text-only change repeated uploads")
	}
	state, err = readEpisodeState(filesForVideo(e).state)
	if err != nil || !p.current(state.Upload) {
		t.Fatal("notes change lost upload state")
	}
	put(t, wav, "original recording after editing drafts")
	telegram := filepath.Join(e.directory, "posts", "telegram.txt")
	put(t, telegram, "Manually edited announcement.")
	put(t, e.notes, "# 122: О \"море\" и героях\n\nAnother description.\n")
	message, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {})
	if err != nil || !strings.HasPrefix(message.message, "Transferred") || !fileExists(wav) {
		t.Fatalf("editing a local draft invalidated the transfer: %s, %v", message.message, err)
	}
	if contents(t, telegram) != "Manually edited announcement." || fileExists(telegram+".generated") {
		t.Fatal("local edit was changed or received a candidate")
	}
	if contents(t, wav) != "original recording after editing drafts" || strings.Count(contents(t, log), "scp:") != 3 {
		t.Fatal("draft edits changed the recording or repeated uploads")
	}
	changed := *p
	changed.destination.Directory += "-other"
	if changed.current(state.Upload) {
		t.Fatal("changed destination treated as uploaded")
	}
	leftovers, _ := filepath.Glob(filepath.Join(p.destination.Directory, ".*.beholder-upload-*"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary uploads left behind: %v", leftovers)
	}
}

func TestUploadCancellationAndChangedFile(t *testing.T) {
	log := uploadTestTransport(t)
	_, e := uploadFixture(t)
	p, err := planUpload(e)
	if err != nil {
		t.Fatal(err)
	}
	put(t, p.destination.Audio, "old audio")
	t.Setenv("BEHOLDER_UPLOAD_MODE", "cancel")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = uploadMedia(ctx, p, func(progress videoProgress) {
		if strings.HasPrefix(progress.phase, "Uploading MP3") && strings.Contains(progress.phase, "elapsed") {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	if contents(t, p.destination.Audio) != "old audio" {
		t.Fatal("cancelled transfer replaced published file")
	}
	t.Setenv("BEHOLDER_UPLOAD_MODE", "success")
	if err := uploadMedia(context.Background(), p, func(videoProgress) {}); err != nil {
		t.Fatal(err)
	}
	put(t, p.audio, "a new final audio render")
	updated, err := planUpload(e)
	if err != nil {
		t.Fatal(err)
	}
	if err := uploadMedia(context.Background(), updated, func(videoProgress) {}); err != nil {
		t.Fatal(err)
	}
	if contents(t, p.destination.Audio) != "a new final audio render" || strings.Count(contents(t, log), "scp:") != 4 {
		t.Fatal("changed audio did not replace only its upload")
	}
}
