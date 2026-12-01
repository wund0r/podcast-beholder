package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/BurntSushi/toml"
)

//go:embed templates/*/*.tmpl
var postTemplates embed.FS

var templateNames = []string{"blog.md.tmpl", "telegram.txt.tmpl", "youtube.txt.tmpl", "vk.txt.tmpl"}

const postGenerationVersion = 2

type postFileRecord struct {
	Hash      string `json:"hash"`
	Desired   string `json:"desired"`
	Candidate string `json:"candidate,omitempty"`
}
type postsRecord struct {
	Complete  bool                      `json:"complete"`
	InputHash string                    `json:"input_hash"`
	Date      string                    `json:"date"`
	Metadata  postMetadata              `json:"metadata"`
	Files     map[string]postFileRecord `json:"files"`
}
type postsPlan struct {
	episode                         episode
	data                            postData
	metadata                        postMetadata
	inputHash, blogDirectory, cover string
	files                           map[string][]byte
	previous                        *postsRecord
}

func digest(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
func fileDigest(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return digest(data), nil
}

func templateSources(pod podcast) (map[string]string, error) {
	set := pod.templateSet
	if set == "" {
		set = "zp"
	}
	if pod.templatesDir != "" {
		info, err := os.Stat(pod.templatesDir)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("templates_dir is not a directory: %s", pod.templatesDir)
		}
	}
	sources := map[string]string{}
	for _, name := range templateNames {
		data, err := postTemplates.ReadFile("templates/" + set + "/" + name)
		if err != nil {
			return nil, err
		}
		if pod.templatesDir != "" {
			local, err := os.ReadFile(filepath.Join(pod.templatesDir, name))
			if err == nil {
				data = local
			} else if !os.IsNotExist(err) {
				return nil, err
			}
		}
		sources[name] = string(data)
	}
	return sources, nil
}

func tomlValue(v any) (string, error) {
	encoded, err := toml.Marshal(map[string]any{"value": v})
	return strings.TrimSpace(strings.TrimPrefix(string(encoded), "value = ")), err
}

// Inspect the original neighbours so shared spaces in " - - " count for both
// hyphens. Only ordinary ASCII spaces qualify, not tabs or other whitespace.
func normalizePostDashes(data []byte) []byte {
	var result bytes.Buffer
	for i, c := range data {
		if c == '-' && i > 0 && i+1 < len(data) && data[i-1] == ' ' && data[i+1] == ' ' {
			result.WriteString("–")
		} else {
			result.WriteByte(c)
		}
	}
	return result.Bytes()
}

func preparePosts(cfg config, e episode) (*postsPlan, error) {
	directory, err := filepath.Abs(e.directory)
	if err != nil {
		return nil, err
	}
	e.directory = directory
	state, err := readEpisodeState(filesForVideo(e).state)
	if err != nil {
		return nil, err
	}
	plan := &postsPlan{episode: e, files: map[string][]byte{}, previous: state.Posts}
	if state.Posts != nil {
		plan.metadata = state.Posts.Metadata
		plan.data.Date = state.Posts.Date
	}
	// Existing drafts belong to the user. Do not even read notes, templates or
	// Hugo settings once all local files exist.
	if plan.current() {
		return plan, nil
	}
	e.notes = findNotes(directory, e.podcast.prefix+"_"+e.id)
	root, err := filepath.Abs(cfg.blog)
	if err != nil {
		return nil, err
	}
	settings, err := readBlogSettings(root)
	if err != nil {
		return nil, err
	}
	blogDirectory, err := resolveBlogDirectory(root, e.podcast.blogPrefix+e.id)
	if err != nil {
		return nil, err
	}
	plan.blogDirectory = blogDirectory
	// The episode copy is the editable draft. Import Hugo metadata only before
	// a local draft exists; generation itself never writes into the blog repo.
	blogPath := filepath.Join(directory, "blog", "index.md")
	existing, err := os.ReadFile(blogPath)
	localBlog := err == nil
	if os.IsNotExist(err) {
		blogPath = filepath.Join(blogDirectory, "index.md")
		existing, err = os.ReadFile(blogPath)
	}
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err == nil {
		// The existing blog will be kept verbatim, so missing social drafts
		// must use its actual metadata, whether or not it has been edited.
		plan.metadata, err = metadataFrom(existing)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", blogPath, err)
		}
	}
	meta := plan.metadata
	d := postData{Episode: e.id, EpisodeValue: e.id, Season: e.podcast.season, Title: e.title, Author: settings.Author, Tags: e.podcast.tags, Slug: meta.Slug, URL: meta.URL, BlogSlug: filepath.Base(blogDirectory)}
	d.Podcast.Name, d.Podcast.Key = e.podcast.name, e.podcast.templateSet
	if len(d.Tags) == 0 {
		d.Tags = []string{e.podcast.prefix}
	}
	if n, err := strconv.ParseInt(e.id, 10, 64); err == nil {
		d.EpisodeValue = n
	}
	if e.titleSource == "" || strings.TrimSpace(e.title) == "" {
		return nil, fmt.Errorf("add an episode title to the notes before generating posts")
	}
	d.Description, err = notesDescription(e.notes)
	if err != nil {
		return nil, err
	}
	d.DescriptionText = plainDescription(d.Description)
	d.Chapters, err = readChapters(filepath.Join(directory, e.podcast.prefix+"_"+e.id+".RPP"))
	if err != nil {
		return nil, err
	}
	d.YouTubeChapters = youtubeChapters(d.Chapters)
	d.Summary = d.Title
	if d.DescriptionText != "" {
		d.Summary = strings.SplitN(d.DescriptionText, "\n\n", 2)[0]
	}
	if e.podcast.templateSet == "vodim" {
		d.Summary = fmt.Sprintf("%s Halls of Arden Vul %s", e.podcast.name, e.id)
	}
	if meta.Summary != "" && meta.Summary != "SUMM" {
		d.Summary = meta.Summary
	}
	if meta.Author != "" {
		d.Author = meta.Author
	}
	if meta.Season != 0 {
		d.Season = meta.Season
	}
	if meta.Tags != nil {
		d.Tags = meta.Tags
	}
	d.Date = meta.Date
	if d.Date == "" && state.Posts != nil {
		d.Date = state.Posts.Date
	}
	if d.Date == "" {
		d.Date = time.Now().Format("2006-01-02")
	}
	if _, err := time.Parse("2006-01-02", d.Date); err != nil {
		return nil, fmt.Errorf("invalid post date %q", d.Date)
	}
	media, err := stamp(filesForVideo(e).mp3)
	if err != nil {
		return nil, err
	}
	d.AudioBytes = media.Size
	plan.cover = filepath.Join(directory, e.podcast.prefix+"_"+e.id+".png")
	coverStamp, err := stamp(plan.cover)
	if err != nil {
		return nil, fmt.Errorf("blog thumbnail needs the square cover: %w", err)
	}
	d.BlogURL, err = blogPostURL(settings.BaseURL, blogDirectory, d.Slug, d.URL)
	if err != nil {
		return nil, err
	}
	sources, err := templateSources(e.podcast)
	if err != nil {
		return nil, err
	}
	parsed := map[string]*template.Template{}
	for _, name := range templateNames {
		t, err := template.New(name).Delims("[[", "]]").Option("missingkey=error").Funcs(template.FuncMap{"toml": tomlValue}).Parse(sources[name])
		if err != nil {
			return nil, err
		}
		parsed[name] = t
	}
	execute := func(name string) ([]byte, error) {
		var b bytes.Buffer
		if err := parsed[name].Execute(&b, d); err != nil {
			return nil, err
		}
		return append(bytes.TrimSpace(normalizePostDashes(b.Bytes())), '\n'), nil
	}
	blog, err := execute("blog.md.tmpl")
	if err != nil {
		return nil, err
	}
	// A custom blog template can set slug/url too. Resolve that before rendering
	// social posts so every link points at the actual generated Hugo page.
	generatedMeta, err := metadataFrom(blog)
	if err != nil {
		return nil, fmt.Errorf("blog template: %w", err)
	}
	if localBlog {
		// Links must follow the draft the user will actually copy, including
		// overrides of a slug/url hardcoded in a custom template.
		generatedMeta.Slug, generatedMeta.URL = meta.Slug, meta.URL
	}
	d.BlogURL, err = blogPostURL(settings.BaseURL, blogDirectory, generatedMeta.Slug, generatedMeta.URL)
	if err != nil {
		return nil, err
	}
	blog, err = execute("blog.md.tmpl")
	if err != nil {
		return nil, err
	}
	plan.files[filepath.Join(directory, "blog", "index.md")] = blog
	for _, name := range templateNames[1:] {
		content, err := execute(name)
		if err != nil {
			return nil, err
		}
		plan.files[filepath.Join(directory, "posts", strings.TrimSuffix(name, ".tmpl"))] = content
	}
	plan.data = d
	input, _ := json.Marshal(struct {
		Version     int
		Data        postData
		Templates   map[string]string
		Cover       fileStamp
		Destination string
	}{postGenerationVersion, d, sources, coverStamp, blogDirectory})
	plan.inputHash = digest(input)
	return plan, nil
}

func (p *postsPlan) current() bool {
	return localPostsExist(p.episode)
}

func localPostsExist(e episode) bool {
	for _, path := range localPostPaths(e) {
		if !fileExists(path) {
			return false
		}
	}
	return true
}

func localPostPaths(e episode) []string {
	var paths []string
	for _, name := range []string{"blog/index.md", "blog/thumbnail.webp", "posts/telegram.txt", "posts/youtube.txt", "posts/vk.txt"} {
		paths = append(paths, filepath.Join(e.directory, name))
	}
	return paths
}

func (p *postsPlan) paths() []string {
	return localPostPaths(p.episode)
}

func generatePosts(ctx context.Context, p *postsPlan, report func(videoProgress)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.current() {
		return nil
	}
	report(videoProgress{phase: "Preparing blog and social posts…"})
	staging, err := os.MkdirTemp(p.episode.directory, ".beholder-posts-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	thumbnail := filepath.Join(staging, "thumbnail.webp")
	files := map[string][]byte{}
	for path, data := range p.files {
		files[path] = data
	}
	thumbnailPath := filepath.Join(p.episode.directory, "blog", "thumbnail.webp")
	if !fileExists(thumbnailPath) {
		cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-n", "-i", p.cover, "-frames:v", "1", "-c:v", "libwebp", "-quality", "85", "-threads", "2", thumbnail)
		if output, err := cmd.CombinedOutput(); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("create blog thumbnail: %w: %s", err, output)
		}
		files[thumbnailPath], err = os.ReadFile(thumbnail)
		if err != nil {
			return err
		}
	}
	statePath := filesForVideo(p.episode).state
	state, err := readEpisodeState(statePath)
	if err != nil {
		return err
	}
	record := &postsRecord{InputHash: p.inputHash, Date: p.data.Date, Metadata: p.metadata, Files: map[string]postFileRecord{}}
	if p.previous != nil {
		for path, file := range p.previous.Files {
			record.Files[path] = file
		}
	}
	var firstError error
	for _, path := range p.paths() {
		if err := ctx.Err(); err != nil {
			firstError = err
			break
		}
		if !fileExists(path) {
			data, ok := files[path]
			if !ok {
				firstError = fmt.Errorf("draft disappeared during generation: %s; retry", path)
				break
			}
			if err := createLocalDraft(path, data); err != nil {
				firstError = err
				break
			}
		}
		hash, err := fileDigest(path)
		if err != nil {
			firstError = err
			break
		}
		record.Files[path] = postFileRecord{Hash: hash, Desired: hash}
	}
	record.Complete = firstError == nil
	state.Posts = record
	if err := saveEpisodeState(statePath, state); err != nil {
		return err
	}
	return firstError
}

// Install a complete draft only if the path is still absent. Linking a temporary
// sibling prevents a file created/edited during generation from being overwritten.
func createLocalDraft(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".beholder-draft-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0644)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Link(f.Name(), path); err != nil {
		if os.IsExist(err) && fileExists(path) {
			return nil
		}
		return err
	}
	return nil
}
