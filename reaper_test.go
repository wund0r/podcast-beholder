package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const renderFixture = "<REAPER_PROJECT 0.1 7.0 1\n  RENDER_FILE output\n  RENDER_PATTERN $project_final\n  RENDER_RANGE 2 0 0 16 1000\n  RENDER_STEMS 16\n  RENDER_NORMALIZE 65 0.1 1 0 0 1 1\n  <RENDER_CFG\n    bDNwbSAAAAAAAAQAAgAAAAAAAAADAAAAQAEAAAAAAAA=\n  >\n  <RENDER_CFG2\n    UE1GRgMAAAAAAAAAAAgAAAAAAACAAAAAgAcAADgEAAAAAIA/AQAAAF8AAAAAAA==\n  >\n  <RENDER_METADATA\n    TAG ID3:TALB OldPodcast\n    TAG ID3:TIT2 OldTitle\n    TAG ID3:TRCK 7\n    TAG ID3:TDRC 1999-01-01\n    TAG ID3:TXXX:Custom \"Keep my custom tag\"\n  >\n  MARKER 1 1 =START 0\n  MARKER 2 3 =END 0\n  <TRACK\n    NAME \"My untouched track\"\n    <ITEM\n      POSITION 0\n      LENGTH 4\n      <SOURCE WAVE\n        FILE source.wav\n      >\n    >\n  >\n>\n"

func audioFixture(t *testing.T) (config, episode) {
	t.Helper()
	cfg, e := postFixture(t, "zp", "1")
	if err := os.Remove(filesForVideo(e).mp3); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filesForVideo(e).master); err != nil {
		t.Fatal(err)
	}
	project := strings.Replace(renderFixture, "  RENDER_FILE", "  RENDER_FMT 0 1 44100\n  RENDER_FILE", 1)
	put(t, filepath.Join(e.directory, "zp_1.RPP"), strings.ReplaceAll(project, "\n", "\r\n"))
	e, err := inspectEpisode(cfg, e.podcast, e.id, e.directory)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, e
}

func TestMetadataAndRenderCopy(t *testing.T) {
	_, e := audioFixture(t)
	plan, err := planMetadata(e, episodeState{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.current || plan.date == "1999-01-01" {
		t.Fatal("inherited metadata treated as current")
	}
	doc, err := parseRPP(plan.updated)
	if err != nil {
		t.Fatal(err)
	}
	tags, err := doc.metadata()
	if err != nil {
		t.Fatal(err)
	}
	if tags["ID3:TALB"] != "Зайду позже" || tags["ID3:TIT2"] != `О "море" и героях` || tags["ID3:TRCK"] != "1" || len(tags["ID3:TYER"]) != 4 || tags["ID3:TXXX:Custom"] != "Keep my custom tag" {
		t.Fatalf("unexpected metadata: %+v", tags)
	}
	trackBefore := string(plan.original[strings.Index(string(plan.original), "  <TRACK"):])
	trackAfter := string(plan.updated[strings.Index(string(plan.updated), "  <TRACK"):])
	if trackBefore != trackAfter || strings.Contains(strings.ReplaceAll(string(plan.updated), "\r\n", ""), "\n") {
		t.Fatal("project body/newlines changed")
	}
	twice, err := doc.withMetadata(plan.values)
	if err != nil || string(twice) != string(plan.updated) {
		t.Fatalf("metadata rewrite not idempotent: %v", err)
	}
	copy, err := renderCopy(plan.updated, filepath.Join(e.directory, "render output", "final.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(copy), "RENDER_RANGE 0 1 3 0 0") || !strings.Contains(string(copy), "<RENDER_CFG2\r\n    "+masterFLACConfig) || strings.Contains(string(copy), "RENDER_PATTERN") {
		t.Fatalf("render copy has wrong bounds/format: %s", copy)
	}
	if !strings.Contains(string(copy), "<RENDER_CFG\r\n    "+mp3CBRConfig) || !strings.Contains(string(copy), "RENDER_FMT 0 1 48000") {
		t.Fatal("render copy did not enforce 128 kbps CBR MP3 / 48 kHz with the saved channel count")
	}
	if !strings.Contains(string(plan.updated), "<RENDER_CFG2") {
		t.Fatal("saved project's secondary format changed")
	}
	// Missing metadata blocks are created, including when project data has quotes.
	bare, _ := parseRPP([]byte("<REAPER_PROJECT\n  <TRACK\n    NAME test\n  >\n>\n"))
	if data, err := bare.withMetadata(plan.values); err != nil || !strings.Contains(string(data), "<RENDER_METADATA") {
		t.Fatalf("metadata insert: %v", err)
	}
	bonus := e
	bonus.id = "s4"
	bonus.podcast.season = 3
	put(t, filepath.Join(e.directory, "zp_s4.RPP"), renderFixture)
	cover, _ := os.ReadFile(filepath.Join(e.directory, "zp_1.png"))
	if err := os.WriteFile(filepath.Join(e.directory, "zp_s4.png"), cover, 0644); err != nil {
		t.Fatal(err)
	}
	p, err := planMetadata(bonus, episodeState{})
	if err != nil {
		t.Fatal(err)
	}
	if p.values["ID3:TRCK"] != nil || !strings.HasPrefix(*p.values["ID3:TIT2"], "3.s4: ") {
		t.Fatal("bonus episode metadata incorrect")
	}
}

// The subprocess fixture exercises cancellation and file promotion without
// launching a GUI as part of go test. A real REAPER smoke test is run separately.
func TestReaperHelperProcess(t *testing.T) {
	mode := os.Getenv("BEHOLDER_TEST_REAPER")
	if mode == "" {
		return
	}
	data, err := os.ReadFile(os.Args[len(os.Args)-1])
	if err != nil {
		panic(err)
	}
	p, err := parseRPP(data)
	if err != nil {
		panic(err)
	}
	e, ok, err := p.entry("RENDER_FILE")
	if err != nil || !ok {
		panic("no render destination")
	}
	f, _ := rppTokens(p.lines[e.start])
	path := f[1]
	if mode == "fail" || mode == "cancel" {
		_ = os.WriteFile(path, []byte("partial render"), 0644)
		if mode == "cancel" {
			time.Sleep(time.Minute)
		}
		os.Exit(3)
	}
	data, err = os.ReadFile(os.Getenv("BEHOLDER_TEST_AUDIO"))
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		panic(err)
	}
	if mode == "missing-master" {
		os.Exit(0)
	}
	master := strings.TrimSuffix(path, filepath.Ext(path)) + ".flac"
	if mode == "partial-master" {
		data = []byte("partial FLAC")
	} else {
		data, err = os.ReadFile(os.Getenv("BEHOLDER_TEST_MASTER"))
		if err != nil {
			panic(err)
		}
	}
	if err := os.WriteFile(master, data, 0644); err != nil {
		panic(err)
	}
	os.Exit(0)
}

func TestAudioWorkflow(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	cfg, e := audioFixture(t)
	if e.stage != prepare || e.videoCover {
		t.Fatalf("square cover alone should allow preparation: %+v", e)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	launcher := filepath.Join(bin, "reaper")
	put(t, launcher, "#!/bin/sh\nexec '"+strings.ReplaceAll(binary, "'", "'\\''")+"' -test.run=^TestReaperHelperProcess$ -- \"$@\"\n")
	if err := os.Chmod(launcher, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BEHOLDER_TEST_REAPER", "success")
	golden := filepath.Join(t.TempDir(), "audio.mp3")
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-i", filepath.Join(e.directory, "zp_1.png"), "-map", "0:a", "-map", "1:v", "-c:a", "libmp3lame", "-b:a", "128k", "-ar", "48000", "-c:v", "copy", "-disposition:v", "attached_pic", "-id3v2_version", "3", "-metadata", "title="+e.title, "-metadata", "album="+e.podcast.name, "-metadata", "artist="+e.podcast.name, golden)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("audio fixture: %v: %s", err, data)
	}
	t.Setenv("BEHOLDER_TEST_AUDIO", golden)
	master := filepath.Join(t.TempDir(), "master.flac")
	cmd = exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-c:a", "flac", "-ar", "48000", "-sample_fmt", "s32", "-bits_per_raw_sample", "24", master)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("master fixture: %v: %s", err, data)
	}
	t.Setenv("BEHOLDER_TEST_MASTER", master)
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {}); err != nil {
		t.Fatal(err)
	}
	state, err := readEpisodeState(filesForVideo(e).state)
	if err != nil || state.Preparation == nil || state.Audio == nil || state.Audio.Master == nil || state.Audio.Version != audioRenderVersion {
		t.Fatalf("render state missing: %v", err)
	}
	if scan(cfg).episodes[0].stage != ready {
		t.Fatal("successful render not recognized")
	}
	before, _ := stamp(filesForVideo(e).mp3)
	masterBefore, err := stamp(filesForVideo(e).master)
	if err != nil || masterBefore != *state.Audio.Master {
		t.Fatalf("master not recorded: %v", err)
	}
	prepared, err := planMetadata(e, state)
	if err != nil || !prepared.current {
		t.Fatalf("metadata immediately stale: %v", err)
	}
	renderProject, err := renderCopy(prepared.updated, golden)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkRenderedMaster(context.Background(), master, renderProject, 2); err != nil {
		t.Fatalf("valid FLAC rejected: %v", err)
	}
	if err := checkRenderedAudio(context.Background(), golden, prepared.values, 3); err == nil {
		t.Fatal("a truncated render with valid tags was accepted")
	}
	if err := checkRenderedMaster(context.Background(), master, renderProject, 3); err == nil {
		t.Fatal("a truncated FLAC master was accepted")
	}
	if err := checkRenderedMaster(context.Background(), golden, renderProject, 2); err == nil {
		t.Fatal("MP3 accepted as a FLAC master")
	}
	for _, bad := range []struct{ name, rate, bits, format string }{{"16bit", "48000", "16", "s16"}, {"44kHz", "44100", "24", "s32"}} {
		path := filepath.Join(t.TempDir(), bad.name+".flac")
		cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=2", "-c:a", "flac", "-ar", bad.rate, "-sample_fmt", bad.format, "-bits_per_raw_sample", bad.bits, path)
		if data, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bad master fixture: %v: %s", err, data)
		}
		if err := checkRenderedMaster(context.Background(), path, renderProject, 2); err == nil {
			t.Fatalf("%s master was accepted", bad.name)
		}
	}
	// A missing or incomplete second output must not replace either old file.
	for _, mode := range []string{"missing-master", "partial-master"} {
		t.Setenv("BEHOLDER_TEST_REAPER", mode)
		if err := renderAudio(context.Background(), e, func(videoProgress) {}); err == nil || !strings.Contains(err.Error(), "master") {
			t.Fatalf("%s was accepted: %v", mode, err)
		}
		after, _ := stamp(filesForVideo(e).mp3)
		masterAfter, _ := stamp(filesForVideo(e).master)
		if before != after || masterBefore != masterAfter {
			t.Fatal("incomplete render replaced previous outputs")
		}
	}
	// A missing FLAC must require rendering, including for old MP3-only records.
	savedMaster := filesForVideo(e).master + ".saved"
	if err := os.Rename(filesForVideo(e).master, savedMaster); err != nil {
		t.Fatal(err)
	}
	if scan(cfg).episodes[0].stage != render {
		t.Fatal("missing managed master did not require rendering")
	}
	if _, err := inputsForVideo(e); !os.IsNotExist(err) {
		t.Fatalf("missing managed master silently fell back to MP3: %v", err)
	}
	legacy := state
	oldAudio := *state.Audio
	oldAudio.Version, oldAudio.Master, oldAudio.RenderHash = 0, nil, ""
	legacy.Audio = &oldAudio
	if err := saveEpisodeState(filesForVideo(e).state, legacy); err != nil {
		t.Fatal(err)
	}
	if scan(cfg).episodes[0].stage != render {
		t.Fatal("legacy MP3-only render did not require a FLAC master")
	}
	if err := os.Rename(savedMaster, filesForVideo(e).master); err != nil {
		t.Fatal(err)
	}
	if scan(cfg).episodes[0].stage != ready {
		t.Fatal("externally supplied FLAC was not recognized")
	}
	oldAudio.Version = 2
	if err := saveEpisodeState(filesForVideo(e).state, legacy); err != nil {
		t.Fatal(err)
	}
	if scan(cfg).episodes[0].stage != render {
		t.Fatal("previous WAV render record did not require the new audio formats")
	}
	if err := saveEpisodeState(filesForVideo(e).state, state); err != nil {
		t.Fatal(err)
	}
	// The saved sample rate/encoder are overridden; mix settings still matter.
	put(t, prepared.projectPath, strings.ReplaceAll(string(prepared.original), "RENDER_FMT 0 1 44100", "RENDER_FMT 0 1 96000"))
	if scan(cfg).episodes[0].stage != ready {
		t.Fatal("overridden sample rate invalidated the audio pair")
	}
	put(t, prepared.projectPath, strings.ReplaceAll(string(prepared.original), "RENDER_NORMALIZE 65", "RENDER_NORMALIZE 64"))
	if scan(cfg).episodes[0].stage != render {
		t.Fatal("changed render settings did not invalidate the audio pair")
	}
	put(t, prepared.projectPath, string(prepared.original))
	artBefore, _ := stamp(prepared.audioCover)
	if err := prepareMetadata(context.Background(), prepared, func(videoProgress) { t.Error("unchanged metadata regenerated") }); err != nil {
		t.Fatal(err)
	}
	artAfter, _ := stamp(prepared.audioCover)
	if artBefore != artAfter {
		t.Fatal("unchanged cover replaced")
	}
	put(t, e.notes, "# 1: New title\n")
	if scan(cfg).episodes[0].stage != prepare {
		t.Fatal("changed title did not require a new render")
	}
	t.Setenv("BEHOLDER_TEST_REAPER", "fail")
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {}); err == nil {
		t.Fatal("failed render accepted")
	}
	after, _ := stamp(filesForVideo(e).mp3)
	masterAfter, _ := stamp(filesForVideo(e).master)
	if before != after || masterBefore != masterAfter || scan(cfg).episodes[0].stage != render {
		t.Fatal("failed replacement damaged final audio or readiness")
	}
	t.Setenv("BEHOLDER_TEST_REAPER", "cancel")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = nextEpisodeStep(ctx, cfg, e, func(p videoProgress) {
		if strings.Contains(p.phase, "elapsed") {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled render: %v", err)
	}
	after, _ = stamp(filesForVideo(e).mp3)
	masterAfter, _ = stamp(filesForVideo(e).master)
	if before != after || masterBefore != masterAfter {
		t.Fatal("cancellation replaced the previous audio pair")
	}
	for _, pattern := range []string{".beholder-render-*", "output/.beholder-audio-*"} {
		paths, _ := filepath.Glob(filepath.Join(e.directory, pattern))
		if len(paths) != 0 {
			t.Fatal(fmt.Sprint("temporary files left behind: ", paths))
		}
	}
}

func TestAudioPairRollback(t *testing.T) {
	for _, failure := range []string{"second output", "state write"} {
		t.Run(failure, func(t *testing.T) {
			root := t.TempDir()
			files := videoFiles{mp3: filepath.Join(root, "final.mp3"), master: filepath.Join(root, "master.flac"), state: filepath.Join(root, "state.json")}
			put(t, files.mp3, "previous MP3")
			put(t, files.master, "previous master")
			staging := filepath.Join(root, "staging")
			mp3, master := filepath.Join(staging, "final.mp3"), filepath.Join(staging, "master.flac")
			put(t, mp3, "new MP3")
			if failure == "state write" {
				put(t, master, "new master")
				if err := os.Mkdir(files.state, 0755); err != nil {
					t.Fatal(err)
				}
			}
			if err := promoteAudioPair(staging, mp3, master, files, episodeState{}); err == nil {
				t.Fatal("promotion failure reported success")
			}
			if contents(t, files.mp3) != "previous MP3" || contents(t, files.master) != "previous master" {
				t.Fatal("failed promotion left a mismatched audio pair")
			}
			if paths, _ := filepath.Glob(filepath.Join(root, ".beholder-audio-backup-*")); len(paths) != 0 {
				t.Fatalf("successful rollback left backups: %v", paths)
			}
		})
	}
}

func TestNotesDoNotInvalidateAudioAfterDrafts(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	for _, id := range []string{"122", "s2"} {
		t.Run(id, func(t *testing.T) {
			cfg, e := postFixture(t, "vodim", id)
			e.title = `"A quoted episode title"`
			project := filepath.Join(e.directory, e.podcast.prefix+"_"+id+".RPP")
			put(t, project, renderFixture)
			plan, err := planMetadata(e, episodeState{})
			if err != nil {
				t.Fatal(err)
			}
			if err := prepareMetadata(context.Background(), plan, func(videoProgress) {}); err != nil {
				t.Fatal(err)
			}
			files := filesForVideo(e)
			state, err := readEpisodeState(files.state)
			if err != nil {
				t.Fatal(err)
			}
			mp3, _ := stamp(files.mp3)
			master, _ := stamp(files.master)
			hash, err := audioRenderHash([]byte(contents(t, project)))
			if err != nil {
				t.Fatal(err)
			}
			state.Audio = &audioRecord{Version: audioRenderVersion, InputHash: plan.inputHash, Output: mp3, Master: &master, RenderHash: hash}
			if err := saveEpisodeState(files.state, state); err != nil {
				t.Fatal(err)
			}
			posts, err := preparePosts(cfg, e)
			if err != nil {
				t.Fatal(err)
			}
			if err := generatePosts(context.Background(), posts, func(videoProgress) {}); err != nil {
				t.Fatal(err)
			}
			put(t, e.notes, "# Unrelated new title\n\nUnrelated notes.\n")
			fresh, err := inspectEpisode(cfg, e.podcast, id, e.directory)
			if err != nil || fresh.stage != ready || fresh.audioNeedsRender {
				t.Fatalf("notes edit invalidated finished audio: %+v, %v", fresh, err)
			}
		})
	}
}
