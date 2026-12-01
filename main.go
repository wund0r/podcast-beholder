package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/term"
)

func main() {
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	args := os.Args[1:]
	statusOnly := len(args) > 0 && args[0] == "status"
	if statusOnly {
		args = args[1:]
	}
	flags := flag.NewFlagSet("beholder", flag.ExitOnError)
	root := flags.String("root", filepath.Join(home, "nc", "Подвал"), "directory containing podcasts for the dashboard")
	blog := flags.String("blog", filepath.Join(home, "git", "rpgbasement"), "Hugo blog repository")
	plain := flags.Bool("plain", false, "print a snapshot instead of opening the dashboard")
	settings, err := os.UserConfigDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ncPath := flags.String("nextcloud-config", filepath.Join(settings, "beholder", "nextcloud.json"), "optional Nextcloud configuration file")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: beholder [options] [EPISODE]\n\nWithout an episode, open the dashboard (Enter: next step, Space: lf, r: REAPER, R: refresh).\nWith an episode (80 or s2), run its next available step in the current directory.\nThe 'status' alias also opens the dashboard.")
		flags.PrintDefaults()
	}
	flags.Parse(args)
	if flags.NArg() > 1 || (statusOnly && flags.NArg() != 0) {
		flags.Usage()
		os.Exit(2)
	}
	cfg := config{root: *root, blog: *blog}
	cfg.nextcloud, err = loadNextcloudConfig(*ncPath)
	if err == nil && cfg.nextcloud == nil {
		flags.Visit(func(f *flag.Flag) {
			if f.Name == "nextcloud-config" {
				err = fmt.Errorf("Nextcloud configuration does not exist: %s", *ncPath)
			}
		})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if flags.NArg() == 1 {
		id := flags.Arg(0)
		if !episodeID.MatchString(id) {
			fmt.Fprintln(os.Stderr, "Episode must be a number or a bonus episode such as s2.")
			os.Exit(2)
		}
		directory, err := os.Getwd()
		if err == nil {
			err = advanceEpisode(cfg, directory, id, os.Stdout)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *plain || !term.IsTerminal(os.Stdout.Fd()) || !term.IsTerminal(os.Stdin.Fd()) {
		printSnapshot(scan(cfg))
		return
	}
	model, err := tea.NewProgram(newDashboard(cfg), tea.WithAltScreen()).Run()
	// Also clean up a worker if the terminal or Bubble Tea exits unexpectedly.
	if m, ok := model.(dashboard); ok && m.job != nil {
		m.job.cancel()
		<-m.job.done
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
