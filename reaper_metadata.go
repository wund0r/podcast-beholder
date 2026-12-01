package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type preparationRecord struct {
	InputHash string    `json:"input_hash"`
	Date      string    `json:"date"`
	Cover     fileStamp `json:"cover"`
}
type audioRecord struct {
	InputHash  string     `json:"input_hash"`
	Output     fileStamp  `json:"output"`
	Version    int        `json:"version,omitempty"`
	Master     *fileStamp `json:"master,omitempty"`
	RenderHash string     `json:"render_hash,omitempty"`
}
type metadataPlan struct {
	episode                                         episode
	projectPath, cover, audioCover, date, inputHash string
	original, updated                               []byte
	values                                          map[string]*string
	current                                         bool
}

func planMetadata(e episode, state episodeState) (*metadataPlan, error) {
	if e.titleSource == "" || strings.TrimSpace(e.title) == "" {
		return nil, fmt.Errorf("add an episode title to the notes before rendering")
	}
	directory, err := filepath.Abs(e.directory)
	if err != nil {
		return nil, err
	}
	e.directory = directory
	base := e.podcast.prefix + "_" + e.id
	p := &metadataPlan{episode: e, projectPath: filepath.Join(directory, base+".RPP"), cover: filepath.Join(directory, base+".png"), audioCover: filepath.Join(directory, base+"_audio.jpg")}
	p.original, err = os.ReadFile(p.projectPath)
	if err != nil {
		return nil, err
	}
	doc, err := parseRPP(p.original)
	if err != nil {
		return nil, err
	}
	old, err := doc.metadata()
	if err != nil {
		return nil, err
	}
	p.date = time.Now().Format("2006-01-02")
	if old["ID3:TRCK"] == e.id && old["ID3:TALB"] == e.podcast.name {
		if _, err := time.Parse("2006-01-02", old["ID3:TDRC"]); err == nil {
			p.date = old["ID3:TDRC"]
		}
	}
	if state.Preparation != nil {
		p.date = state.Preparation.Date
	}
	if _, err := time.Parse("2006-01-02", p.date); err != nil {
		return nil, fmt.Errorf("invalid preparation date: %w", err)
	}
	title := e.title
	_, numericErr := strconv.ParseUint(e.id, 10, 64)
	if e.podcast.season > 0 {
		title = fmt.Sprintf("%d.%s: %s", e.podcast.season, e.id, title)
	} else if numericErr != nil {
		title = e.id + ": " + title
	}
	p.values = map[string]*string{}
	set := func(value string, keys ...string) {
		for _, key := range keys {
			v := value
			p.values[key] = &v
		}
	}
	set(e.podcast.name, "APE:Album", "APE:Artist", "ASWG:artist", "CAFINFO:album", "CAFINFO:artist", "CART:Artist", "ID3:TALB", "ID3:TPE1", "ID3:TPE2", "IFF:AUTH", "INFO:IART", "INFO:IPRD", "VORBIS:ALBUM", "VORBIS:ALBUMARTIST", "VORBIS:ARTIST", "XMP:dm/album", "XMP:dm/artist")
	set(title, "APE:Title", "ASWG:project", "CAFINFO:title", "CART:Title", "CUE:DISC_TITLE", "ID3:TIT2", "IFF:NAME", "INFO:INAM", "IXML:PROJECT", "VORBIS:TITLE", "XMP:dc/title")
	set("rus", "APE:Language", "ASWG:language", "ID3:COMM_LANG", "ID3:LYRIC_LANG", "ID3:TLAN", "VORBIS:LANGUAGE", "XMP:dc/language")
	set(p.audioCover, "FLACPIC:APIC_FILE", "ID3:APIC_FILE")
	set("3", "FLACPIC:APIC_TYPE", "ID3:APIC_TYPE")
	set(p.date, "ID3:TDRC")
	set(p.date[:4], "ID3:TYER")
	trackKeys := []string{"APE:Track", "CAFINFO:track number", "CART:CutID", "CUE:INDEX", "ID3:TRCK", "INFO:TRCK", "VORBIS:TRACKNUMBER", "XMP:dm/trackNumber"}
	if numericErr == nil {
		set(e.id, trackKeys...)
	} else {
		for _, key := range trackKeys {
			p.values[key] = nil
		}
	}
	p.updated, err = doc.withMetadata(p.values)
	if err != nil {
		return nil, err
	}
	cover, err := stamp(p.cover)
	if err != nil {
		return nil, fmt.Errorf("export the square cover %s: %w", base+".png", err)
	}
	input, err := json.Marshal(struct {
		Version int
		Values  map[string]*string
		Cover   fileStamp
	}{1, p.values, cover})
	if err != nil {
		return nil, err
	}
	p.inputHash = digest(input)
	art, err := stamp(p.audioCover)
	p.current = err == nil && state.Preparation != nil && state.Preparation.InputHash == p.inputHash && state.Preparation.Cover == art
	for key, value := range p.values {
		actual, exists := old[key]
		if (value == nil && exists) || (value != nil && (!exists || actual != *value)) {
			p.current = false
		}
	}
	flags, err := doc.renderFlags()
	if err != nil {
		return nil, err
	}
	p.current = p.current && flags&512 != 0
	return p, nil
}

func prepareMetadata(ctx context.Context, p *metadataPlan, report func(videoProgress)) error {
	if p.current {
		return nil
	}
	report(videoProgress{phase: "Preparing audio artwork and REAPER metadata…"})
	staging, err := os.MkdirTemp(p.episode.directory, ".beholder-metadata-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	cover := filepath.Join(staging, "audio.jpg")
	cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-n", "-i", p.cover, "-vf", "scale=1000:1000:force_original_aspect_ratio=decrease", "-frames:v", "1", "-q:v", "2", "-threads", "2", cover)
	if output, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("prepare audio cover: %w: %s", err, output)
	}
	statePath := filesForVideo(p.episode).state
	state, err := readEpisodeState(statePath)
	if err != nil {
		return err
	}
	latest, err := os.ReadFile(p.projectPath)
	if err != nil {
		return err
	}
	if !bytes.Equal(latest, p.original) {
		return fmt.Errorf("project changed during preparation; save REAPER and retry")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !bytes.Equal(p.original, p.updated) {
		// Keep a dedicated backup; do not interfere with REAPER's own .RPP-bak.
		if err := writeAtomic(p.projectPath+".before_beholder", p.original); err != nil {
			return err
		}
	}
	if err := os.Rename(cover, p.audioCover); err != nil {
		return err
	}
	if !bytes.Equal(p.original, p.updated) {
		if err := writeAtomic(p.projectPath, p.updated); err != nil {
			return err
		}
	}
	art, err := stamp(p.audioCover)
	if err != nil {
		return err
	}
	state.Preparation = &preparationRecord{InputHash: p.inputHash, Date: p.date, Cover: art}
	return saveEpisodeState(statePath, state)
}
