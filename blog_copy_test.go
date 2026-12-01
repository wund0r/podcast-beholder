package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func transferFixture(t *testing.T) (config, episode, string) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	log := uploadTestTransport(t)
	cfg, e := uploadFixture(t)
	f := filesForVideo(e)
	put(t, f.cover, contents(t, filepath.Join(e.directory, "zp_122.png")))
	put(t, f.output, "existing spectrum video")
	inputs, err := inputsForVideo(e)
	if err != nil {
		t.Fatal(err)
	}
	output, err := stamp(f.output)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveEpisodeState(f.state, episodeState{Video: videoRecord{Inputs: inputs, Output: output}}); err != nil {
		t.Fatal(err)
	}
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {}); err != nil {
		t.Fatal(err)
	}
	if scan(cfg).episodes[0].stage != publishable || fileExists(log) {
		t.Fatal("local preparation did not stop before transfer")
	}
	return cfg, e, log
}

func TestBlogCopyFailureAndReviewedDraft(t *testing.T) {
	cfg, e, log := transferFixture(t)
	wav := filepath.Join(e.directory, "recording.wav")
	put(t, wav, "original recording")
	local := filepath.Join(e.directory, "blog", "index.md")
	edited := contents(t, local) + "\nAn editorial addition.\n"
	put(t, local, edited)
	dest := filepath.Join(cfg.blog, "content", "blog", "zp-122", "index.md")
	// Fail after uploads and the thumbnail copy have completed.
	if err := os.MkdirAll(dest, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {}); err == nil {
		t.Fatal("copy failure reported success")
	}
	if !fileExists(wav) || strings.Count(contents(t, log), "scp:") != 2 {
		t.Fatal("failed copy lost recordings or did not retain completed uploads")
	}
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(p videoProgress) {
		if strings.Contains(p.phase, "Uploading") || strings.Contains(p.phase, "Preparing blog") || p.duration > 0 {
			t.Errorf("retry repeated completed work: %s", p.phase)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if contents(t, dest) != edited || contents(t, local) != edited {
		t.Fatal("transfer did not preserve the reviewed draft verbatim")
	}
	if contents(t, wav) != "original recording" || scan(cfg).episodes[0].stage != transferred {
		t.Fatal("successful retry did not finish transfer while preserving the recording")
	}
	if contents(t, filepath.Join(filepath.Dir(dest), "thumbnail.webp")) != contents(t, filepath.Join(e.directory, "blog", "thumbnail.webp")) {
		t.Fatal("thumbnail copy differs from the local draft")
	}
	put(t, local, edited+"A later edit.\n")
	if scan(cfg).episodes[0].stage != publishable {
		t.Fatal("changed local blog should need another copy")
	}
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {}); err != nil {
		t.Fatal(err)
	}
	if contents(t, dest) != contents(t, local) || strings.Count(contents(t, log), "scp:") != 2 {
		t.Fatal("blog-only edit did not copy without repeating uploads")
	}
}

func TestOldLocalCandidatesDoNotBlockTransfer(t *testing.T) {
	cfg, e, _ := transferFixture(t)
	local := filepath.Join(e.directory, "blog", "index.md")
	telegram := filepath.Join(e.directory, "posts", "telegram.txt")
	put(t, local, contents(t, local)+"\nFinal edited blog text.\n")
	put(t, telegram, "Final edited announcement.")
	state, err := readEpisodeState(filesForVideo(e).state)
	if err != nil {
		t.Fatal(err)
	}
	state.Posts.Complete, state.Posts.InputHash = false, "outdated generation inputs"
	for _, path := range []string{local, telegram} {
		put(t, path+".generated", "Old proposed replacement.")
		record := state.Posts.Files[path]
		record.Candidate = digest([]byte("Old proposed replacement."))
		state.Posts.Files[path] = record
	}
	if err := saveEpisodeState(filesForVideo(e).state, state); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.notes); err != nil {
		t.Fatal(err)
	}
	if got := scan(cfg).episodes[0].stage; got != publishable {
		t.Fatalf("local candidates blocked transfer: %s", got)
	}
	if _, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {}); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(cfg.blog, "content", "blog", "zp-122", "index.md")
	if contents(t, dest) != contents(t, local) || contents(t, telegram) != "Final edited announcement." || scan(cfg).episodes[0].stage != transferred {
		t.Fatal("transfer did not use the edited local drafts")
	}
}

func TestBlogCopyReview(t *testing.T) {
	for _, apply := range []bool{false, true} {
		name := "keep"
		if apply {
			name = "apply"
		}
		t.Run(name, func(t *testing.T) {
			cfg, e, log := transferFixture(t)
			wav := filepath.Join(e.directory, "recording.wav")
			put(t, wav, "keep while reviewing")
			dest := filepath.Join(cfg.blog, "content", "blog", "zp-122", "index.md")
			put(t, dest, "Existing handwritten blog post.\n")
			message, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {})
			if err != nil || !strings.HasPrefix(message.message, "Review blog copy:") {
				t.Fatalf("copy conflict: %s, %v", message.message, err)
			}
			if scan(cfg).episodes[0].stage != reviewBlog || !fileExists(wav) || contents(t, dest) != "Existing handwritten blog post.\n" {
				t.Fatal("blog conflict did not preserve original and WAVs")
			}
			if apply {
				if err := os.Rename(dest+".generated", dest); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Remove(dest + ".generated"); err != nil {
				t.Fatal(err)
			}
			if _, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {}); err != nil {
				t.Fatal(err)
			}
			if contents(t, wav) != "keep while reviewing" || scan(cfg).episodes[0].stage != transferred || strings.Count(contents(t, log), "scp:") != 2 {
				t.Fatal("resolving the copy review changed the recording or repeated uploads")
			}
			expected := "Existing handwritten blog post.\n"
			if apply {
				expected = contents(t, filepath.Join(e.directory, "blog", "index.md"))
			}
			if contents(t, dest) != expected {
				t.Fatal("review decision was not preserved")
			}
		})
	}
}

func TestLegacyPostRecords(t *testing.T) {
	for _, pending := range []bool{false, true} {
		name := "complete"
		if pending {
			name = "pending blog review"
		}
		t.Run(name, func(t *testing.T) {
			cfg, e, log := transferFixture(t)
			path := filesForVideo(e).state
			state, err := readEpisodeState(path)
			if err != nil {
				t.Fatal(err)
			}
			upload, err := planUpload(e)
			if err != nil {
				t.Fatal(err)
			}
			state.Upload = &uploadRecord{Destination: upload.destination, Inputs: upload.inputs}
			dest := filepath.Join(cfg.blog, "content", "blog", "zp-122")
			for _, name := range []string{"index.md", "thumbnail.webp"} {
				local := filepath.Join(e.directory, "blog", name)
				put(t, filepath.Join(dest, name), contents(t, local))
				state.Posts.Files[filepath.Join(dest, name)] = state.Posts.Files[local]
			}
			if pending {
				index := filepath.Join(dest, "index.md")
				record := state.Posts.Files[index]
				record.Candidate = record.Desired
				state.Posts.Files[index] = record
				state.Posts.Complete = false
				put(t, index+".generated", contents(t, index))
				put(t, index, "An edited legacy post.")
			}
			if err := saveEpisodeState(path, state); err != nil {
				t.Fatal(err)
			}
			before := contents(t, path)
			expected := transferred
			if pending {
				expected = reviewBlog
			}
			if got := scan(cfg).episodes[0].stage; got != expected {
				t.Fatalf("legacy stage: %s, want %s", got, expected)
			}
			if contents(t, path) != before || fileExists(log) {
				t.Fatal("scanning migrated state on disk or uploaded media")
			}
			if pending {
				if err := os.Remove(filepath.Join(dest, "index.md.generated")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {}); err != nil {
				t.Fatal(err)
			}
			if scan(cfg).episodes[0].stage != transferred || fileExists(log) {
				t.Fatal("legacy transfer was unnecessarily repeated")
			}
		})
	}
}
