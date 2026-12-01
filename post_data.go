package main

import (
	"fmt"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	blackfriday "github.com/russross/blackfriday/v2"
)

type postMetadata struct {
	Author, Date, Summary, Slug, URL string
	Season                           int
	Tags                             []string
}

type postData struct {
	Podcast                                             struct{ Name, Key string }
	Episode                                             string
	EpisodeValue                                        any
	Season                                              int
	Title, Description, DescriptionText                 string
	Chapters, YouTubeChapters                           []chapter
	BlogURL, BlogSlug, Date, Summary, Author, Slug, URL string
	AudioBytes                                          int64
	Tags                                                []string
}

type blogSettings struct {
	BaseURL    string `toml:"baseURL"`
	Author     string `toml:"author"`
	Permalinks struct {
		Blog string `toml:"blog"`
	} `toml:"permalinks"`
}

func readBlogSettings(root string) (blogSettings, error) {
	var settings blogSettings
	var data []byte
	var err error
	for _, name := range []string{"hugo.toml", "config.toml"} {
		data, err = os.ReadFile(filepath.Join(root, name))
		if !os.IsNotExist(err) {
			break
		}
	}
	if err != nil {
		return settings, fmt.Errorf("read Hugo configuration: %w", err)
	}
	if _, err = toml.Decode(string(data), &settings); err != nil {
		return settings, err
	}
	u, err := url.Parse(settings.BaseURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return settings, fmt.Errorf("Hugo baseURL must be an absolute HTTP(S) URL")
	}
	if settings.Permalinks.Blog != "/:slugorcontentbasename/" {
		return settings, fmt.Errorf("unsupported Hugo blog permalink %q; expected /:slugorcontentbasename/", settings.Permalinks.Blog)
	}
	return settings, nil
}

func resolveBlogDirectory(root, slug string) (string, error) {
	directory := filepath.Join(root, "content", "blog")
	exact := filepath.Join(directory, slug)
	if info, err := os.Stat(exact); err == nil {
		if !info.IsDir() {
			return "", fmt.Errorf("%s is not a directory", exact)
		}
		return exact, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	entries, err := os.ReadDir(directory)
	if os.IsNotExist(err) {
		return exact, nil
	}
	if err != nil {
		return "", err
	}
	var matches []string
	for _, entry := range entries {
		if entry.IsDir() && (strings.HasPrefix(entry.Name(), slug+"-") || strings.HasPrefix(entry.Name(), slug+"_")) {
			matches = append(matches, filepath.Join(directory, entry.Name()))
		}
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("multiple blog directories match %s: %s", slug, strings.Join(matches, ", "))
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	return exact, nil
}

func frontMatter(data []byte) (map[string]any, error) {
	text := strings.ReplaceAll(strings.TrimPrefix(string(data), "\ufeff"), "\r\n", "\n")
	if !strings.HasPrefix(text, "+++\n") {
		return nil, fmt.Errorf("blog post needs TOML front matter delimited by +++")
	}
	end := strings.Index("\n"+text[4:], "\n+++")
	if end < 0 {
		return nil, fmt.Errorf("unclosed blog front matter")
	}
	var values map[string]any
	_, err := toml.Decode(text[4:4+end], &values)
	return values, err
}

func metadataFrom(data []byte) (postMetadata, error) {
	values, err := frontMatter(data)
	if err != nil {
		return postMetadata{}, err
	}
	get := func(key string) string { s, _ := values[key].(string); return s }
	m := postMetadata{Author: get("author"), Summary: get("summary"), Slug: get("slug"), URL: get("url")}
	switch date := values["date"].(type) {
	case time.Time:
		m.Date = date.Format("2006-01-02")
	case string:
		if len(date) >= 10 {
			m.Date = date[:10]
		}
	}
	if season, ok := values["pod_season"].(int64); ok {
		m.Season = int(season)
	}
	if tags, ok := values["tags"].([]any); ok {
		m.Tags = make([]string, 0, len(tags))
		for _, tag := range tags {
			if s, ok := tag.(string); ok {
				m.Tags = append(m.Tags, s)
			}
		}
	}
	return m, nil
}

func blogPostURL(base, directory, slug, override string) (string, error) {
	u, err := url.Parse(strings.TrimRight(base, "/") + "/")
	if err != nil {
		return "", err
	}
	if override != "" {
		ref, err := url.Parse(override)
		if err != nil {
			return "", err
		}
		u = u.ResolveReference(ref)
	} else {
		if slug == "" {
			slug = filepath.Base(directory)
		}
		u = u.JoinPath(slug)
		u.Path = strings.TrimRight(u.Path, "/") + "/"
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("invalid blog post URL %s", u)
	}
	return u.String(), nil
}

func notesDescription(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "# ") {
			return strings.TrimSpace(strings.Join(lines[i+1:], "\n")), nil
		}
	}
	return "", nil
}

// Preserve readable lists and link destinations, dropping Markdown decoration.
func plainDescription(markdown string) string {
	root := blackfriday.New(blackfriday.WithExtensions(blackfriday.CommonExtensions)).Parse([]byte(markdown))
	var b strings.Builder
	root.Walk(func(n *blackfriday.Node, entering bool) blackfriday.WalkStatus {
		if entering {
			switch n.Type {
			case blackfriday.Text, blackfriday.Code:
				b.WriteString(html.UnescapeString(string(n.Literal)))
			case blackfriday.CodeBlock:
				b.Write(n.Literal)
				b.WriteString("\n\n")
			case blackfriday.Softbreak, blackfriday.Hardbreak:
				b.WriteByte('\n')
			case blackfriday.Item:
				b.WriteString("- ")
			case blackfriday.HorizontalRule:
				b.WriteString("\n---\n")
			}
		} else {
			switch n.Type {
			case blackfriday.Paragraph, blackfriday.Heading:
				b.WriteByte('\n')
				if n.Parent == nil || n.Parent.Type != blackfriday.Item {
					b.WriteByte('\n')
				}
			case blackfriday.List:
				b.WriteByte('\n')
			case blackfriday.Link, blackfriday.Image:
				if n.FirstChild == nil || string(n.FirstChild.Literal) != string(n.Destination) {
					b.WriteString(" (" + string(n.Destination) + ")")
				}
			}
		}
		return blackfriday.GoToNext
	})
	return strings.TrimSpace(b.String())
}
