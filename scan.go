package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type stage string

const (
	planned      stage = "Planned"
	editing      stage = "Editing"
	prepare      stage = "Prepare render"
	render       stage = "Awaiting render"
	draft        stage = "Draft rendered"
	ready        stage = "Rendered"
	postsPending stage = "Prepare posts"
	publishable  stage = "Ready to publish"
	reviewBlog   stage = "Review blog copy"
	transferred  stage = "Transferred"
	archived     stage = "Archived"
	broken       stage = "Read error"
)

type episode struct {
	podcast                                      podcast
	id, title, titleSource                       string
	directory, notes, blog                       string
	stage                                        stage
	next                                         string
	project, covers                              bool
	audioCover, videoInRPP                       bool
	final, video, draftAudio                     bool
	master                                       bool
	videoCover, videoReady                       bool
	postsReady                                   bool
	postsProblem                                 string
	squareCover, metadataReady, audioNeedsRender bool
	preparationProblem                           string
	mediaUploaded                                bool
	uploadProblem                                string
	blogCopied, blogReview                       bool
	blogProblem                                  string
	shareURL, shareExpiry                        string
	archivePending                               bool
}

type snapshot struct {
	podcasts []podcast
	episodes []episode
	warnings []string
	at       time.Time
}

var (
	episodeID   = regexp.MustCompile(`^(\d+|[sS]\d+)$`)
	titlePrefix = regexp.MustCompile(`^([0-9]+\.)?([0-9]+|[sSбБ][0-9]+)\s*:\s*`)
	placeholder = regexp.MustCompile(`^([0-9]+|[sSбБ][0-9]+)$`)
)

// This prototype infers stages from local artifacts. It does not inspect remote
// files on the server or claim that a blog post has been published.
func scan(cfg config) snapshot {
	result := snapshot{at: time.Now()}
	folders, err := os.ReadDir(cfg.root)
	if err != nil {
		result.warnings = append(result.warnings, err.Error())
		return result
	}
	for _, folder := range folders {
		if !folder.IsDir() && folder.Type()&os.ModeSymlink == 0 {
			continue
		}
		directory := filepath.Join(cfg.root, folder.Name())
		pod, known, err := podcastAt(directory)
		if err != nil {
			result.warnings = append(result.warnings, err.Error())
			continue
		}
		if !known {
			continue
		}
		result.podcasts = append(result.podcasts, pod)
		entries, err := os.ReadDir(directory)
		if err != nil {
			result.warnings = append(result.warnings, fmt.Sprintf("%s: %v", pod.name, err))
			continue
		}
		var episodes []episode
		for _, entry := range entries {
			id, ok := strings.CutPrefix(entry.Name(), pod.prefix+"_")
			if !entry.IsDir() || !ok || !episodeID.MatchString(id) {
				continue
			}
			ep, err := inspectEpisode(cfg, pod, id, filepath.Join(directory, entry.Name()))
			if err != nil {
				ep.stage, ep.next = broken, err.Error()
			}
			episodes = append(episodes, ep)
		}
		sort.Slice(episodes, func(i, j int) bool {
			a, b := episodes[i].id, episodes[j].id
			bonusA, bonusB := strings.HasPrefix(strings.ToLower(a), "s"), strings.HasPrefix(strings.ToLower(b), "s")
			if bonusA != bonusB {
				return !bonusA
			}
			nA, _ := strconv.Atoi(strings.TrimLeft(a, "sS"))
			nB, _ := strconv.Atoi(strings.TrimLeft(b, "sS"))
			return nA < nB
		})
		result.episodes = append(result.episodes, episodes...)
	}
	pending, err := pendingArchiveEpisodes(cfg)
	if err != nil {
		result.warnings = append(result.warnings, "Archive recovery: "+err.Error())
	}
	for _, e := range pending {
		found := false
		for i := range result.episodes {
			if result.episodes[i].directory == e.directory {
				result.episodes[i] = e
				found = true
				break
			}
		}
		if !found {
			result.episodes = append(result.episodes, e)
		}
	}
	return result
}

func inspectEpisode(cfg config, pod podcast, id, directory string) (episode, error) {
	e := episode{podcast: pod, id: id, directory: directory, title: "Untitled"}
	base := pod.prefix + "_" + id
	e.postsReady = localPostsExist(e)
	state, err := readEpisodeState(filesForVideo(e).state)
	if err != nil {
		return e, err
	}
	if state.Share != nil && !state.Share.Revoked {
		e.shareURL, e.shareExpiry = state.Share.URL, state.Share.Expires
	}
	// Once drafts exist, use the saved audio title/blog instead of old notes.
	if !e.postsReady {
		e.notes = findNotes(directory, base)
	}
	if e.notes != "" {
		title, err := titleFromNotes(e.notes)
		if err != nil {
			return e, err
		}
		if title != "" {
			e.title, e.titleSource = title, filepath.Base(e.notes)
		}
	}
	rppPath := filepath.Join(directory, base+".RPP")
	e.project = fileExists(rppPath)
	var projectData []byte
	if e.project {
		data, err := os.ReadFile(rppPath)
		if err != nil {
			return e, err
		}
		projectData = data
		var renderTitle, renderTrack string
		inMetadata := false
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "<RENDER_METADATA" {
				inMetadata = true
			} else if line == ">" {
				inMetadata = false
			}
			if inMetadata {
				if fields, err := rppTokens(line); err == nil && len(fields) == 3 && fields[0] == "TAG" {
					switch fields[1] {
					case "ID3:TIT2":
						renderTitle = fields[2]
					case "ID3:TRCK":
						renderTrack = fields[2]
					}
				}
			}
			if value, ok := strings.CutPrefix(line, "FILE "); ok {
				if filepath.Base(unquote(value)) == base+"_video.png" {
					e.videoInRPP = true
				}
			}
		}
		// A matching track or a managed project with finished drafts avoids
		// importing old template titles while also supporting bonus episodes.
		if e.titleSource == "" && (normalizedID(renderTrack) == normalizedID(id) || (e.postsReady && state.Preparation != nil)) {
			if title := cleanTitle(renderTitle); title != "" {
				e.title, e.titleSource = title, "REAPER render metadata"
			}
		}
	}
	e.videoCover = fileExists(filepath.Join(directory, base+"_video.png"))
	e.squareCover = fileExists(filepath.Join(directory, base+".png"))
	e.covers = e.squareCover && e.videoCover
	e.audioCover = fileExists(filepath.Join(directory, base+"_audio.jpg"))
	e.final = fileExists(filepath.Join(directory, "output", base+"_final.mp3"))
	e.master = fileExists(filesForVideo(e).master)
	e.video = fileExists(filepath.Join(directory, "output", base+"_final.mp4"))
	e.videoReady = e.final && e.videoCover && videoIsCurrent(e)
	outputs, _ := filepath.Glob(filepath.Join(directory, "output", "*.mp3"))
	for _, output := range outputs {
		if strings.HasPrefix(filepath.Base(output), base+"_") && filepath.Base(output) != base+"_final.mp3" {
			e.draftAudio = true
		}
	}
	if fileExists(filepath.Join(directory, "blog", "index.md")) {
		e.blog = filepath.Join(directory, "blog", "index.md")
	} else {
		e.blog = findBlog(cfg.blog, pod.blogPrefix+id)
	}
	if e.titleSource == "" && e.blog != "" {
		data, _ := os.ReadFile(e.blog)
		for _, line := range strings.Split(string(data), "\n") {
			key, value, ok := strings.Cut(line, "=")
			if ok && strings.TrimSpace(key) == "title" {
				e.title, e.titleSource = unquote(value), "blog post"
				break
			}
		}
	}
	// Video generation needs a FLAC master, including for older MP3-only episodes.
	e.audioNeedsRender = e.final && !e.master
	if state.Preparation != nil || ((!e.final || !e.master) && e.project && e.squareCover && e.titleSource != "") {
		plan, err := planMetadata(e, state)
		if err != nil {
			e.preparationProblem = err.Error()
		} else {
			e.metadataReady = plan.current
		}
		if state.Preparation != nil {
			output, stampErr := stamp(filesForVideo(e).mp3)
			e.audioNeedsRender = e.audioNeedsRender || !e.metadataReady || state.Audio == nil || state.Audio.InputHash != state.Preparation.InputHash || stampErr != nil || state.Audio.Output != output
		}
	}
	if state.Audio != nil && state.Audio.Version >= 2 {
		master, stampErr := stamp(filesForVideo(e).master)
		hash, hashErr := audioRenderHash(projectData)
		e.audioNeedsRender = e.audioNeedsRender || state.Audio.Version != audioRenderVersion || state.Audio.Master == nil || stampErr != nil || (state.Audio.Master != nil && *state.Audio.Master != master) || hashErr != nil || state.Audio.RenderHash != hash
		if hashErr != nil {
			e.preparationProblem = hashErr.Error()
		}
	}
	if e.final && !e.audioNeedsRender {
		if !e.postsReady {
			if _, err := preparePosts(cfg, e); err != nil {
				e.postsProblem = err.Error()
			}
		}
		upload, err := planUpload(e)
		if err != nil {
			e.uploadProblem = err.Error()
		} else {
			e.mediaUploaded = upload.current(state.Upload)
		}
		if e.postsReady {
			blog, err := planBlogCopy(cfg, e)
			if err != nil {
				e.blogProblem = err.Error()
			} else {
				e.blogCopied, e.blogReview = blog.current(), blog.needsReview()
			}
		}
	}
	switch {
	case e.audioNeedsRender && !e.metadataReady:
		e.stage, e.next = prepare, "Update metadata and artwork, then render the MP3 and FLAC master in REAPER. Save and close the project first."
	case e.audioNeedsRender:
		e.stage, e.next = render, "Render the MP3 and FLAC master in REAPER. Save and close the project first."
	case e.videoReady && e.postsReady && e.mediaUploaded && e.blogCopied:
		e.stage, e.next = transferred, "Media and blog files are transferred. Blog deployment and social posting are manual."
		if cfg.nextcloud != nil {
			e.next = "Revoke the MP3 share, compress and archive this episode on Nextcloud, then free local space."
		}
	case e.videoReady && e.postsReady && e.blogReview:
		e.stage, e.next = reviewBlog, "Review .generated candidates in the blog directory, then press Enter to finish the transfer."
	case e.videoReady && e.postsReady:
		e.stage, e.next = publishable, "Upload the MP3 and square cover and copy the reviewed blog files."
		if pod.storage == nil {
			e.next = "Copy the reviewed blog files."
		}
	case e.videoReady:
		e.stage, e.next = postsPending, "Generate missing blog and social drafts; the video is already current."
	case e.final && !e.videoCover:
		e.stage, e.next = ready, "Export "+base+"_video.png to generate the video."
	case e.final:
		e.stage, e.next = ready, "Generate the spectrum video and local blog/social drafts."
	case !e.project:
		e.stage, e.next = planned, "Record the episode and save its REAPER project."
	case !e.squareCover:
		e.stage, e.next = editing, "Finish editing and export the square cover for audio artwork."
	case e.titleSource == "":
		e.stage, e.next = prepare, "Add an episode title to the notes before preparing render metadata."
	case !e.metadataReady:
		e.stage, e.next = prepare, "Prepare artwork and metadata, then render in REAPER. Save and close the project first."
	case e.draftAudio:
		e.stage, e.next = draft, "Render the final MP3 and FLAC master in REAPER from the saved project."
	default:
		e.stage, e.next = render, "Press Enter to render the MP3 and FLAC master in REAPER. Save and close the project first."
	}
	if e.preparationProblem != "" && (e.stage == prepare || e.stage == render) {
		e.next = e.preparationProblem
	}
	if e.audioNeedsRender && !e.squareCover {
		e.next = "Export " + base + ".png before preparing the audio render."
	}
	if e.audioNeedsRender && e.titleSource == "" {
		e.next = "Add an episode title to the notes before rendering."
	}
	if e.final && !e.audioNeedsRender && e.postsProblem != "" {
		e.next = "Posts: " + e.postsProblem
	}
	if e.stage == publishable || e.stage == reviewBlog {
		if e.uploadProblem != "" {
			e.next = "Upload: " + e.uploadProblem
		}
		if e.blogProblem != "" {
			e.next = "Blog copy: " + e.blogProblem
		}
	}
	if cfg.nextcloud != nil && (e.stage == ready || e.stage == postsPending) {
		audio, err := stamp(filesForVideo(e).mp3)
		if err == nil && !state.Share.current(cfg.nextcloud, audio) {
			e.next = "Create the Nextcloud MP3 share, then " + strings.ToLower(e.next[:1]) + e.next[1:]
		}
	}
	return e, nil
}

func titleFromNotes(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(strings.TrimPrefix(string(data), "\ufeff"), "\n") {
		if heading, ok := strings.CutPrefix(strings.TrimSpace(line), "# "); ok {
			return cleanTitle(heading), nil
		}
	}
	return "", nil
}

func findNotes(directory, base string) string {
	for _, name := range []string{base + "-notes.md", "notes.md"} {
		path := filepath.Join(directory, name)
		if fileExists(path) {
			return path
		}
	}
	matches, _ := filepath.Glob(filepath.Join(directory, "*-notes.md"))
	if len(matches) == 1 {
		return matches[0]
	}
	return ""
}

func findBlog(root, slug string) string {
	directory, err := resolveBlogDirectory(root, slug)
	if err != nil {
		return ""
	}
	path := filepath.Join(directory, "index.md")
	if fileExists(path) {
		return path
	}
	return ""
}

func cleanTitle(value string) string {
	value = strings.TrimSpace(titlePrefix.ReplaceAllString(strings.TrimSpace(value), ""))
	if placeholder.MatchString(value) {
		return ""
	}
	return value
}

func normalizedID(value string) string {
	return strings.ReplaceAll(strings.ToLower(value), "б", "s")
}

func unquote(value string) string {
	return strings.Trim(strings.TrimSpace(value), "\"'`")
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
