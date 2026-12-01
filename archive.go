package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type archiveFile struct {
	Size      int64 `json:"size"`
	Modified  int64 `json:"modified_ns"`
	Directory bool  `json:"directory,omitempty"`
}

// This is a recovery journal, not an archive catalog. It and the cached archive
// disappear after remote verification, source cleanup, and desktop sync finish.
type archiveTransaction struct {
	Version     int                    `json:"version"`
	Directory   string                 `json:"directory"`
	Title       string                 `json:"title"`
	ID          string                 `json:"id"`
	Server      string                 `json:"server"`
	User        string                 `json:"user"`
	Source      string                 `json:"source"`
	Destination string                 `json:"destination"`
	SourceID    string                 `json:"source_id"`
	ETag        string                 `json:"etag"`
	Files       map[string]archiveFile `json:"files"`
	Token       string                 `json:"token"`
	Hash        string                 `json:"sha256,omitempty"`
	Phase       string                 `json:"phase"`
	TrashBefore map[string]bool        `json:"trash_before,omitempty"`
	TrashHref   string                 `json:"trash_href,omitempty"`
}

func archiveWorkDirectory(c *nextcloudConfig, directory string) string {
	abs, _ := filepath.Abs(directory)
	id := sha256.Sum256([]byte(abs))
	return filepath.Join(c.WorkDir, fmt.Sprintf("%x", id[:16]))
}

func readArchiveTransaction(c *nextcloudConfig, e episode) (*archiveTransaction, error) {
	data, err := os.ReadFile(filepath.Join(archiveWorkDirectory(c, e.directory), "job.json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var job archiveTransaction
	if err := json.Unmarshal(data, &job); err != nil {
		return nil, err
	}
	source, err := c.remotePath(e.directory)
	if err != nil {
		return nil, err
	}
	abs, _ := filepath.Abs(e.directory)
	if job.Version != 1 || job.Directory != abs || job.ID != e.id || job.Server != c.URL || job.User != c.User || job.Source != source || job.Destination != c.archivePath(e) || !filePrefix.MatchString(job.Token) {
		return nil, fmt.Errorf("archive recovery record does not match current episode/Nextcloud settings")
	}
	return &job, nil
}

func saveArchiveTransaction(c *nextcloudConfig, job *archiveTransaction) error {
	data, err := json.MarshalIndent(job, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(archiveWorkDirectory(c, job.Directory), "job.json"), append(data, '\n'))
}

func archiveSnapshot(directory string) (map[string]archiveFile, error) {
	resolved, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	if resolved != abs {
		return nil, fmt.Errorf("archive source must not be a symlink")
	}
	files := map[string]archiveFile{}
	err = filepath.WalkDir(directory, func(filename string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(directory, filename)
		if err != nil {
			return err
		}
		if strings.ContainsAny(rel, "\r\n") {
			return fmt.Errorf("archive filenames cannot contain line breaks")
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			files[filepath.ToSlash(rel)] = archiveFile{Directory: true}
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("archive source contains a symlink or special file: %s", rel)
		}
		files[filepath.ToSlash(rel)] = archiveFile{Size: info.Size(), Modified: info.ModTime().UnixNano()}
		return nil
	})
	return files, err
}

func checkArchiveSource(job *archiveTransaction) error {
	files, err := archiveSnapshot(job.Directory)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(files, job.Files) {
		return fmt.Errorf("episode files changed during archiving; original folder has not been deleted")
	}
	return nil
}

// Delta distance equals the byte width of one PCM frame. Unsupported WAV/RF64
// formats simply use ordinary LZMA2; no audio is decoded or re-encoded.
func wavDelta(filename string) int {
	f, err := os.Open(filename)
	if err != nil {
		return 0
	}
	defer f.Close()
	var header [12]byte
	if _, err := io.ReadFull(f, header[:]); err != nil || string(header[:4]) != "RIFF" || string(header[8:]) != "WAVE" {
		return 0
	}
	for i := 0; i < 128; i++ {
		var chunk [8]byte
		if _, err := io.ReadFull(f, chunk[:]); err != nil {
			return 0
		}
		size := binary.LittleEndian.Uint32(chunk[4:])
		if string(chunk[:4]) == "fmt " && size >= 16 {
			var format [16]byte
			if _, err := io.ReadFull(f, format[:]); err != nil {
				return 0
			}
			codec := binary.LittleEndian.Uint16(format[:2])
			if codec != 1 {
				return 0
			}
			distance := int(binary.LittleEndian.Uint16(format[12:14]))
			if distance > 0 && distance <= 256 {
				return distance
			}
			return 0
		}
		if _, err := f.Seek(int64(size)+int64(size%2), io.SeekCurrent); err != nil {
			return 0
		}
	}
	return 0
}

func buildEpisodeArchive(ctx context.Context, c *nextcloudConfig, job *archiveTransaction, report func(videoProgress)) error {
	work := archiveWorkDirectory(c, job.Directory)
	archive := filepath.Join(work, "episode.7z")
	if job.Hash != "" {
		got, err := hashLocalFileProgress(ctx, archive, "Checking cached archive", report)
		if err != nil {
			return err
		}
		if got != job.Hash {
			return fmt.Errorf("cached episode archive checksum changed")
		}
		return checkArchiveSource(job)
	}
	if err := checkArchiveSource(job); err != nil {
		return err
	}
	if err := os.Remove(archive); err != nil && !os.IsNotExist(err) {
		return err
	}
	groups := map[int][]string{}
	base := filepath.Base(job.Directory)
	for name, entry := range job.Files {
		if entry.Directory {
			children, err := os.ReadDir(filepath.Join(job.Directory, filepath.FromSlash(name)))
			if err != nil {
				return err
			}
			if len(children) == 0 {
				groups[0] = append(groups[0], filepath.Join(base, filepath.FromSlash(name)))
			}
			continue
		}
		delta := 0
		if strings.EqualFold(filepath.Ext(name), ".wav") {
			delta = wavDelta(filepath.Join(job.Directory, filepath.FromSlash(name)))
		}
		groups[delta] = append(groups[delta], filepath.Join(base, filepath.FromSlash(name)))
	}
	keys := make([]int, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Ints(keys)
	threads := max(1, runtime.NumCPU()-1)
	for i, key := range keys {
		names := groups[key]
		sort.Strings(names)
		list := filepath.Join(work, fmt.Sprintf("files-%d.txt", key))
		if err := os.WriteFile(list, []byte(strings.Join(names, "\n")+"\n"), 0600); err != nil {
			return err
		}
		args := []string{"a", "-t7z", "-mx=9", "-mmt=" + strconv.Itoa(threads), "-ms=on", "-bd", "-y", "-r-", "-spd", "-scsUTF-8"}
		if key == 0 {
			args = append(args, "-m0=LZMA2")
		} else {
			args = append(args, fmt.Sprintf("-m0=Delta:%d", key), "-m1=LZMA2")
		}
		args = append(args, archive, "@"+list)
		cmd := uploadCommand(ctx, "7z", args...)
		cmd.Dir = filepath.Dir(job.Directory)
		if err := runUploadCommand(ctx, cmd, fmt.Sprintf("Compressing episode · %d threads · group %d/%d", threads, i+1, len(keys)), report); err != nil {
			return err
		}
	}
	if err := runUploadCommand(ctx, uploadCommand(ctx, "7z", "t", "-bd", archive), "Testing episode archive…", report); err != nil {
		return err
	}
	if err := checkArchiveSource(job); err != nil {
		return err
	}
	hash, err := hashLocalFileProgress(ctx, archive, "Hashing episode archive", report)
	if err != nil {
		return err
	}
	job.Hash = hash
	return saveArchiveTransaction(c, job)
}

func (c *nextcloudClient) mkdirAll(ctx context.Context, remote string) error {
	current := ""
	for _, part := range strings.Split(strings.Trim(remote, "/"), "/") {
		current += "/" + part
		err := c.empty(ctx, "MKCOL", c.files(current), nil)
		if nextcloudStatus(err, 405) {
			p, statErr := c.stat(ctx, current)
			if statErr != nil {
				return statErr
			}
			if p.Type.Collection == nil {
				return fmt.Errorf("archive destination parent is not a directory")
			}
		} else if err != nil {
			return err
		}
	}
	return nil
}

const archiveChunkSize int64 = 64 << 20

func (c *nextcloudClient) uploadArchive(ctx context.Context, job *archiveTransaction, report func(videoProgress)) error {
	if _, err := c.stat(ctx, job.Destination); err == nil {
		// Recover a final MOVE whose response was lost, without overwriting anyone's file.
		got, err := c.remoteHash(ctx, job.Destination, "Verifying uploaded archive", report)
		if err != nil {
			return err
		}
		if got != job.Hash {
			return fmt.Errorf("archive destination already exists with different content")
		}
		return nil
	} else if !nextcloudStatus(err, 404) {
		return err
	}
	if err := c.mkdirAll(ctx, path.Dir(job.Destination)); err != nil {
		return err
	}
	f, err := os.Open(filepath.Join(archiveWorkDirectory(&c.config, job.Directory), "episode.7z"))
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	count := (info.Size() + archiveChunkSize - 1) / archiveChunkSize
	if count > 10000 {
		return fmt.Errorf("episode archive exceeds Nextcloud chunk limit")
	}
	upload := c.endpoint("/remote.php/dav/uploads/" + c.config.User + "/" + job.Token)
	headers := map[string]string{"Destination": c.files(job.Destination), "OC-Total-Length": strconv.FormatInt(info.Size(), 10)}
	if err := c.empty(ctx, "MKCOL", upload, headers); err != nil && !nextcloudStatus(err, 405) {
		return err
	}
	entries, err := c.propfind(ctx, upload, "1")
	if err != nil {
		return err
	}
	existing := map[string]int64{}
	for _, entry := range entries {
		u, err := url.Parse(entry.Href)
		if err != nil {
			return err
		}
		existing[path.Base(strings.TrimSuffix(u.Path, "/"))] = entry.properties().Size
	}
	for i := int64(0); i < count; i++ {
		name := fmt.Sprintf("%05d", i+1)
		size := min(archiveChunkSize, info.Size()-i*archiveChunkSize)
		if existing[name] == size {
			continue
		}
		headers["Content-Length"] = strconv.FormatInt(size, 10)
		reader := &progressReader{reader: io.NewSectionReader(f, i*archiveChunkSize, size), total: info.Size(), read: i * archiveChunkSize, phase: "Uploading archive", report: report}
		r, err := c.request(ctx, "PUT", upload+"/"+name, reader, headers)
		if err != nil {
			return err
		}
		r.Body.Close()
	}
	delete(headers, "Content-Length")
	headers["Overwrite"] = "F"
	report(videoProgress{phase: "Assembling archive on Nextcloud…"})
	if err := c.empty(ctx, "MOVE", upload+"/.file", headers); err != nil {
		return err
	}
	got, err := c.remoteHash(ctx, job.Destination, "Verifying uploaded archive", report)
	if err != nil {
		return err
	}
	if got != job.Hash {
		return fmt.Errorf("uploaded archive checksum mismatch; original episode preserved")
	}
	return nil
}

func (c *nextcloudClient) checkArchiveDirectory(ctx context.Context, job *archiveTransaction) error {
	root, err := c.stat(ctx, job.Source)
	if err != nil {
		return err
	}
	if root.ID != job.SourceID || root.ETag != job.ETag || root.Type.Collection == nil {
		return fmt.Errorf("Nextcloud episode changed during archiving; original folder preserved")
	}
	return nil
}

// Ensure no server-only or newer server files would be lost. Local-only files
// (for example ignored REAPER caches) are included in the archive as well.
func (c *nextcloudClient) checkRemoteSource(ctx context.Context, job *archiveTransaction) error {
	if err := c.checkArchiveDirectory(ctx, job); err != nil {
		return err
	}
	var walk func(string) error
	walk = func(remote string) error {
		entries, err := c.propfind(ctx, c.files(remote), "1")
		if err != nil {
			return err
		}
		parent, _ := url.Parse(c.files(remote))
		for _, entry := range entries {
			u, err := url.Parse(entry.Href)
			if err != nil {
				return err
			}
			p := strings.TrimSuffix(u.Path, "/")
			parentPath := strings.TrimSuffix(parent.Path, "/")
			if p == parentPath {
				continue
			}
			if path.Dir(p) != parentPath {
				return fmt.Errorf("unexpected Nextcloud directory member")
			}
			child := path.Join(remote, path.Base(p))
			rel := strings.TrimPrefix(child, job.Source+"/")
			local, ok := job.Files[rel]
			if !ok {
				return fmt.Errorf("Nextcloud has a file missing locally: %s; sync before archiving", rel)
			}
			props := entry.properties()
			directory := props.Type.Collection != nil
			if directory != local.Directory {
				return fmt.Errorf("Nextcloud file type differs: %s", rel)
			}
			if directory {
				if err := walk(child); err != nil {
					return err
				}
			} else {
				modified, err := http.ParseTime(props.Modified)
				if err != nil || props.Size != local.Size || modified.Unix() != time.Unix(0, local.Modified).Unix() {
					return fmt.Errorf("Nextcloud file differs from local copy: %s; sync before archiving", rel)
				}
			}
		}
		return nil
	}
	return walk(job.Source)
}

func (c *nextcloudClient) trashEntries(ctx context.Context) ([]davEntry, error) {
	entries, err := c.propfind(ctx, c.endpoint("/remote.php/dav/trashbin/"+c.config.User+"/trash"), "1")
	if nextcloudStatus(err, 404) {
		return nil, nil
	}
	return entries, err
}

func (c *nextcloudClient) trashAddress(href string) (string, error) {
	u, err := url.Parse(href)
	if err != nil {
		return "", err
	}
	root, _ := url.Parse(c.endpoint("/remote.php/dav/trashbin/" + c.config.User + "/trash"))
	if (u.IsAbs() && (u.Scheme != root.Scheme || u.Host != root.Host)) || u.RawQuery != "" || u.Fragment != "" || path.Dir(strings.TrimRight(u.Path, "/")) != root.Path {
		return "", fmt.Errorf("refusing to delete an unexpected trash entry")
	}
	root.Path = u.Path
	root.RawPath = ""
	return root.String(), nil
}

func (c *nextcloudClient) purgeEpisodeTrash(ctx context.Context, job *archiveTransaction) error {
	if job.TrashHref == "" {
		entries, err := c.trashEntries(ctx)
		if err != nil {
			return err
		}
		var matches []string
		for _, entry := range entries {
			if job.TrashBefore[entry.Href] {
				continue
			}
			p := entry.properties()
			if p.Name != path.Base(job.Source) {
				continue
			}
			original := path.Clean("/" + p.Original)
			if original == job.Source || path.Join(original, p.Name) == job.Source {
				matches = append(matches, entry.Href)
			}
		}
		if len(matches) > 1 {
			return fmt.Errorf("multiple matching episode trash entries; refusing to purge an ambiguous entry")
		}
		if len(matches) == 0 {
			return nil
		} // Trash disabled, already expired, or removed manually.
		job.TrashHref = matches[0]
		if err := saveArchiveTransaction(&c.config, job); err != nil {
			return err
		}
	}
	address, err := c.trashAddress(job.TrashHref)
	if err != nil {
		return err
	}
	err = c.empty(ctx, "DELETE", address, nil)
	if nextcloudStatus(err, 404) {
		return nil
	}
	return err
}

func archiveEpisode(ctx context.Context, cfg config, e episode, report func(videoProgress)) (string, error) {
	c, err := newNextcloudClient(cfg.nextcloud)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(c.config.WorkDir, 0700); err != nil {
		return "", err
	}
	lock, err := os.OpenFile(filepath.Join(c.config.WorkDir, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return "", fmt.Errorf("another Beholder archive action is running")
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	verified := false
	job, err := readArchiveTransaction(cfg.nextcloud, e)
	if err != nil {
		return "", err
	}
	if job == nil {
		if _, err := exec.LookPath("7z"); err != nil {
			return "", fmt.Errorf("archiving needs 7z on PATH: %w", err)
		}
		abs, err := filepath.Abs(e.directory)
		if err != nil {
			return "", err
		}
		e.directory = abs
		source, err := c.config.remotePath(e.directory)
		if err != nil {
			return "", err
		}
		destination := c.config.archivePath(e)
		if source == c.config.RemoteRoot || strings.HasPrefix(destination, source+"/") || strings.HasPrefix(source, c.config.ArchiveRoot+"/") {
			return "", fmt.Errorf("archive source and destination overlap")
		}
		if _, err := c.stat(ctx, destination); err == nil {
			return "", fmt.Errorf("archive already exists at %s; refusing to overwrite it", destination)
		} else if !nextcloudStatus(err, 404) {
			return "", err
		}
		if err := waitNextcloudSync(ctx, c.config.Socket, e.directory, true, report); err != nil {
			return "", err
		}
		report(videoProgress{phase: "Revoking the MP3 share…"})
		if err := c.revokeShare(ctx, e); err != nil {
			return "", err
		}
		if err := waitNextcloudSync(ctx, c.config.Socket, e.directory, true, report); err != nil {
			return "", err
		}
		files, err := archiveSnapshot(e.directory)
		if err != nil {
			return "", err
		}
		props, err := c.stat(ctx, source)
		if err != nil {
			return "", err
		}
		if props.ID == "" || props.ETag == "" || props.Type.Collection == nil {
			return "", fmt.Errorf("Nextcloud source has no stable directory ID/ETag")
		}
		var token [16]byte
		if _, err := rand.Read(token[:]); err != nil {
			return "", err
		}
		job = &archiveTransaction{Version: 1, Directory: e.directory, Title: e.title, ID: e.id, Server: c.config.URL, User: c.config.User, Source: source, Destination: destination, SourceID: props.ID, ETag: props.ETag, Files: files, Token: fmt.Sprintf("beholder-%x", token[:]), Phase: "prepared"}
		if err := c.checkRemoteSource(ctx, job); err != nil {
			return "", err
		}
		if err := saveArchiveTransaction(&c.config, job); err != nil {
			return "", err
		}
	}
	if job.Phase == "prepared" {
		if err := buildEpisodeArchive(ctx, &c.config, job, report); err != nil {
			return "", err
		}
		if err := c.uploadArchive(ctx, job, report); err != nil {
			return "", err
		}
		verified = true
		job.Phase = "uploaded"
		if err := saveArchiveTransaction(&c.config, job); err != nil {
			return "", err
		}
	}
	if job.Phase == "uploaded" || job.Phase == "deleting" {
		if !verified {
			got, err := c.remoteHash(ctx, job.Destination, "Verifying archive before cleanup", report)
			if err != nil {
				return "", err
			}
			if got != job.Hash {
				return "", fmt.Errorf("archive checksum mismatch; refusing source cleanup")
			}
			verified = true
		}
		_, err = c.stat(ctx, job.Source)
		if err == nil {
			if err := checkArchiveSource(job); err != nil {
				return "", err
			}
			if err := waitNextcloudSync(ctx, c.config.Socket, job.Directory, true, report); err != nil {
				return "", err
			}
			if err := c.checkRemoteSource(ctx, job); err != nil {
				return "", err
			}
			if job.Phase == "uploaded" {
				entries, err := c.trashEntries(ctx)
				if err != nil {
					return "", err
				}
				job.TrashBefore = map[string]bool{}
				for _, entry := range entries {
					job.TrashBefore[entry.Href] = true
				}
				job.Phase = "deleting"
				if err := saveArchiveTransaction(&c.config, job); err != nil {
					return "", err
				}
			}
			report(videoProgress{phase: "Removing archived episode from Nextcloud…"})
			// Sync and remote inspection may have taken a while. Check local files
			// again immediately before issuing the conditional server deletion.
			if err := checkArchiveSource(job); err != nil {
				return "", err
			}
			// SabreDAV compares concrete If-Match tags only for IFile nodes, so
			// even a matching collection ETag returns 412. Check the directory's
			// identity/version explicitly, then require existence on DELETE.
			if err := c.checkArchiveDirectory(ctx, job); err != nil {
				return "", err
			}
			if err := c.empty(ctx, "DELETE", c.files(job.Source), map[string]string{"If-Match": "*"}); err != nil {
				return "", err
			}
		} else if !nextcloudStatus(err, 404) || job.Phase != "deleting" {
			return "", fmt.Errorf("archive source disappeared before cleanup: %w", err)
		}
		if _, err := c.stat(ctx, job.Source); !nextcloudStatus(err, 404) {
			if err != nil {
				return "", err
			}
			return "", fmt.Errorf("Nextcloud source still exists after deletion")
		}
		job.Phase = "deleted"
		if err := saveArchiveTransaction(&c.config, job); err != nil {
			return "", err
		}
	}
	if job.Phase == "deleted" {
		if !verified {
			got, err := c.remoteHash(ctx, job.Destination, "Verifying archive before trash cleanup", report)
			if err != nil {
				return "", err
			}
			if got != job.Hash {
				return "", fmt.Errorf("archive checksum mismatch; refusing trash cleanup")
			}
		}
		report(videoProgress{phase: "Purging this episode’s uncompressed trash copy…"})
		if err := c.purgeEpisodeTrash(ctx, job); err != nil {
			return "", err
		}
		job.Phase = "purged"
		if err := saveArchiveTransaction(&c.config, job); err != nil {
			return "", err
		}
	}
	if job.Phase != "purged" {
		return "", fmt.Errorf("unknown archive recovery phase %q", job.Phase)
	}
	for {
		_, err := os.Lstat(job.Directory)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", err
		}
		report(videoProgress{phase: "Waiting for Nextcloud to remove the local episode…"})
		if err := waitNextcloudTick(ctx); err != nil {
			return "", err
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.RemoveAll(archiveWorkDirectory(&c.config, job.Directory)); err != nil {
		return "", err
	}
	return job.Destination, nil
}

func pendingArchiveEpisodes(cfg config) ([]episode, error) {
	if cfg.nextcloud == nil {
		return nil, nil
	}
	entries, err := os.ReadDir(cfg.nextcloud.WorkDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var episodes []episode
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(cfg.nextcloud.WorkDir, entry.Name(), "job.json"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var job archiveTransaction
		if err := json.Unmarshal(data, &job); err != nil {
			return nil, err
		}
		if !withinDirectory(cfg.root, job.Directory) {
			continue
		}
		pod, known, err := podcastAt(filepath.Dir(job.Directory))
		if err != nil {
			return nil, err
		}
		if !known {
			continue
		}
		e := episode{podcast: pod, id: job.ID, title: job.Title, directory: job.Directory, stage: transferred, archivePending: true, next: "Resume archive upload/cleanup."}
		if _, err := readArchiveTransaction(cfg.nextcloud, e); err != nil {
			return nil, err
		}
		episodes = append(episodes, e)
	}
	return episodes, nil
}
