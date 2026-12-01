package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// Desired is the source digest; Hash/Candidate protect edits at the destination.
// Absolute destination keys keep copies to different blog directories separate.
type blogCopyRecord struct {
	Files map[string]postFileRecord `json:"files"`
}

type blogCopyPlan struct {
	episode   episode
	directory string
	files     map[string][]byte
	previous  *blogCopyRecord
}

func planBlogCopy(cfg config, e episode) (*blogCopyPlan, error) {
	directory, err := filepath.Abs(e.directory)
	if err != nil {
		return nil, err
	}
	e.directory = directory
	root, err := filepath.Abs(cfg.blog)
	if err != nil {
		return nil, err
	}
	destination, err := resolveBlogDirectory(root, e.podcast.blogPrefix+e.id)
	if err != nil {
		return nil, err
	}
	state, err := readEpisodeState(filesForVideo(e).state)
	if err != nil {
		return nil, err
	}
	p := &blogCopyPlan{episode: e, directory: destination, previous: state.BlogCopy, files: map[string][]byte{}}
	for _, name := range []string{"index.md", "thumbnail.webp"} {
		data, err := os.ReadFile(filepath.Join(directory, "blog", name))
		if err != nil {
			return nil, fmt.Errorf("read blog draft: %w", err)
		}
		p.files[filepath.Join(destination, name)] = data
	}
	return p, nil
}

func (p *blogCopyPlan) current() bool {
	if p.previous == nil {
		return false
	}
	for path, data := range p.files {
		record, ok := p.previous.Files[path]
		if !ok || record.Desired != digest(data) || record.Candidate != "" || !fileExists(path) {
			return false
		}
	}
	return true
}

func (p *blogCopyPlan) needsReview() bool {
	if p.previous != nil {
		for path := range p.files {
			if p.previous.Files[path].Candidate != "" {
				return true
			}
		}
	}
	return false
}

func copyBlog(ctx context.Context, p *blogCopyPlan, report func(videoProgress)) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if p.current() {
		return true, nil
	}
	report(videoProgress{phase: "Copying blog draft and thumbnail…"})
	statePath := filesForVideo(p.episode).state
	state, err := readEpisodeState(statePath)
	if err != nil {
		return false, err
	}
	if state.BlogCopy == nil {
		state.BlogCopy = &blogCopyRecord{}
	}
	if state.BlogCopy.Files == nil {
		state.BlogCopy.Files = map[string]postFileRecord{}
	}
	complete := true
	// Copy the thumbnail before index.md so a new post has its image in place.
	for _, name := range []string{"thumbnail.webp", "index.md"} {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		path := filepath.Join(p.directory, name)
		data := p.files[path]
		latest, err := fileDigest(filepath.Join(p.episode.directory, "blog", name))
		if err != nil {
			return false, err
		}
		if latest != digest(data) {
			return false, fmt.Errorf("blog draft changed during transfer; run the next step again")
		}
		record, err := writeDraft(path, data, state.BlogCopy.Files[path])
		if err != nil {
			return false, err
		}
		state.BlogCopy.Files[path] = record
		if err := saveEpisodeState(statePath, state); err != nil {
			return false, err
		}
		if record.Candidate != "" {
			complete = false
		}
	}
	return complete, nil
}

// Protect edited Hugo destination files. Local drafts never use this helper.
// Applying it, or deleting it to keep the edited original, resolves the review
// on the next invocation without adding another CLI command.
func writeDraft(path string, data []byte, previous postFileRecord) (postFileRecord, error) {
	wanted := digest(data)
	current, err := fileDigest(path)
	if err != nil && !os.IsNotExist(err) {
		return previous, err
	}
	candidatePath := path + ".generated"
	candidate, candidateErr := fileDigest(candidatePath)
	if candidateErr != nil && !os.IsNotExist(candidateErr) {
		return previous, candidateErr
	}
	if current == wanted {
		if previous.Candidate != "" && candidate == previous.Candidate {
			if err := os.Remove(candidatePath); err != nil {
				return previous, err
			}
		}
		return postFileRecord{Hash: wanted, Desired: wanted}, nil
	}
	if os.IsNotExist(err) || (previous.Hash != "" && current == previous.Hash) {
		if err := writeAtomic(path, data); err != nil {
			return previous, err
		}
		if previous.Candidate != "" && candidate == previous.Candidate {
			if err := os.Remove(candidatePath); err != nil {
				return previous, err
			}
		}
		return postFileRecord{Hash: wanted, Desired: wanted}, nil
	}
	if previous.Desired == wanted && (previous.Candidate == "" || os.IsNotExist(candidateErr)) {
		return postFileRecord{Hash: previous.Hash, Desired: wanted}, nil
	}
	if candidateErr == nil && candidate != previous.Candidate && candidate != wanted {
		return previous, fmt.Errorf("edited candidate needs review: %s", candidatePath)
	}
	if candidate != wanted {
		if err := writeAtomic(candidatePath, data); err != nil {
			return previous, err
		}
	}
	return postFileRecord{Hash: previous.Hash, Desired: wanted, Candidate: wanted}, nil
}
