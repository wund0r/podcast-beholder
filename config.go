package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

type config struct {
	root, blog string
	nextcloud  *nextcloudConfig
}

type podcast struct {
	name, folder, prefix, blogPrefix string
	spectrumColor                    string
	templatesDir, templateSet        string
	season                           int
	tags                             []string
	storage                          *storageConfig
}

var defaultPodcasts = []podcast{
	{name: "Водим", folder: "vodim", prefix: "hoav", blogPrefix: "v-hoav-", spectrumColor: "auto", templateSet: "vodim", season: 3, tags: []string{"hoav", "osr", "vodim", "vodim-s3"}, storage: defaultStorage("vodim")},
	{name: "Зайду позже", folder: "zp", prefix: "zp", blogPrefix: "zp-", spectrumColor: "auto", templateSet: "zp", tags: []string{"zp"}, storage: defaultStorage("zp")},
}

var filePrefix = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
var hexColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// Known folders work without configuration. A local podcast.json can override
// their conventions or identify a podcast in any other directory.
func podcastAt(directory string) (podcast, bool, error) {
	pod := podcast{folder: filepath.Base(directory), spectrumColor: "auto", templateSet: "zp"}
	known := false
	for _, candidate := range defaultPodcasts {
		if candidate.folder == pod.folder {
			pod, known = candidate, true
			break
		}
	}
	path := filepath.Join(directory, "podcast.json")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return pod, known, nil
	}
	if err != nil {
		return pod, false, err
	}
	// JSON may partially override the defaults; keep their shared values immutable.
	storage := pod.storage
	if storage != nil {
		copy := *storage
		storage = &copy
	}
	settings := struct {
		Name          string         `json:"name"`
		Prefix        string         `json:"prefix"`
		BlogPrefix    string         `json:"blog_prefix"`
		SpectrumColor string         `json:"spectrum_color"`
		TemplatesDir  string         `json:"templates_dir"`
		TemplateSet   string         `json:"template_set"`
		Season        int            `json:"season"`
		Tags          []string       `json:"tags"`
		Storage       *storageConfig `json:"storage"`
	}{pod.name, pod.prefix, pod.blogPrefix, pod.spectrumColor, "", pod.templateSet, pod.season, pod.tags, storage}
	if err := json.Unmarshal(data, &settings); err != nil {
		return pod, false, fmt.Errorf("read %s: %w", path, err)
	}
	if settings.Name == "" || !filePrefix.MatchString(settings.Prefix) {
		return pod, false, fmt.Errorf("%s needs a name and a prefix containing only letters, digits, underscores or hyphens", path)
	}
	if settings.BlogPrefix == "" {
		settings.BlogPrefix = settings.Prefix + "-"
	}
	if !filePrefix.MatchString(settings.BlogPrefix) {
		return pod, false, fmt.Errorf("%s: blog_prefix may contain only letters, digits, underscores or hyphens", path)
	}
	if settings.SpectrumColor != "auto" && !hexColor.MatchString(settings.SpectrumColor) {
		return pod, false, fmt.Errorf("%s: spectrum_color must be auto or a hex color such as #e8bc80", path)
	}
	pod.name, pod.prefix, pod.blogPrefix = settings.Name, settings.Prefix, settings.BlogPrefix
	pod.spectrumColor = settings.SpectrumColor
	if settings.TemplateSet != "vodim" && settings.TemplateSet != "zp" {
		return pod, false, fmt.Errorf("%s: template_set must be vodim or zp", path)
	}
	pod.templateSet, pod.templatesDir, pod.season, pod.tags = settings.TemplateSet, settings.TemplatesDir, settings.Season, settings.Tags
	if pod.templatesDir != "" && !filepath.IsAbs(pod.templatesDir) {
		pod.templatesDir = filepath.Join(directory, pod.templatesDir)
	}
	if len(pod.tags) == 0 {
		pod.tags = []string{pod.prefix}
	}
	pod.storage = settings.Storage
	if pod.storage != nil {
		if err := pod.storage.validate(); err != nil {
			return pod, false, fmt.Errorf("%s: %w", path, err)
		}
	}
	return pod, true, nil
}
