package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

type storageConfig struct {
	Host    string `json:"host"`
	Root    string `json:"root"`
	Podcast string `json:"podcast"`
}

func defaultStorage(podcast string) *storageConfig {
	return &storageConfig{Host: "wundor@cloudsdale.eq.testchamber.one", Root: "/srv/rpgbasement/data/podcast", Podcast: podcast}
}

var storageHost = regexp.MustCompile(`^([a-zA-Z0-9_][a-zA-Z0-9_.-]*@)?[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func (s storageConfig) validate() error {
	if !storageHost.MatchString(s.Host) {
		return fmt.Errorf("storage.host must be an SSH host or user@host; configure ports and keys in ~/.ssh/config")
	}
	if !path.IsAbs(s.Root) || strings.ContainsAny(s.Root, "\x00\r\n") {
		return fmt.Errorf("storage.root must be an absolute server directory")
	}
	if !filePrefix.MatchString(s.Podcast) || s.Podcast == "." || s.Podcast == ".." {
		return fmt.Errorf("storage.podcast must be a directory name containing letters, digits, underscores or hyphens")
	}
	return nil
}

type uploadDestination struct {
	Host      string `json:"host"`
	Directory string `json:"directory"`
	Audio     string `json:"audio"`
	Cover     string `json:"cover"`
}
type uploadInputs struct {
	Audio fileStamp `json:"audio"`
	Cover fileStamp `json:"cover"`
}
type uploadRecord struct {
	Destination uploadDestination `json:"destination"`
	Inputs      uploadInputs      `json:"inputs"`
}
type uploadPlan struct {
	episode      episode
	destination  uploadDestination
	inputs       uploadInputs
	audio, cover string
}

func planUpload(e episode) (*uploadPlan, error) {
	s := e.podcast.storage
	if s == nil {
		return nil, nil
	}
	if err := s.validate(); err != nil {
		return nil, err
	}
	if !episodeID.MatchString(e.id) {
		return nil, fmt.Errorf("invalid episode ID for upload")
	}
	id := e.id
	if e.podcast.season > 0 {
		id = fmt.Sprintf("%d-%s", e.podcast.season, id)
	}
	directory := path.Join(s.Root, s.Podcast, id)
	name := s.Podcast + "_" + id
	destination := uploadDestination{s.Host, directory, path.Join(directory, name+".mp3"), path.Join(directory, name+"_logo.png")}
	local, err := filepath.Abs(e.directory)
	if err != nil {
		return nil, err
	}
	e.directory = local
	p := &uploadPlan{episode: e, destination: destination, audio: filesForVideo(e).mp3, cover: filepath.Join(local, e.podcast.prefix+"_"+e.id+".png")}
	p.inputs.Audio, err = stamp(p.audio)
	if err != nil {
		return nil, err
	}
	p.inputs.Cover, err = stamp(p.cover)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (p *uploadPlan) current(record *uploadRecord) bool {
	return p == nil || (record != nil && record.Destination == p.destination && record.Inputs == p.inputs)
}

var sshOptions = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=2"}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }

func uploadCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

func storageSSH(ctx context.Context, host, command string) *exec.Cmd {
	args := append([]string{}, sshOptions...)
	return uploadCommand(ctx, "ssh", append(args, "--", host, command)...)
}

func runUploadCommand(ctx context.Context, cmd *exec.Cmd, phase string, report func(videoProgress)) error {
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	report(videoProgress{phase: phase})
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	started := time.Now()
	for {
		select {
		case err := <-done:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return fmt.Errorf("%s: %w: %s", phase, err, strings.TrimSpace(output.String()))
			}
			return nil
		case <-ticker.C:
			report(videoProgress{phase: fmt.Sprintf("%s · %s elapsed", phase, time.Since(started).Round(time.Second))})
		}
	}
}

func uploadMedia(ctx context.Context, p *uploadPlan, report func(videoProgress)) error {
	if p == nil {
		return nil
	}
	statePath := filesForVideo(p.episode).state
	state, err := readEpisodeState(statePath)
	if err != nil {
		return err
	}
	if p.current(state.Upload) {
		return nil
	}
	for _, tool := range []string{"ssh", "scp"} {
		if _, err := exec.LookPath(tool); err != nil {
			return err
		}
	}
	if err := runUploadCommand(ctx, storageSSH(ctx, p.destination.Host, "umask 022 && mkdir -p -- "+shellQuote(p.destination.Directory)), "Preparing storage directory…", report); err != nil {
		return err
	}
	record := uploadRecord{Destination: p.destination}
	if state.Upload != nil && state.Upload.Destination == p.destination {
		record = *state.Upload
	}
	for _, file := range []struct {
		local, remote, label string
		wanted               fileStamp
		stored               *fileStamp
	}{
		{p.cover, p.destination.Cover, "cover", p.inputs.Cover, &record.Inputs.Cover},
		{p.audio, p.destination.Audio, "MP3", p.inputs.Audio, &record.Inputs.Audio},
	} {
		if *file.stored == file.wanted {
			continue
		}
		if err := uploadFile(ctx, p.destination.Host, file.local, file.remote, file.label, file.wanted, report); err != nil {
			return err
		}
		*file.stored = file.wanted
		// Commit each successful file, preserving video/posts/render state. A retry
		// after an interrupted MP3 transfer can reuse the already uploaded cover.
		state, err = readEpisodeState(statePath)
		if err != nil {
			return err
		}
		state.Upload = &record
		if err := saveEpisodeState(statePath, state); err != nil {
			return err
		}
	}
	latest, err := planUpload(p.episode)
	if err != nil {
		return err
	}
	if !latest.current(&record) {
		return fmt.Errorf("audio or cover changed during upload; run the next step again")
	}
	return nil
}

func uploadFile(ctx context.Context, host, local, remote, label string, expected fileStamp, report func(videoProgress)) error {
	before, err := stamp(local)
	if err != nil {
		return err
	}
	if before != expected {
		return fmt.Errorf("%s changed before upload; retry", label)
	}
	var token [12]byte
	if _, err := rand.Read(token[:]); err != nil {
		return err
	}
	temporary := path.Join(path.Dir(remote), fmt.Sprintf(".%s.beholder-upload-%x", path.Base(remote), token))
	promoted := false
	defer func() {
		if !promoted {
			// Only remove this attempt's temporary file, never the published media.
			cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = storageSSH(cleanup, host, "rm -f -- "+shellQuote(temporary)).Run()
		}
	}()
	args := append([]string{"-B", "-q"}, sshOptions...)
	args = append(args, "--", local, host+":"+temporary)
	if err := runUploadCommand(ctx, uploadCommand(ctx, "scp", args...), "Uploading "+label+"…", report); err != nil {
		return err
	}
	after, err := stamp(local)
	if err != nil {
		return err
	}
	if after != expected {
		return fmt.Errorf("%s changed during upload; retry", label)
	}
	command := "chmod 644 -- " + shellQuote(temporary) + " && mv -f -- " + shellQuote(temporary) + " " + shellQuote(remote)
	if err := runUploadCommand(ctx, storageSSH(ctx, host, command), "Finishing "+label+" upload…", report); err != nil {
		return err
	}
	promoted = true
	return nil
}
