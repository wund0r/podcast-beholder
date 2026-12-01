package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

type fakeTrash struct{ original, name, directory string }
type fakeNextcloud struct {
	mu                                                                         sync.Mutex
	t                                                                          *testing.T
	server                                                                     *httptest.Server
	root, uploads, local, source                                               string
	shares                                                                     map[string]nextcloudShare
	trash                                                                      map[string]fakeTrash
	requests, creates, updates, shareDeletes, chunkPuts, sourceDeletes, purges int
	failCreateResponse, failChunk, failPurge, corruptArchive, retainLocal      bool
	sourceDeleted                                                              bool
	sourceETag                                                                 string
	afterUpload                                                                func()
}

func newFakeNextcloud(t *testing.T, cfg *config, e episode) *fakeNextcloud {
	t.Helper()
	f := &fakeNextcloud{t: t, root: t.TempDir(), uploads: t.TempDir(), local: e.directory, shares: map[string]nextcloudShare{}, trash: map[string]fakeTrash{}, sourceETag: `"stable"`}
	c := &nextcloudConfig{User: "testuser", SyncRoot: cfg.root, RemoteRoot: "/", ArchiveRoot: "/_archive_/подвал", PasswordEnv: "BEHOLDER_TEST_NC_PASSWORD", WorkDir: t.TempDir()}
	f.source, _ = c.remotePath(e.directory)
	f.syncLocal()
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	c.URL = f.server.URL
	t.Setenv(c.PasswordEnv, "test-app-password")
	// The fake desktop copies files before reporting OK, and emulates remote
	// deletions only inside this test's disposable local episode directory.
	dir, err := os.MkdirTemp("/tmp", "bhnc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	c.Socket = filepath.Join(dir, "socket")
	listener, err := net.Listen("unix", c.Socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				scanner := bufio.NewScanner(conn)
				if scanner.Scan() {
					line := scanner.Text()
					_, local, _ := strings.Cut(line, ":")
					f.mu.Lock()
					f.syncLocal()
					f.mu.Unlock()
					fmt.Fprintf(conn, "REGISTER_PATH:/unused\nSTATUS:OK:%s\n", local)
				}
			}()
		}
	}()
	cfg.nextcloud = c
	return f
}

func (f *fakeNextcloud) syncLocal() {
	if f.sourceDeleted {
		return
	}
	err := filepath.WalkDir(f.local, func(filename string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(f.local, filename)
		target := filepath.Join(f.root, filepath.FromSlash(f.source), rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(filename)
		if err != nil {
			return err
		}
		if err := os.WriteFile(target, data, 0600); err != nil {
			return err
		}
		return os.Chtimes(target, info.ModTime(), info.ModTime())
	})
	if err != nil {
		f.t.Error(err)
	}
}

func (f *fakeNextcloud) change(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }

func fakeDAVEntry(href, filename string, trash *fakeTrash, etags ...string) string {
	info, err := os.Stat(filename)
	if err != nil {
		return ""
	}
	typ := ""
	if info.IsDir() {
		typ = "<d:collection/>"
	}
	etag := `"stable"`
	if len(etags) > 0 {
		etag = etags[0]
	}
	props := fmt.Sprintf(`<d:getcontentlength>%d</d:getcontentlength><d:getetag>%s</d:getetag><d:getlastmodified>%s</d:getlastmodified><oc:fileid>17</oc:fileid><d:resourcetype>%s</d:resourcetype>`, info.Size(), html.EscapeString(etag), info.ModTime().UTC().Format(http.TimeFormat), typ)
	if trash != nil {
		props += fmt.Sprintf(`<nc:trashbin-original-location>%s</nc:trashbin-original-location><nc:trashbin-filename>%s</nc:trashbin-filename>`, html.EscapeString(trash.original), html.EscapeString(trash.name))
	}
	return `<d:response><d:href>` + html.EscapeString((&url.URL{Path: href}).String()) + `</d:href><d:propstat><d:prop>` + props + `</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`
}

func writeDAV(w http.ResponseWriter, entries string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(207)
	fmt.Fprint(w, `<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns" xmlns:nc="http://nextcloud.org/ns">`+entries+`</d:multistatus>`)
}

func fakePropfind(w http.ResponseWriter, r *http.Request, filename string, etags ...string) {
	info, err := os.Stat(filename)
	if err != nil {
		w.WriteHeader(404)
		return
	}
	entries := fakeDAVEntry(r.URL.Path, filename, nil, etags...)
	if info.IsDir() && r.Header.Get("Depth") == "1" {
		children, _ := os.ReadDir(filename)
		for _, child := range children {
			entries += fakeDAVEntry(path.Join(r.URL.Path, child.Name()), filepath.Join(filename, child.Name()), nil)
		}
	}
	writeDAV(w, entries)
}

func (f *fakeNextcloud) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	user, password, ok := r.BasicAuth()
	if !ok || user != "testuser" || password != "test-app-password" {
		f.t.Error("missing credentials")
		w.WriteHeader(401)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/ocs/") {
		f.serveShares(w, r)
		return
	}
	const files = "/remote.php/dav/files/testuser"
	const uploads = "/remote.php/dav/uploads/testuser"
	const trash = "/remote.php/dav/trashbin/testuser/trash"
	if strings.HasPrefix(r.URL.Path, trash) {
		switch r.Method {
		case "PROPFIND":
			entries := ""
			for name, item := range f.trash {
				entries += fakeDAVEntry(trash+"/"+name, item.directory, &item)
			}
			writeDAV(w, entries)
		case "DELETE":
			if r.URL.Path == trash {
				f.t.Error("attempted to empty whole trash")
				w.WriteHeader(403)
				return
			}
			if f.failPurge {
				w.WriteHeader(503)
				return
			}
			name := path.Base(r.URL.Path)
			item, ok := f.trash[name]
			if !ok {
				w.WriteHeader(404)
				return
			}
			os.RemoveAll(item.directory)
			delete(f.trash, name)
			f.purges++
			w.WriteHeader(204)
		default:
			w.WriteHeader(405)
		}
		return
	}
	if strings.HasPrefix(r.URL.Path, uploads+"/") {
		filename := filepath.Join(f.uploads, filepath.FromSlash(strings.TrimPrefix(r.URL.Path, uploads+"/")))
		switch r.Method {
		case "MKCOL":
			if err := os.Mkdir(filename, 0755); os.IsExist(err) {
				w.WriteHeader(405)
			} else if err != nil {
				f.t.Error(err)
				w.WriteHeader(500)
			} else {
				w.WriteHeader(201)
			}
		case "PROPFIND":
			fakePropfind(w, r, filename)
		case "PUT":
			if f.failChunk {
				w.WriteHeader(503)
				return
			}
			data, err := io.ReadAll(r.Body)
			if err != nil {
				f.t.Error(err)
			}
			os.WriteFile(filename, data, 0600)
			f.chunkPuts++
			w.WriteHeader(201)
		case "MOVE":
			if r.Header.Get("Overwrite") != "F" {
				f.t.Error("archive overwrite not disabled")
			}
			u, _ := url.Parse(r.Header.Get("Destination"))
			target := filepath.Join(f.root, filepath.FromSlash(strings.TrimPrefix(u.Path, files)))
			if fileExists(target) {
				w.WriteHeader(412)
				return
			}
			entries, _ := os.ReadDir(filepath.Dir(filename))
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			var data []byte
			for _, entry := range entries {
				b, err := os.ReadFile(filepath.Join(filepath.Dir(filename), entry.Name()))
				if err != nil {
					f.t.Error(err)
				}
				data = append(data, b...)
			}
			if err := os.WriteFile(target, data, 0600); err != nil {
				f.t.Error(err)
				w.WriteHeader(500)
				return
			}
			os.RemoveAll(filepath.Dir(filename))
			if f.afterUpload != nil {
				f.afterUpload()
				f.afterUpload = nil
			}
			w.WriteHeader(201)
		default:
			w.WriteHeader(405)
		}
		return
	}
	if strings.HasPrefix(r.URL.Path, files+"/") {
		remote := strings.TrimPrefix(r.URL.Path, files)
		filename := filepath.Join(f.root, filepath.FromSlash(remote))
		switch r.Method {
		case "PROPFIND":
			if remote == f.source {
				fakePropfind(w, r, filename, f.sourceETag)
			} else {
				fakePropfind(w, r, filename)
			}
		case "MKCOL":
			if err := os.Mkdir(filename, 0755); os.IsExist(err) {
				w.WriteHeader(405)
			} else if err != nil {
				w.WriteHeader(500)
			} else {
				w.WriteHeader(201)
			}
		case "GET":
			if f.corruptArchive && strings.HasSuffix(remote, ".7z") {
				fmt.Fprint(w, "corrupt archive")
				return
			}
			data, err := os.ReadFile(filename)
			if err != nil {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Write(data)
		case "DELETE":
			if remote != f.source || r.Header.Get("If-Match") == "" {
				f.t.Errorf("unsafe source deletion: %s", remote)
				w.WriteHeader(412)
				return
			}
			// Match SabreDAV: specific If-Match ETags apply only to IFile,
			// while collections accept only the existence condition '*'.
			if r.Header.Get("If-Match") != "*" {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(412)
				fmt.Fprint(w, `<d:error xmlns:d="DAV:" xmlns:s="http://sabredav.org/ns"><s:message>An If-Match header was specified, but none of the specified ETags matched.</s:message></d:error>`)
				return
			}
			if f.sourceDeleted {
				w.WriteHeader(412)
				return
			}
			entry := path.Base(remote) + ".d123"
			target := filepath.Join(f.uploads, "deleted-episode")
			if err := os.Rename(filename, target); err != nil {
				f.t.Error(err)
				w.WriteHeader(500)
				return
			}
			f.trash[entry] = fakeTrash{original: strings.TrimPrefix(path.Dir(remote), "/"), name: path.Base(remote), directory: target}
			f.sourceDeletes++
			f.sourceDeleted = true
			if !f.retainLocal {
				if err := os.RemoveAll(f.local); err != nil {
					f.t.Error(err)
				}
			}
			w.WriteHeader(204)
		default:
			w.WriteHeader(405)
		}
		return
	}
	w.WriteHeader(404)
}

func (f *fakeNextcloud) serveShares(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("OCS-APIRequest") != "true" {
		f.t.Error("missing OCS header")
	}
	base := "/ocs/v2.php/apps/files_sharing/api/v1/shares"
	id := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, base), "/")
	var data any = []any{}
	switch r.Method {
	case "GET":
		var items []nextcloudShare
		for key, share := range f.shares {
			if id == "" || key == id {
				items = append(items, share)
			}
		}
		if id != "" && len(items) == 0 {
			w.WriteHeader(404)
			return
		}
		data = items
	case "POST":
		r.ParseForm()
		if r.Form.Get("shareType") != "3" || r.Form.Get("permissions") != "1" {
			f.t.Error("share is not explicitly read-only")
		}
		id = strconv.Itoa(len(f.shares) + 1)
		// Match the user's server: READ | SHARE and expiration at end of day.
		share := nextcloudShare{ID: nextcloudID(id), URL: f.server.URL + "/s/link" + id, Label: r.Form.Get("label"), Type: 3, Permissions: 17, Expiration: r.Form.Get("expireDate") + " 23:59:59"}
		f.shares[id] = share
		f.creates++
		data = share
		if f.failCreateResponse {
			w.WriteHeader(503)
			return
		}
	case "PUT":
		r.ParseForm()
		share := f.shares[id]
		share.Expiration = r.Form.Get("expireDate") + " 23:59:59"
		share.Permissions = 17
		f.shares[id] = share
		f.updates++
	case "DELETE":
		if _, ok := f.shares[id]; !ok {
			w.WriteHeader(404)
			return
		}
		delete(f.shares, id)
		f.shareDeletes++
	default:
		w.WriteHeader(405)
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"ocs": map[string]any{"meta": map[string]any{"statuscode": 200}, "data": data}})
}

func TestNextcloudReadOnlyShareValidation(t *testing.T) {
	const expiry = "2026-12-30"
	valid := nextcloudShare{ID: "307", Type: 3, Permissions: 17, Expiration: expiry + " 23:59:59", URL: "https://cloud.example/s/test"}
	for _, permissions := range []int{1, 17} {
		share := valid
		share.Permissions = permissions
		if err := share.validateReadOnly(expiry); err != nil {
			t.Fatalf("read-only permissions %d rejected: %v", permissions, err)
		}
	}
	for _, permissions := range []int{0, 2, 3, 5, 9, 16, 19, 21, 25, 31, 33} {
		share := valid
		share.Permissions = permissions
		err := share.validateReadOnly(expiry)
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("permissions %d", permissions)) {
			t.Errorf("invalid permissions %d: %v", permissions, err)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*nextcloudShare)
		detail string
	}{
		{"not public", func(s *nextcloudShare) { s.Type = 0 }, "share type 0"},
		{"shorter expiry", func(s *nextcloudShare) { s.Expiration = "2026-12-01 23:59:59" }, "2026-12-01"},
		{"longer expiry", func(s *nextcloudShare) { s.Expiration = "2027-01-30 23:59:59" }, "2027-01-30"},
		{"no expiry", func(s *nextcloudShare) { s.Expiration = "" }, "expires at"},
		{"no URL", func(s *nextcloudShare) { s.URL = "" }, "no public share URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			share := valid
			tc.change(&share)
			if err := share.validateReadOnly(expiry); err == nil || !strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("wrong validation error: %v", err)
			}
		})
	}
}

func TestNextcloudShareRetryRerenderAndReadOnlyScan(t *testing.T) {
	cfg, e := postFixture(t, "zp", "122")
	f := newFakeNextcloud(t, &cfg, e)
	f.change(func() { f.failCreateResponse = true })
	report := func(videoProgress) {}
	if _, err := nextEpisodeStep(context.Background(), cfg, e, report); err == nil {
		t.Fatal("lost share response reported success")
	}
	f.change(func() { f.failCreateResponse = false })
	if _, err := nextEpisodeStep(context.Background(), cfg, e, report); err != nil {
		t.Fatal(err)
	}
	state, err := readEpisodeState(filesForVideo(e).state)
	if err != nil {
		t.Fatal(err)
	}
	if state.Share == nil || state.Share.Expires != monthAfter(time.Now()) {
		t.Fatal("share was not persisted")
	}
	f.change(func() {
		if f.creates != 1 {
			t.Fatal("retry created duplicate share")
		}
	})
	before := 0
	f.change(func() { before = f.requests })
	snapshot := scan(cfg)
	if len(snapshot.episodes) != 1 || snapshot.episodes[0].shareURL != state.Share.URL {
		t.Fatal("share absent from dashboard data")
	}
	if _, err := ensureNextcloudShare(context.Background(), cfg, e, report); err != nil {
		t.Fatal(err)
	}
	f.change(func() {
		if f.requests != before {
			t.Fatal("scan or unchanged render performed network work")
		}
	})
	mp3 := filesForVideo(e).mp3
	put(t, mp3, strings.Repeat("x", len("fixture audio bytes")))
	when := time.Now().Add(time.Second)
	os.Chtimes(mp3, when, when)
	if _, err := ensureNextcloudShare(context.Background(), cfg, e, report); err != nil {
		t.Fatal(err)
	}
	f.change(func() {
		if f.creates != 1 || f.updates != 2 {
			t.Fatalf("wrong share reuse: creates=%d updates=%d", f.creates, f.updates)
		}
	})
	for _, tc := range []struct{ from, to string }{{"2026-01-31", "2026-02-28"}, {"2028-01-31", "2028-02-29"}, {"2026-12-30", "2027-01-30"}} {
		date, _ := time.Parse("2006-01-02", tc.from)
		if got := monthAfter(date); got != tc.to {
			t.Errorf("%s: %s", tc.from, got)
		}
	}
}

func tinyWAV() []byte {
	pcm := bytes.Repeat([]byte{1, 2, 3, 4, 5, 6}, 4096)
	var b bytes.Buffer
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+len(pcm)))
	b.WriteString("WAVEfmt ")
	binary.Write(&b, binary.LittleEndian, uint32(16))
	binary.Write(&b, binary.LittleEndian, uint16(1))
	binary.Write(&b, binary.LittleEndian, uint16(1))
	binary.Write(&b, binary.LittleEndian, uint32(48000))
	binary.Write(&b, binary.LittleEndian, uint32(144000))
	binary.Write(&b, binary.LittleEndian, uint16(3))
	binary.Write(&b, binary.LittleEndian, uint16(24))
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(len(pcm)))
	b.Write(pcm)
	return b.Bytes()
}

func archiveFixture(t *testing.T) (config, episode, *fakeNextcloud) {
	t.Helper()
	if _, err := exec.LookPath("7z"); err != nil {
		t.Skip("7z unavailable")
	}
	cfg, e := postFixture(t, "zp", "122")
	e.stage = transferred
	put(t, filepath.Join(e.directory, "запись [1].wav"), string(tinyWAV()))
	put(t, filepath.Join(e.directory, "nested", "драфт & final.txt"), "edited post")
	if err := os.Mkdir(filepath.Join(e.directory, "empty directory"), 0755); err != nil {
		t.Fatal(err)
	}
	f := newFakeNextcloud(t, &cfg, e)
	return cfg, e, f
}

func TestArchiveRoundTripRetryAndSessionStatus(t *testing.T) {
	cfg, e, f := archiveFixture(t)
	if _, err := ensureNextcloudShare(context.Background(), cfg, e, func(videoProgress) {}); err != nil {
		t.Fatal(err)
	}
	// An older deleted copy of exactly this episode must remain untouched.
	old := t.TempDir()
	put(t, filepath.Join(old, "keep"), "old trash")
	f.change(func() {
		f.trash["old-copy"] = fakeTrash{original: strings.TrimPrefix(f.source, "/"), name: path.Base(f.source), directory: old}
		f.failChunk = true
	})
	want := map[string][]byte{}
	filepath.WalkDir(e.directory, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(e.directory, name)
			want[rel], _ = os.ReadFile(name)
		}
		return nil
	})
	if _, err := runArchiveStep(context.Background(), cfg, e, func(videoProgress) {}); err == nil {
		t.Fatal("failed upload reported success")
	}
	job, err := readArchiveTransaction(cfg.nextcloud, e)
	if err != nil || job == nil || job.Hash == "" {
		t.Fatalf("missing retry record: %v", err)
	}
	if !fileExists(filepath.Join(e.directory, "запись [1].wav")) {
		t.Fatal("recordings removed before successful upload")
	}
	want[".beholder.json"], _ = os.ReadFile(filesForVideo(e).state)
	f.change(func() {
		if f.shareDeletes != 1 {
			t.Fatal("managed share was not revoked")
		}
	})
	archive := filepath.Join(archiveWorkDirectory(cfg.nextcloud, e.directory), "episode.7z")
	before, _ := os.Stat(archive)
	f.change(func() { f.failChunk = false; f.failPurge = true })
	if _, err := runArchiveStep(context.Background(), cfg, e, func(videoProgress) {}); err == nil {
		t.Fatal("failed purge reported success")
	}
	after, _ := os.Stat(archive)
	if !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("retry recompressed the archive")
	}
	if _, err := os.Stat(e.directory); !os.IsNotExist(err) {
		t.Fatal("fake desktop did not remove local folder")
	}
	pending := scan(cfg)
	if len(pending.episodes) != 1 || !pending.episodes[0].archivePending {
		t.Fatal("interrupted cleanup vanished from dashboard")
	}
	f.change(func() { f.failPurge = false })
	f.change(func() { f.corruptArchive = true })
	if _, err := nextEpisodeStep(context.Background(), cfg, pending.episodes[0], func(videoProgress) {}); err == nil {
		t.Fatal("purged source backup after uploaded archive changed")
	}
	f.change(func() {
		if f.purges != 0 {
			t.Fatal("unverified archive triggered trash purge")
		}
		f.corruptArchive = false
	})
	result, err := nextEpisodeStep(context.Background(), cfg, pending.episodes[0], func(videoProgress) {})
	if err != nil {
		t.Fatal(err)
	}
	if !result.archived {
		t.Fatal("archive outcome missing")
	}
	f.change(func() {
		if f.sourceDeletes != 1 || f.purges != 1 || len(f.trash) != 1 {
			t.Fatalf("incorrect cleanup: deletes=%d purges=%d trash=%d", f.sourceDeletes, f.purges, len(f.trash))
		}
	})
	if _, err := os.Stat(archiveWorkDirectory(cfg.nextcloud, e.directory)); !os.IsNotExist(err) {
		t.Fatal("finished recovery record retained")
	}
	remote := filepath.Join(f.root, filepath.FromSlash(cfg.nextcloud.archivePath(e)))
	extracted := t.TempDir()
	cmd := exec.Command("7z", "x", "-bd", "-y", "-o"+extracted, remote)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("extract: %v %s", err, data)
	}
	for name, data := range want {
		got, err := os.ReadFile(filepath.Join(extracted, filepath.Base(e.directory), name))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("archive did not preserve %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(extracted, filepath.Base(e.directory), "empty directory")); err != nil {
		t.Fatal("empty directory lost")
	}
	m := newDashboard(cfg)
	m.loading = false
	m.data = snapshot{podcasts: []podcast{e.podcast}, episodes: []episode{e}}
	jobUI := &pipelineJob{episode: e, result: result, message: result.message}
	m.job = jobUI
	updated, _ := m.Update(stepFinishedMsg{jobUI})
	m = updated.(dashboard)
	updated, _ = m.Update(scan(cfg))
	m = updated.(dashboard)
	if len(m.rows()) != 1 || m.rows()[0].stage != archived {
		t.Fatal("archived row lost on refresh")
	}
	updated, _ = m.Update(scan(cfg))
	m = updated.(dashboard)
	if len(m.rows()) != 1 {
		t.Fatal("refresh duplicated archived row")
	}
	for _, key := range []tea.KeyType{tea.KeyEnter, tea.KeySpace} {
		_, cmd := m.Update(tea.KeyMsg{Type: key})
		if cmd != nil {
			t.Fatal("archived row started local action")
		}
	}
	if len(scan(cfg).episodes) != 0 {
		t.Fatal("archived episode retained across sessions")
	}
	var output bytes.Buffer
	if err := advanceEpisode(cfg, filepath.Dir(e.directory), e.id, &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "already archived") {
		t.Fatal("CLI did not recognize remote archive")
	}
	if _, err := os.Stat(e.directory); !os.IsNotExist(err) {
		t.Fatal("CLI recreated archived episode")
	}
}

func TestArchiveCollectionDeleteAnd412Recovery(t *testing.T) {
	cfg, e, f := archiveFixture(t)
	c, err := newNextcloudClient(cfg.nextcloud)
	if err != nil {
		t.Fatal(err)
	}
	props, err := c.stat(context.Background(), f.source)
	if err != nil {
		t.Fatal(err)
	}
	// Reproduce the original error: even the current folder ETag is rejected.
	err = c.empty(context.Background(), "DELETE", c.files(f.source), map[string]string{"If-Match": props.ETag})
	if !nextcloudStatus(err, 412) || !strings.Contains(err.Error(), "none of the specified ETags matched") {
		t.Fatalf("expected informative collection precondition error: %v", err)
	}
	f.change(func() {
		if f.sourceDeletes != 0 {
			t.Fatal("failed condition deleted source")
		}
	})

	// Leave the same recovery phase as an interrupted/failed DELETE.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = runArchiveStep(ctx, cfg, e, func(p videoProgress) {
		if strings.HasPrefix(p.phase, "Removing archived episode") {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected interrupted cleanup: %v", err)
	}
	job, err := readArchiveTransaction(cfg.nextcloud, e)
	if err != nil || job == nil || job.Phase != "deleting" {
		t.Fatalf("missing DELETE recovery record: %v", err)
	}
	puts := 0
	f.change(func() { puts = f.chunkPuts })
	result, err := nextEpisodeStep(context.Background(), cfg, e, func(p videoProgress) {
		if strings.HasPrefix(p.phase, "Compressing episode") {
			t.Error("resume recompressed archive")
		}
	})
	if err != nil || !result.archived {
		t.Fatalf("resume failed: %+v %v", result, err)
	}
	f.change(func() {
		if f.chunkPuts != puts || f.sourceDeletes != 1 {
			t.Fatal("resume reuploaded archive or failed cleanup")
		}
	})
}

func TestNextcloudErrorDetailsRedactCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(412)
		fmt.Fprint(w, `<d:error xmlns:d="DAV:" xmlns:s="http://sabredav.org/ns"><s:message>Failure with test-app-password&#10;try again</s:message></d:error>`)
	}))
	defer server.Close()
	c := &nextcloudClient{config: nextcloudConfig{User: "testuser"}, password: "test-app-password", http: server.Client()}
	err := c.empty(context.Background(), "GET", server.URL, nil)
	if !nextcloudStatus(err, 412) || !strings.Contains(err.Error(), "Failure with [redacted] try again") || strings.Contains(err.Error(), c.password) {
		t.Fatalf("unsafe or missing server detail: %v", err)
	}
}

func TestArchiveNeverDeletesUnverifiedOrChangedSource(t *testing.T) {
	for _, mode := range []string{"corrupt upload", "changed local file", "new remote file", "late local edit", "late remote edit", "existing destination"} {
		t.Run(mode, func(t *testing.T) {
			cfg, e, f := archiveFixture(t)
			f.change(func() {
				switch mode {
				case "corrupt upload":
					f.corruptArchive = true
				case "changed local file":
					f.afterUpload = func() { put(t, filepath.Join(e.directory, "new recording.wav"), "new material") }
				case "new remote file":
					f.afterUpload = func() {
						put(t, filepath.Join(f.root, filepath.FromSlash(f.source), "cloud-only.wav"), "remote recording")
					}
				case "existing destination":
					put(t, filepath.Join(f.root, filepath.FromSlash(cfg.nextcloud.archivePath(e))), "someone else's archive")
				}
			})
			if _, err := runArchiveStep(context.Background(), cfg, e, func(p videoProgress) {
				if mode == "late local edit" && strings.HasPrefix(p.phase, "Removing archived episode") {
					put(t, filepath.Join(e.directory, "late.wav"), "late recording")
				}
				if mode == "late remote edit" && strings.HasPrefix(p.phase, "Removing archived episode") {
					f.change(func() { f.sourceETag = `"changed"` })
				}
			}); err == nil {
				t.Fatal("unsafe archive accepted")
			}
			f.change(func() {
				if f.sourceDeletes != 0 || f.purges != 0 {
					t.Fatal("source was deleted")
				}
			})
			if !fileExists(filepath.Join(e.directory, "запись [1].wav")) {
				t.Fatal("original WAV removed")
			}
		})
	}
}

func TestNextcloudArchiveFollowsSeparateTransferStep(t *testing.T) {
	if _, err := exec.LookPath("7z"); err != nil {
		t.Skip("7z unavailable")
	}
	cfg, e, _ := transferFixture(t)
	f := newFakeNextcloud(t, &cfg, e)
	result, err := nextEpisodeStep(context.Background(), cfg, e, func(videoProgress) {})
	if err != nil {
		t.Fatal(err)
	}
	if result.archived {
		t.Fatal("transfer also archived episode")
	}
	rows := scan(cfg).episodes
	if len(rows) != 1 || rows[0].stage != transferred {
		t.Fatal("transfer did not stop at Transferred")
	}
	f.change(func() {
		if f.sourceDeletes != 0 || f.requests != 0 {
			t.Fatal("transfer invoked Nextcloud archive action")
		}
	})
	result, err = nextEpisodeStep(context.Background(), cfg, rows[0], func(videoProgress) {})
	if err != nil {
		t.Fatal(err)
	}
	if !result.archived {
		t.Fatal("Enter on Transferred did not archive episode")
	}
}

func TestArchiveCancellationResumesLocalCleanup(t *testing.T) {
	cfg, e, f := archiveFixture(t)
	f.change(func() { f.retainLocal = true })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := runArchiveStep(ctx, cfg, e, func(p videoProgress) {
		if strings.HasPrefix(p.phase, "Waiting for Nextcloud to remove") {
			cancel()
		}
	})
	if err != context.Canceled {
		t.Fatalf("unexpected cancellation: %v", err)
	}
	if _, err := os.Stat(e.directory); err != nil {
		t.Fatal("Beholder directly removed local episode")
	}
	job, _ := readArchiveTransaction(cfg.nextcloud, e)
	if job == nil || job.Phase != "purged" {
		t.Fatal("cleanup recovery record missing")
	}
	if err := os.RemoveAll(e.directory); err != nil {
		t.Fatal(err)
	} // Simulate the desktop catching up.
	if _, err := runArchiveStep(context.Background(), cfg, e, func(videoProgress) {}); err != nil {
		t.Fatal(err)
	}
	f.change(func() {
		if f.sourceDeletes != 1 || f.purges != 1 {
			t.Fatal("retry repeated destructive steps")
		}
	})
}

func TestNextcloudConfigurationAndArchivePathBoundaries(t *testing.T) {
	cfg, e, f := archiveFixture(t)
	c := *cfg.nextcloud
	c.WorkDir = filepath.Join(c.SyncRoot, "temporary")
	if c.validate() == nil {
		t.Fatal("archive cache accepted inside sync root")
	}
	if _, err := cfg.nextcloud.remotePath(filepath.Dir(cfg.nextcloud.SyncRoot)); err == nil {
		t.Fatal("path outside sync root accepted")
	}
	c = *cfg.nextcloud
	c.User = "../other"
	if c.validate() == nil {
		t.Fatal("invalid user path accepted")
	}
	client, err := newNextcloudClient(cfg.nextcloud)
	if err != nil {
		t.Fatal(err)
	}
	for _, href := range []string{"/remote.php/dav/trashbin/testuser/trash", "/remote.php/dav/files/testuser/zp", "https://other.test/remote.php/dav/trashbin/testuser/trash/x"} {
		if _, err := client.trashAddress(href); err == nil {
			t.Fatalf("unsafe trash address accepted: %s", href)
		}
	}
	if err := os.Symlink(filepath.Join(f.root, "outside"), filepath.Join(e.directory, "external")); err != nil {
		t.Fatal(err)
	}
	if _, err := archiveSnapshot(e.directory); err == nil {
		t.Fatal("archive accepted symlink")
	}
}
