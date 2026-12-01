package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type nextcloudConfig struct {
	URL          string `json:"url"`
	User         string `json:"user"`
	SyncRoot     string `json:"sync_root"`
	RemoteRoot   string `json:"remote_root"`
	ArchiveRoot  string `json:"archive_root"`
	PasswordEnv  string `json:"password_env"`
	PasswordFile string `json:"password_file"`
	WorkDir      string `json:"work_dir"`
	Socket       string `json:"socket"`
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(p, "~"), "/"))
	}
	return p
}

func loadNextcloudConfig(filename string) (*nextcloudConfig, error) {
	data, err := os.ReadFile(expandHome(filename))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	c := nextcloudConfig{RemoteRoot: "/", ArchiveRoot: "/_archive_/подвал", PasswordEnv: "BEHOLDER_NEXTCLOUD_PASSWORD", WorkDir: filepath.Join(cache, "beholder", "archives")}
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("Nextcloud configuration: %w", err)
	}
	c.SyncRoot, c.WorkDir, c.PasswordFile = expandHome(c.SyncRoot), expandHome(c.WorkDir), expandHome(c.PasswordFile)
	if c.Socket == "" {
		runtime := os.Getenv("XDG_RUNTIME_DIR")
		if runtime == "" {
			runtime = fmt.Sprintf("/run/user/%d", os.Getuid())
		}
		c.Socket = filepath.Join(runtime, "Nextcloud", "socket")
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c nextcloudConfig) validate() error {
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost"))) {
		return fmt.Errorf("Nextcloud URL must be an HTTPS instance URL without credentials or a query")
	}
	if c.User == "" || strings.ContainsAny(c.User, "/\\\r\n") || c.User == "." || c.User == ".." {
		return fmt.Errorf("invalid Nextcloud user")
	}
	for _, p := range []string{c.RemoteRoot, c.ArchiveRoot} {
		if !strings.HasPrefix(p, "/") || path.Clean(p) != p || strings.ContainsAny(p, "\r\n\\") {
			return fmt.Errorf("Nextcloud remote paths must be clean absolute paths")
		}
	}
	if c.ArchiveRoot == "/" || !filepath.IsAbs(c.SyncRoot) || !filepath.IsAbs(c.WorkDir) {
		return fmt.Errorf("Nextcloud needs absolute sync_root/work_dir and a non-root archive_root")
	}
	if withinDirectory(c.SyncRoot, c.WorkDir) || withinDirectory(c.WorkDir, c.SyncRoot) {
		return fmt.Errorf("Nextcloud work_dir must be outside the synced directory")
	}
	return nil
}

func withinDirectory(root, child string) bool {
	rel, err := filepath.Rel(root, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (c nextcloudConfig) remotePath(local string) (string, error) {
	abs, err := filepath.Abs(local)
	if err != nil {
		return "", err
	}
	if !withinDirectory(c.SyncRoot, abs) {
		return "", fmt.Errorf("%s is outside Nextcloud sync_root", local)
	}
	rel, _ := filepath.Rel(c.SyncRoot, abs)
	return path.Join(c.RemoteRoot, filepath.ToSlash(rel)), nil
}

func (c nextcloudConfig) archivePath(e episode) string {
	return path.Join(c.ArchiveRoot, e.podcast.folder, e.podcast.prefix+"_"+e.id+".7z")
}

type nextcloudClient struct {
	config   nextcloudConfig
	password string
	http     *http.Client
}

func newNextcloudClient(c *nextcloudConfig) (*nextcloudClient, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	password := os.Getenv(c.PasswordEnv)
	if password == "" && c.PasswordFile != "" {
		data, err := os.ReadFile(c.PasswordFile)
		if err != nil {
			return nil, fmt.Errorf("read Nextcloud app password: %w", err)
		}
		password = strings.TrimSpace(string(data))
	}
	if password == "" {
		return nil, fmt.Errorf("set %s or Nextcloud password_file to a dedicated app password", c.PasswordEnv)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Assembling a large chunked archive can take minutes on the server. The
	// action's context still cancels the request immediately.
	transport.ResponseHeaderTimeout = 10 * time.Minute
	return &nextcloudClient{config: *c, password: password, http: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (c *nextcloudClient) endpoint(p string) string {
	u, _ := url.Parse(c.config.URL)
	u.Path = strings.TrimRight(u.Path, "/") + p
	u.RawPath = ""
	return u.String()
}

func (c *nextcloudClient) files(p string) string {
	return c.endpoint("/remote.php/dav/files/" + c.config.User + "/" + strings.TrimPrefix(p, "/"))
}

type nextcloudHTTPError struct {
	status int
	method string
	detail string
}

func (e *nextcloudHTTPError) Error() string {
	message := fmt.Sprintf("Nextcloud %s: HTTP %d", e.method, e.status)
	if e.detail != "" {
		message += ": " + e.detail
	}
	return message
}
func nextcloudStatus(err error, status int) bool {
	var e *nextcloudHTTPError
	return errors.As(err, &e) && e.status == status
}

func (c *nextcloudClient) request(ctx context.Context, method, address string, body io.Reader, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.config.User, c.password)
	for key, value := range headers {
		if key == "Content-Length" {
			req.ContentLength, err = strconv.ParseInt(value, 10, 64)
			if err != nil {
				return nil, err
			}
		} else {
			req.Header.Set(key, value)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		var failure struct {
			Message string `xml:"message"`
		}
		_ = xml.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&failure)
		return nil, &nextcloudHTTPError{status: resp.StatusCode, method: method, detail: c.errorDetail(failure.Message)}
	}
	return resp, nil
}

func (c *nextcloudClient) errorDetail(message string) string {
	if c.password != "" {
		message = strings.ReplaceAll(message, c.password, "[redacted]")
	}
	message = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, message)
	message = strings.Join(strings.Fields(message), " ")
	runes := []rune(message)
	if len(runes) > 300 {
		message = string(runes[:300]) + "…"
	}
	return message
}

func (c *nextcloudClient) empty(ctx context.Context, method, address string, headers map[string]string) error {
	r, err := c.request(ctx, method, address, nil, headers)
	if err == nil {
		r.Body.Close()
	}
	return err
}

func (c *nextcloudClient) ocs(ctx context.Context, method, suffix string, values url.Values, out any) error {
	address := c.endpoint("/ocs/v2.php/apps/files_sharing/api/v1/shares" + suffix)
	var body io.Reader
	if method == http.MethodGet {
		address += "?" + values.Encode()
	} else {
		body = strings.NewReader(values.Encode())
	}
	r, err := c.request(ctx, method, address, body, map[string]string{"OCS-APIRequest": "true", "Accept": "application/json", "Content-Type": "application/x-www-form-urlencoded"})
	if err != nil {
		return err
	}
	defer r.Body.Close()
	var response struct {
		OCS struct {
			Meta struct {
				StatusCode int    `json:"statuscode"`
				Message    string `json:"message"`
			} `json:"meta"`
			Data json.RawMessage `json:"data"`
		} `json:"ocs"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&response); err != nil {
		return err
	}
	if response.OCS.Meta.StatusCode != 100 && response.OCS.Meta.StatusCode != 200 {
		return &nextcloudHTTPError{status: response.OCS.Meta.StatusCode, method: method + " share", detail: c.errorDetail(response.OCS.Meta.Message)}
	}
	if out != nil {
		return json.Unmarshal(response.OCS.Data, out)
	}
	return nil
}

type nextcloudID string

func (id *nextcloudID) UnmarshalJSON(data []byte) error {
	var value string
	if len(data) > 0 && data[0] == '"' {
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
	} else {
		value = string(data)
	}
	if _, err := strconv.ParseUint(value, 10, 64); err != nil {
		return fmt.Errorf("invalid Nextcloud ID")
	}
	*id = nextcloudID(value)
	return nil
}

type nextcloudShare struct {
	ID          nextcloudID `json:"id"`
	URL         string      `json:"url"`
	Label       string      `json:"label"`
	Type        int         `json:"share_type"`
	Permissions int         `json:"permissions"`
	Expiration  string      `json:"expiration"`
}

func (s nextcloudShare) validateReadOnly(expiry string) error {
	if s.Type != 3 {
		return fmt.Errorf("Nextcloud returned share type %d; expected public link (3)", s.Type)
	}
	// Nextcloud adds PERMISSION_SHARE (16) to read-only links when public
	// federation is enabled. It does not grant update/create/delete access.
	if s.Permissions != 1 && s.Permissions != 17 {
		return fmt.Errorf("Nextcloud returned permissions %d; expected read-only access (1 or 17)", s.Permissions)
	}
	if !strings.HasPrefix(s.Expiration, expiry) {
		return fmt.Errorf("Nextcloud share expires at %q; requested expiry date %s", s.Expiration, expiry)
	}
	if s.URL == "" {
		return fmt.Errorf("Nextcloud returned no public share URL")
	}
	return nil
}

type shareRecord struct {
	ID      nextcloudID `json:"id"`
	URL     string      `json:"url"`
	Expires string      `json:"expires"`
	Server  string      `json:"server"`
	User    string      `json:"user"`
	Path    string      `json:"path"`
	Audio   fileStamp   `json:"audio"`
	Revoked bool        `json:"revoked,omitempty"`
}

func monthAfter(t time.Time) string {
	first := time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, t.Location())
	last := first.AddDate(0, 1, -1).Day()
	return first.AddDate(0, 0, min(t.Day(), last)-1).Format("2006-01-02")
}

func (r *shareRecord) current(c *nextcloudConfig, audio fileStamp) bool {
	return r != nil && !r.Revoked && r.Audio == audio && r.Server == c.URL && r.User == c.User && r.URL != ""
}

func ensureNextcloudShare(ctx context.Context, cfg config, e episode, report func(videoProgress)) (string, error) {
	if cfg.nextcloud == nil {
		return "", nil
	}
	f := filesForVideo(e)
	audio, err := stamp(f.mp3)
	if err != nil {
		return "", err
	}
	state, err := readEpisodeState(f.state)
	if err != nil {
		return "", err
	}
	remote, err := cfg.nextcloud.remotePath(f.mp3)
	if err != nil {
		return "", err
	}
	if state.Share.current(cfg.nextcloud, audio) && state.Share.Path == remote {
		return state.Share.URL, nil
	}
	c, err := newNextcloudClient(cfg.nextcloud)
	if err != nil {
		return "", err
	}
	if err := waitNextcloudSync(ctx, c.config.Socket, f.mp3, false, report); err != nil {
		return "", err
	}
	// An old server version of the same-sized MP3 must never be shared on rerender.
	if err := c.verifyFile(ctx, remote, f.mp3, "Checking synced MP3", report); err != nil {
		return "", err
	}
	if latest, err := stamp(f.mp3); err != nil || latest != audio {
		return "", fmt.Errorf("MP3 changed while preparing its share; retry")
	}
	label := "beholder:" + e.podcast.prefix + "_" + e.id
	var shares []nextcloudShare
	if err := c.ocs(ctx, "GET", "", url.Values{"path": {remote}}, &shares); err != nil {
		return "", err
	}
	expiry := monthAfter(time.Now())
	var share nextcloudShare
	for _, candidate := range shares {
		if candidate.Label == label && candidate.Type == 3 {
			share = candidate
			break
		}
	}
	report(videoProgress{phase: "Creating read-only MP3 share…"})
	values := url.Values{"permissions": {"1"}, "expireDate": {expiry}}
	if share.ID == "" {
		values.Set("path", remote)
		values.Set("shareType", "3")
		values.Set("label", label)
		if err := c.ocs(ctx, "POST", "", values, &share); err != nil {
			return "", err
		}
	} else {
		if err := c.ocs(ctx, "PUT", "/"+string(share.ID), values, nil); err != nil {
			return "", err
		}
	}
	// Read back server policy/expiration, rather than claiming a month if it was shortened.
	var confirmed []nextcloudShare
	if err := c.ocs(ctx, "GET", "/"+string(share.ID), nil, &confirmed); err != nil {
		return "", err
	}
	if len(confirmed) != 1 {
		return "", fmt.Errorf("unexpected Nextcloud share response")
	}
	share = confirmed[0]
	if err := share.validateReadOnly(expiry); err != nil {
		return "", err
	}
	state, err = readEpisodeState(f.state)
	if err != nil {
		return "", err
	}
	state.Share = &shareRecord{ID: share.ID, URL: share.URL, Expires: expiry, Server: c.config.URL, User: c.config.User, Path: remote, Audio: audio}
	if err := saveEpisodeState(f.state, state); err != nil {
		return "", err
	}
	return share.URL, nil
}

func (c *nextcloudClient) revokeShare(ctx context.Context, e episode) error {
	f := filesForVideo(e)
	state, err := readEpisodeState(f.state)
	if err != nil {
		return err
	}
	remote, err := c.config.remotePath(f.mp3)
	if err != nil {
		return err
	}
	var shares []nextcloudShare
	err = c.ocs(ctx, "GET", "", url.Values{"path": {remote}}, &shares)
	if err != nil && !nextcloudStatus(err, 404) {
		return err
	}
	for _, share := range shares {
		if share.Type == 3 && (share.Label == "beholder:"+e.podcast.prefix+"_"+e.id || (state.Share != nil && state.Share.Server == c.config.URL && state.Share.User == c.config.User && share.ID == state.Share.ID)) {
			if err := c.ocs(ctx, "DELETE", "/"+string(share.ID), nil, nil); err != nil && !nextcloudStatus(err, 404) {
				return err
			}
		}
	}
	if state.Share != nil && !state.Share.Revoked {
		state.Share.Revoked = true
		return saveEpisodeState(f.state, state)
	}
	return nil
}

func nextcloudSyncStatus(ctx context.Context, socket, local string, directory bool) (string, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return "", fmt.Errorf("connect to Nextcloud desktop client: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	command := "RETRIEVE_FILE_STATUS:"
	if directory {
		command = "RETRIEVE_FOLDER_STATUS:"
	}
	if strings.ContainsAny(local, "\r\n") {
		return "", fmt.Errorf("invalid sync path")
	}
	if _, err := fmt.Fprintln(conn, command+local); err != nil {
		return "", err
	}
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		parts := strings.SplitN(scanner.Text(), ":", 3)
		if len(parts) == 3 && parts[0] == "STATUS" && strings.TrimRight(parts[2], "/") == strings.TrimRight(local, "/") {
			return strings.SplitN(parts[1], "+", 2)[0], nil
		}
	}
	return "", fmt.Errorf("Nextcloud desktop did not return sync status for %s", local)
}

func waitNextcloudSync(ctx context.Context, socket, local string, directory bool, report func(videoProgress)) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		status, err := nextcloudSyncStatus(ctx, socket, local, directory)
		if err != nil {
			return err
		}
		if status == "OK" {
			return nil
		}
		if status != "SYNC" && status != "NEW" {
			return fmt.Errorf("Nextcloud sync status is %s for %s; resolve it in the desktop client, then retry", status, local)
		}
		report(videoProgress{phase: "Waiting for Nextcloud sync…"})
		if err := waitNextcloudTick(ctx); err != nil {
			return err
		}
	}
}

func waitNextcloudTick(ctx context.Context) error {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type davProperties struct {
	Size     int64  `xml:"getcontentlength"`
	ETag     string `xml:"getetag"`
	Modified string `xml:"getlastmodified"`
	ID       string `xml:"fileid"`
	Type     struct {
		Collection *struct{} `xml:"collection"`
	} `xml:"resourcetype"`
	Original string `xml:"trashbin-original-location"`
	Name     string `xml:"trashbin-filename"`
}
type davEntry struct {
	Href  string `xml:"href"`
	Props []struct {
		Status string        `xml:"status"`
		Value  davProperties `xml:"prop"`
	} `xml:"propstat"`
}

func (e davEntry) properties() davProperties {
	var p davProperties
	for _, group := range e.Props {
		if strings.Contains(group.Status, " 200 ") {
			v := group.Value
			if v.ETag != "" {
				p.ETag = v.ETag
			}
			if v.ID != "" {
				p.ID = v.ID
			}
			if v.Modified != "" {
				p.Modified = v.Modified
			}
			if v.Size != 0 {
				p.Size = v.Size
			}
			if v.Type.Collection != nil {
				p.Type = v.Type
			}
			if v.Original != "" {
				p.Original = v.Original
			}
			if v.Name != "" {
				p.Name = v.Name
			}
		}
	}
	return p
}

func (c *nextcloudClient) propfind(ctx context.Context, address, depth string) ([]davEntry, error) {
	body := `<d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns" xmlns:nc="http://nextcloud.org/ns"><d:prop><d:getcontentlength/><d:getetag/><d:getlastmodified/><d:resourcetype/><oc:fileid/><nc:trashbin-original-location/><nc:trashbin-filename/></d:prop></d:propfind>`
	r, err := c.request(ctx, "PROPFIND", address, strings.NewReader(body), map[string]string{"Depth": depth, "Content-Type": "application/xml"})
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	var result struct {
		Entries []davEntry `xml:"response"`
	}
	if err := xml.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(&result); err != nil {
		return nil, err
	}
	return result.Entries, nil
}

func (c *nextcloudClient) stat(ctx context.Context, remote string) (davProperties, error) {
	entries, err := c.propfind(ctx, c.files(remote), "0")
	if err != nil {
		return davProperties{}, err
	}
	if len(entries) != 1 {
		return davProperties{}, fmt.Errorf("unexpected Nextcloud file response")
	}
	return entries[0].properties(), nil
}

type progressReader struct {
	reader      io.Reader
	total, read int64
	phase       string
	report      func(videoProgress)
	last        time.Time
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.reader.Read(b)
	p.read += int64(n)
	if time.Since(p.last) > time.Second || err == io.EOF {
		p.last = time.Now()
		p.report(videoProgress{phase: fmt.Sprintf("%s · %.0f%% (%d / %d MiB)", p.phase, 100*float64(p.read)/float64(max(1, p.total)), p.read>>20, p.total>>20)})
	}
	return n, err
}

func hashLocalFile(ctx context.Context, filename string) (string, error) {
	return hashLocalFileProgress(ctx, filename, "", nil)
}

func hashLocalFileProgress(ctx context.Context, filename, phase string, report func(videoProgress)) (string, error) {
	f, err := os.Open(filename)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var reader io.Reader = f
	if report != nil {
		info, err := f.Stat()
		if err != nil {
			return "", err
		}
		reader = &progressReader{reader: f, total: info.Size(), phase: phase, report: report}
	}
	h := sha256.New()
	buffer := make([]byte, 256*1024)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := reader.Read(buffer)
		h.Write(buffer[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (c *nextcloudClient) remoteHash(ctx context.Context, remote, phase string, report func(videoProgress)) (string, error) {
	r, err := c.request(ctx, "GET", c.files(remote), nil, nil)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	h := sha256.New()
	if _, err := io.Copy(h, &progressReader{reader: r.Body, total: r.ContentLength, phase: phase, report: report}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (c *nextcloudClient) verifyFile(ctx context.Context, remote, local, phase string, report func(videoProgress)) error {
	want, err := hashLocalFile(ctx, local)
	if err != nil {
		return err
	}
	got, err := c.remoteHash(ctx, remote, phase, report)
	if err != nil {
		return err
	}
	if !bytes.Equal([]byte(want), []byte(got)) {
		return fmt.Errorf("Nextcloud content differs from local file; wait for sync and retry")
	}
	return nil
}
