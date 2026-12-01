package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/charmbracelet/x/term"
)

func advanceEpisode(cfg config, directory, id string, out io.Writer) error {
	if !episodeID.MatchString(id) {
		return fmt.Errorf("episode must be a number or a bonus episode such as s2")
	}
	pod, known, err := podcastAt(directory)
	if err != nil {
		return err
	}
	if !known {
		return fmt.Errorf("run beholder %s from the vodim or zp directory, or add podcast.json to this podcast directory", id)
	}
	base := pod.prefix + "_" + id
	episodeDir := filepath.Join(directory, base)
	info, err := os.Stat(episodeDir)
	created := false
	switch {
	case os.IsNotExist(err):
		if cfg.nextcloud != nil {
			e := episode{podcast: pod, id: id, directory: episodeDir}
			job, err := readArchiveTransaction(cfg.nextcloud, e)
			if err != nil {
				return err
			}
			if job != nil {
				e.title, e.stage, e.archivePending = job.Title, transferred, true
				ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
				defer stop()
				result, err := nextEpisodeStep(ctx, cfg, e, func(p videoProgress) { fmt.Fprintln(out, p.String()) })
				if err == nil {
					fmt.Fprintln(out, result.message)
				}
				return err
			}
			c, err := newNextcloudClient(cfg.nextcloud)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := c.stat(ctx, cfg.nextcloud.archivePath(e)); err == nil {
				fmt.Fprintln(out, "Episode is already archived at "+cfg.nextcloud.archivePath(e))
				return nil
			} else if !nextcloudStatus(err, 404) {
				return err
			}
		}
		if err := createEpisode(directory, base, id, pod.prefix); err != nil {
			return err
		}
		created = true
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("%s exists but is not a directory", episodeDir)
	}
	ep, err := inspectEpisode(cfg, pod, id, episodeDir)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%s / %s · %s\n", pod.name, id, ep.title)
	if created {
		fmt.Fprintln(out, "Prepared episode notes and square/video artwork templates.")
		fmt.Fprintln(out, "Add the title to the notes whenever you know it.")
	}
	fmt.Fprintf(out, "Stage: %s\nNext: %s\nFolder: %s\n", ep.stage, ep.next, episodeDir)
	if created {
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	interactive := false
	if f, ok := out.(*os.File); ok {
		interactive = term.IsTerminal(f.Fd())
	}
	printed := false
	lastPrint := time.Time{}
	message, err := nextEpisodeStep(ctx, cfg, ep, func(p videoProgress) {
		if interactive {
			fmt.Fprintf(out, "\r\033[K%s", p.String())
		} else if p.duration == 0 || p.fraction == 1 || time.Since(lastPrint) >= 5*time.Second {
			fmt.Fprintln(out, p.String())
			lastPrint = time.Now()
		}
		printed = true
	})
	if interactive && printed {
		fmt.Fprintln(out)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(out, message.message)
	return nil
}

type stepResult struct {
	message     string
	archived    bool
	archivePath string
}

// Both Enter and the episode command use this dispatcher. Manual and future
// steps explain the handoff instead of invoking the old release shell script.
func nextEpisodeStep(ctx context.Context, cfg config, selected episode, report func(videoProgress)) (stepResult, error) {
	if selected.stage == archived {
		return stepResult{message: selected.next}, nil
	}
	pod, known, err := podcastAt(filepath.Dir(selected.directory))
	if err != nil {
		return stepResult{}, err
	}
	if !known {
		return stepResult{}, fmt.Errorf("podcast directory is no longer recognized")
	}
	selected.podcast = pod
	if cfg.nextcloud != nil {
		job, err := readArchiveTransaction(cfg.nextcloud, selected)
		if err != nil {
			return stepResult{}, err
		}
		if job != nil {
			return runArchiveStep(ctx, cfg, selected, report)
		}
	}
	e, err := inspectEpisode(cfg, pod, selected.id, selected.directory)
	if err != nil {
		return stepResult{}, err
	}
	switch e.stage {
	case ready, postsPending:
		if _, err := ensureNextcloudShare(ctx, cfg, e, report); err != nil {
			return stepResult{}, err
		}
		if !e.videoCover {
			return stepResult{message: e.next}, nil
		}
		blogURL := ""
		if !e.postsReady {
			report(videoProgress{phase: "Checking templates and episode text…"})
			posts, err := preparePosts(cfg, e)
			if err != nil {
				return stepResult{}, err
			}
			if err := generatePosts(ctx, posts, report); err != nil {
				return stepResult{}, err
			}
			blogURL = posts.data.BlogURL
		}
		if !e.videoReady {
			if err := generateVideo(ctx, e, report); err != nil {
				return stepResult{}, err
			}
		}
		fresh, err := inspectEpisode(cfg, pod, e.id, e.directory)
		if err != nil {
			return stepResult{}, err
		}
		if fresh.stage != publishable {
			return stepResult{message: "Local preparation finished. Next: " + fresh.next}, nil
		}
		message := "Ready to publish · video and local drafts prepared. Edit files in blog/ and posts/, then press Enter to transfer files."
		if blogURL != "" {
			message += " Blog: " + blogURL
		}
		return stepResult{message: message}, nil
	case publishable, reviewBlog:
		blog, err := planBlogCopy(cfg, e)
		if err != nil {
			return stepResult{}, err
		}
		upload, err := planUpload(e)
		if err != nil {
			return stepResult{}, err
		}
		if err := uploadMedia(ctx, upload, report); err != nil {
			return stepResult{}, err
		}
		complete, err := copyBlog(ctx, blog, report)
		if err != nil {
			return stepResult{}, err
		}
		if !complete {
			return stepResult{message: "Review blog copy: edited Hugo files were preserved. Apply each .generated candidate or delete it to keep your version, then press Enter to finish."}, nil
		}
		pod, known, err = podcastAt(filepath.Dir(e.directory))
		if err != nil {
			return stepResult{}, err
		}
		if !known {
			return stepResult{}, fmt.Errorf("podcast configuration changed during transfer")
		}
		fresh, err := inspectEpisode(cfg, pod, e.id, e.directory)
		if err != nil {
			return stepResult{}, err
		}
		if fresh.stage != transferred {
			return stepResult{message: "Transfer finished. Next: " + fresh.next}, nil
		}
		message := "Transferred · blog Markdown and thumbnail copied."
		if upload != nil {
			message += " MP3 and cover uploaded."
		}
		return stepResult{message: message}, nil
	case transferred:
		if cfg.nextcloud != nil {
			return runArchiveStep(ctx, cfg, e, report)
		}
		if e.podcast.storage == nil {
			return stepResult{message: "Transferred · blog files copied. Blog deployment and social posting are manual."}, nil
		}
		return stepResult{message: "Transferred · media uploaded and blog files copied. Blog deployment and social posting are manual."}, nil
	case prepare, render, draft:
		if !e.project || !e.squareCover || e.titleSource == "" {
			return stepResult{message: e.next}, nil
		}
		if cfg.nextcloud != nil {
			if _, err := newNextcloudClient(cfg.nextcloud); err != nil {
				return stepResult{}, err
			}
		}
		if err := renderAudio(ctx, e, report); err != nil {
			return stepResult{}, err
		}
		link, err := ensureNextcloudShare(ctx, cfg, e, report)
		if err != nil {
			return stepResult{}, fmt.Errorf("Audio rendered; Nextcloud sharing needs a retry: %w", err)
		}
		message := "Rendered · final MP3 with metadata/artwork and archival FLAC master are ready. Press Enter again to generate the video from the FLAC and prepare posts."
		if link != "" {
			message += " MP3 share: " + link
		}
		return stepResult{message: message}, nil
	default:
		return stepResult{message: e.next}, nil
	}
}

func runArchiveStep(ctx context.Context, cfg config, e episode, report func(videoProgress)) (stepResult, error) {
	destination, err := archiveEpisode(ctx, cfg, e, report)
	if err != nil {
		return stepResult{}, err
	}
	return stepResult{message: "Archived · " + destination + " · local space freed.", archived: true, archivePath: destination}, nil
}

func createEpisode(directory, base, id, prefix string) error {
	// Stage the starter files together so a missing template leaves no half-made
	// episode directory. Existing episodes never enter this function.
	staging, err := os.MkdirTemp(directory, ".beholder-"+base+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	for _, suffix := range []string{".xcf", "_video.xcf"} {
		source := filepath.Join(directory, prefix+"_xx"+suffix)
		if err := copyTemplate(source, filepath.Join(staging, base+suffix)); err != nil {
			return fmt.Errorf("prepare %s: %w", base, err)
		}
	}
	if err := os.WriteFile(filepath.Join(staging, base+"-notes.md"), []byte("# "+id+"\n"), 0644); err != nil {
		return err
	}
	if err := os.Chmod(staging, 0755); err != nil {
		return err
	}
	return os.Rename(staging, filepath.Join(directory, base))
}

func copyTemplate(source, destination string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return fmt.Errorf("copy %s: %w", source, copyErr)
	}
	return closeErr
}
