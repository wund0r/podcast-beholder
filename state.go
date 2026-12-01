package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

func readEpisodeState(path string) (episodeState, error) {
	var state episodeState
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return state, fmt.Errorf("read %s: %w", path, err)
	}
	directory, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return state, err
	}
	migratePostRecords(&state, directory)
	return state, nil
}

// Old post records included both local drafts and Hugo copies. Split them in
// memory on read; scans stay read-only and the next action persists the change.
func migratePostRecords(state *episodeState, directory string) {
	if state.Posts == nil {
		return
	}
	local := map[string]bool{}
	for _, name := range []string{"blog/index.md", "blog/thumbnail.webp", "posts/telegram.txt", "posts/youtube.txt", "posts/vk.txt"} {
		local[filepath.Join(directory, name)] = true
	}
	migrated := false
	for path, record := range state.Posts.Files {
		if local[path] {
			continue
		}
		if state.BlogCopy == nil {
			state.BlogCopy = &blogCopyRecord{}
		}
		if state.BlogCopy.Files == nil {
			state.BlogCopy.Files = map[string]postFileRecord{}
		}
		if _, exists := state.BlogCopy.Files[path]; !exists {
			state.BlogCopy.Files[path] = record
		}
		delete(state.Posts.Files, path)
		migrated = true
	}
	if migrated {
		state.Posts.Complete = true
		for path := range local {
			record, ok := state.Posts.Files[path]
			if !ok || record.Desired == "" || record.Candidate != "" || !fileExists(path) {
				state.Posts.Complete = false
			}
		}
	}
}

func saveEpisodeState(path string, state episodeState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, append(data, '\n'))
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".beholder-write-")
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
	return os.Rename(f.Name(), path)
}
