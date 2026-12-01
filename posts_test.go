package main

import (
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0644); err != nil {
		t.Fatal(err)
	}
}
func contents(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func postFixture(t *testing.T, podName, id string) (config, episode) {
	t.Helper()
	root := t.TempDir()
	cfg := config{root: root, blog: filepath.Join(root, "blog")}
	put(t, filepath.Join(cfg.blog, "config.toml"), "baseURL = 'https://rpgbasement.xyz'\nauthor = 'wund0r'\n[permalinks]\nblog = '/:slugorcontentbasename/'\n")
	pod, known, err := podcastAt(filepath.Join(root, podName))
	if err != nil || !known {
		t.Fatalf("podcast: %v", err)
	}
	base := pod.prefix + "_" + id
	directory := filepath.Join(root, podName, base)
	put(t, filepath.Join(directory, base+"-notes.md"), "# "+id+": О \"море\" и героях\nDescription without a blank separator.\n\n- **Important**: [site](https://example.test)\n")
	put(t, filepath.Join(directory, "output", base+"_final.mp3"), "fixture audio bytes")
	put(t, filepath.Join(directory, "output", base+"_final.flac"), "fixture FLAC master bytes")
	put(t, filepath.Join(directory, base+".RPP"), "<REAPER_PROJECT\r\n MARKER 10 100 =START 0\r\n MARKER 2 180 `CHAP=Later` 0\r\n MARKER 1 120 \"CHAP=First chapter\" 0\r\n MARKER 3 250 'CHAP=End' 0\r\n MARKER 11 250 =END 0\r\n <TRACK\r\n  MARKER 4 130 \"CHAP=Ignore take marker\" 0\r\n >\r\n>\r\n")
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	draw.Draw(img, img.Bounds(), &image.Uniform{color.RGBA{160, 120, 40, 255}}, image.Point{}, draw.Src)
	f, err := os.Create(filepath.Join(directory, base+".png"))
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	e, err := inspectEpisode(cfg, pod, id, directory)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, e
}

func TestPostTemplatesAndRouting(t *testing.T) {
	for _, pod := range []string{"vodim", "zp"} {
		t.Run(pod, func(t *testing.T) {
			id := "122"
			if pod == "vodim" {
				id = "s2"
			}
			cfg, e := postFixture(t, pod, id)
			dest := filepath.Join(cfg.blog, "content", "blog", e.podcast.blogPrefix+id+"-extra")
			put(t, filepath.Join(dest, "index.md"), "+++\ndate = 2020-01-02\nsummary = 'Existing summary'\nslug = 'custom-slug'\nurl = '/chosen-url/'\ntags = ['custom']\n+++\nHandwritten blog body.\n")
			plan, err := preparePosts(cfg, e)
			if err != nil {
				t.Fatal(err)
			}
			if plan.data.BlogURL != "https://rpgbasement.xyz/chosen-url/" || plan.blogDirectory != dest {
				t.Fatalf("wrong destination: %+v", plan.data)
			}
			if plan.data.Date != "2020-01-02" || plan.data.Summary != "Existing summary" {
				t.Fatalf("editorial metadata lost: %+v", plan.data)
			}
			if len(plan.data.Chapters) != 2 || plan.data.Chapters[0].Timestamp != "00:00:20" || plan.data.Chapters[1].Timestamp != "00:01:20" {
				t.Fatalf("wrong chapters: %+v", plan.data.Chapters)
			}
			if len(plan.data.YouTubeChapters) != 3 || plan.data.YouTubeChapters[0].Seconds != 0 {
				t.Fatal("YouTube start chapter missing")
			}
			if !strings.Contains(plan.data.DescriptionText, "Important: site (https://example.test)") || strings.Contains(plan.data.DescriptionText, "**") {
				t.Fatalf("plain description: %s", plan.data.DescriptionText)
			}
			blog := plan.files[filepath.Join(e.directory, "blog", "index.md")]
			if _, ok := plan.files[filepath.Join(dest, "index.md")]; ok {
				t.Fatal("local generation includes a Hugo destination")
			}
			meta, err := frontMatter(blog)
			if err != nil {
				t.Fatal(err)
			}
			if meta["title"] != `О "море" и героях` || !strings.Contains(string(blog), "{{% pod_"+pod+"_footer %}}") {
				t.Fatalf("blog quoting/shortcode: %s", blog)
			}
			if pod == "vodim" && (meta["pod_episode"] != "s2" || meta["pod_season"] != int64(3)) {
				t.Fatalf("bonus/season lost: %+v", meta)
			}
			for _, platform := range []string{"telegram", "youtube", "vk"} {
				text := string(plan.files[filepath.Join(e.directory, "posts", platform+".txt")])
				if !strings.Contains(text, plan.data.BlogURL) || strings.Contains(text, "[[") {
					t.Fatalf("%s: %s", platform, text)
				}
			}
			if contents(t, filepath.Join(dest, "index.md")) != "+++\ndate = 2020-01-02\nsummary = 'Existing summary'\nslug = 'custom-slug'\nurl = '/chosen-url/'\ntags = ['custom']\n+++\nHandwritten blog body.\n" {
				t.Fatal("preflight wrote to blog")
			}
		})
	}
}

func TestNormalizePostDashes(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"слово - слово", "слово – слово"},
		{"a - - b", "a – – b"},
		{" - ", " – "},
		{"a  -  b", "a  –  b"},
		{"word-word -word word-", "word-word -word word-"},
		{"- item\n---\nword – word", "- item\n---\nword – word"},
		{"a\t- b\na -\tb\na\n- b\na -\nb", "a\t- b\na -\tb\na\n- b\na -\nb"},
		{"a\u00a0- b; a -\u00a0b", "a\u00a0- b; a -\u00a0b"},
	} {
		if got := string(normalizePostDashes([]byte(tc.input))); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestPostDashFormatting(t *testing.T) {
	for _, pod := range []string{"vodim", "zp"} {
		t.Run(pod, func(t *testing.T) {
			cfg, e := postFixture(t, pod, "122")
			e.title = "Title - subtitle"
			put(t, e.notes, "# Title - subtitle\n\nDescription - aside.\n\n- word-word\n")
			rpp := filepath.Join(e.directory, e.podcast.prefix+"_122.RPP")
			put(t, rpp, strings.Replace(contents(t, rpp), "First chapter", "Chapter - aside", 1))
			e.podcast.templatesDir = t.TempDir()
			for _, name := range templateNames {
				source, err := postTemplates.ReadFile("templates/" + pod + "/" + name)
				if err != nil {
					t.Fatal(err)
				}
				put(t, filepath.Join(e.podcast.templatesDir, name), string(source)+"\nFooter - outro.\n")
			}
			plan, err := preparePosts(cfg, e)
			if err != nil {
				t.Fatal(err)
			}
			for path, content := range plan.files {
				text := string(content)
				if strings.Contains(text, " - ") || !strings.Contains(text, "Description – aside.") || !strings.Contains(text, "Footer – outro.") || !strings.Contains(text, "- word-word") {
					t.Errorf("unexpected dash formatting in %s: %s", path, text)
				}
			}
			blog := plan.files[filepath.Join(e.directory, "blog", "index.md")]
			meta, err := frontMatter(blog)
			if err != nil || meta["title"] != "Title – subtitle" || !strings.Contains(string(blog), "Chapter – aside") {
				t.Fatalf("blog title/chapter formatting: %s, %v", blog, err)
			}
			if plan.data.Title != "Title - subtitle" {
				t.Fatal("formatting changed the source title")
			}
		})
	}
}

func TestLocalDraftsAreAuthoritative(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	cfg, e := postFixture(t, "zp", "122")
	plan, err := preparePosts(cfg, e)
	if err != nil {
		t.Fatal(err)
	}
	if err := generatePosts(context.Background(), plan, func(videoProgress) {}); err != nil {
		t.Fatal(err)
	}
	telegram := filepath.Join(e.directory, "posts", "telegram.txt")
	blog := filepath.Join(e.directory, "blog", "index.md")
	put(t, telegram, "My edited announcement.\n")
	put(t, blog, contents(t, blog)+"\nMy edited blog text.\n")
	before := map[string]string{}
	stamps := map[string]fileStamp{}
	for _, path := range plan.paths() {
		before[path] = contents(t, path)
		stamps[path], err = stamp(path)
		if err != nil {
			t.Fatal(err)
		}
	}
	// None of these inputs may cause another generation or block existing drafts.
	put(t, e.notes, "# A different title\n\nA different description.\n")
	e.podcast.templatesDir = t.TempDir()
	put(t, filepath.Join(e.podcast.templatesDir, "vk.txt.tmpl"), "[[ .MissingVariable ]]")
	put(t, filepath.Join(cfg.blog, "config.toml"), "invalid Hugo configuration")
	plan, err = preparePosts(cfg, e)
	if err != nil || !plan.current() {
		t.Fatalf("existing drafts depended on generation inputs: %v", err)
	}
	if err := generatePosts(context.Background(), plan, func(videoProgress) { t.Error("existing drafts performed work") }); err != nil {
		t.Fatal(err)
	}
	for path, content := range before {
		after, _ := stamp(path)
		if contents(t, path) != content || after != stamps[path] || fileExists(path+".generated") {
			t.Fatalf("existing draft was rewritten or received a candidate: %s", path)
		}
	}
	if err := os.Remove(e.notes); err != nil {
		t.Fatal(err)
	}
	if fresh, err := inspectEpisode(cfg, e.podcast, e.id, e.directory); err != nil || !fresh.postsReady || fresh.postsProblem != "" {
		t.Fatalf("missing notes invalidated existing drafts: %+v, %v", fresh, err)
	}
}

func TestGenerationFillsOnlyMissingDrafts(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	cfg, e := postFixture(t, "zp", "122")
	plan, err := preparePosts(cfg, e)
	if err != nil {
		t.Fatal(err)
	}
	if err := generatePosts(context.Background(), plan, func(videoProgress) {}); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(e.directory, "blog", "index.md")
	edited := strings.Replace(contents(t, local), "\n+++\n", "\nslug = \"reviewed-slug\"\n+++\n", 1)
	put(t, local, edited)
	telegram := filepath.Join(e.directory, "posts", "telegram.txt")
	put(t, telegram, "My final announcement.\n")
	vk := filepath.Join(e.directory, "posts", "vk.txt")
	youtube := filepath.Join(e.directory, "posts", "youtube.txt")
	for _, path := range []string{vk, youtube} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	before := map[string]fileStamp{}
	for _, path := range []string{local, telegram, filepath.Join(e.directory, "blog", "thumbnail.webp")} {
		before[path], _ = stamp(path)
	}
	plan, err = preparePosts(cfg, e)
	if err != nil || plan.current() {
		t.Fatalf("missing drafts were not detected: %v", err)
	}
	// The user creates another draft after planning. It must also be preserved.
	if err := generatePosts(context.Background(), plan, func(videoProgress) { put(t, vk, "Written during generation.\n") }); err != nil {
		t.Fatal(err)
	}
	if !localPostsExist(e) || contents(t, local) != edited || contents(t, telegram) != "My final announcement.\n" || contents(t, vk) != "Written during generation.\n" {
		t.Fatal("filling missing drafts overwrote existing files")
	}
	if !strings.Contains(contents(t, youtube), "https://rpgbasement.xyz/reviewed-slug/") {
		t.Fatal("new draft did not use the existing blog's URL")
	}
	for path, old := range before {
		after, _ := stamp(path)
		if old != after {
			t.Fatalf("existing file was rewritten: %s", path)
		}
	}
	for _, path := range plan.paths() {
		if fileExists(path + ".generated") {
			t.Fatalf("generation created a local candidate: %s", path)
		}
	}
	if _, err := os.Stat(plan.blogDirectory); !os.IsNotExist(err) {
		t.Fatalf("local generation wrote to Hugo: %v", err)
	}
}
