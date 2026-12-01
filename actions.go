package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	tea "github.com/charmbracelet/bubbletea"
)

type pipelineJob struct {
	episode episode
	cancel  context.CancelFunc
	updates chan videoProgress
	done    chan struct{}
	message string
	result  stepResult
	err     error
}

type progressMsg struct {
	job      *pipelineJob
	progress videoProgress
}
type stepFinishedMsg struct{ job *pipelineJob }
type fileManagerFinishedMsg struct{ err error }
type reaperOpenedMsg struct {
	project string
	err     error
}

func startPipelineJob(cfg config, e episode) *pipelineJob {
	ctx, cancel := context.WithCancel(context.Background())
	job := &pipelineJob{episode: e, cancel: cancel, updates: make(chan videoProgress, 1), done: make(chan struct{})}
	go func() {
		defer close(job.done)
		defer cancel()
		job.result, job.err = nextEpisodeStep(ctx, cfg, e, func(p videoProgress) {
			select {
			case job.updates <- p:
			default: // lf may own the terminal; rendering can still finish.
			}
		})
		job.message = job.result.message
	}()
	return job
}

func waitForPipeline(job *pipelineJob) tea.Cmd {
	return func() tea.Msg {
		select {
		case p := <-job.updates:
			return progressMsg{job, p}
		case <-job.done:
			return stepFinishedMsg{job}
		}
	}
}

func fileManagerCommand(e episode) *exec.Cmd {
	directory, err := filepath.Abs(e.directory)
	cmd := exec.Command("lf", directory)
	cmd.Dir = directory
	if err != nil {
		cmd.Err = err
	}
	return cmd
}

func openReaper(e episode) tea.Cmd {
	return func() tea.Msg {
		project, err := filepath.Abs(filepath.Join(e.directory, e.podcast.prefix+"_"+e.id+".RPP"))
		if err != nil {
			return reaperOpenedMsg{err: err}
		}
		info, err := os.Stat(project)
		if err != nil {
			return reaperOpenedMsg{err: err}
		}
		if !info.Mode().IsRegular() {
			return reaperOpenedMsg{err: fmt.Errorf("project is not a file: %s", project)}
		}
		cmd := exec.Command("reaper", project)
		cmd.Dir = filepath.Dir(project)
		if err := cmd.Start(); err != nil {
			return reaperOpenedMsg{err: err}
		}
		// The GUI owns its lifetime; keep the dashboard responsive and reap the
		// process when it exits, including when it forwards to an existing instance.
		go func() { _ = cmd.Wait() }()
		return reaperOpenedMsg{project: filepath.Base(project)}
	}
}
