// World of Ascension server list
//
// Reads the server list from a JSON file in a GitHub repository, caches the result, and serves:
//   Public:  GET /                  HTML list of online servers
//            GET /api/servers       JSON list of online servers
//            GET /healthz
//   Admin:   GET /admin             HTML dashboard (all servers, add/delete)
//            GET /api/admin/servers full JSON incl. offline and raw upstream data
//            POST /api/admin/refresh
//            POST /admin/add | /admin/delete     (writes to the directory; needs DIRECTORY_TOKEN)
//            POST /api/admin/add (JSON or form) | /api/admin/delete (id)
//
// Admin auth: sign in on the website (/admin/login). First run: create the admin password at
// /admin/setup (only allowed from the same computer). API clients can send "Authorization: Bearer <password>".
//
// Env:
//   ADMIN_FILE      default admin.json (stores the admin password hash and, if you tick "remember", the GitHub token)
//   ADMIN_TOKEN     optional: fixed admin password from the environment (disables the first-run setup page)
//   PORT            default 8888
//   GITHUB_REPO     REQUIRED: the repository that holds the server list, as owner/name (e.g. myuser/woa-servers)
//   GITHUB_FILE     default servers.json: path of the JSON file inside the repository
//   GITHUB_BRANCH   default: the repository's default branch
//   GITHUB_TOKEN    GitHub personal access token (fine-grained, "Contents: Read and write" on that one repository). Enables Add/Delete,
//                   and is needed to read a private repository (also accepted as DIRECTORY_TOKEN / UPSTREAM_TOKEN)
//   CACHE_TTL       default 10m. There is NO background polling: the directory is only read when somebody opens the page / API and the cached
//                   list is older than this (one read at a time), after Add / Delete, or when you press "Refresh now" in /admin.
//                   0 = read once after start, then only on "Refresh now". Keeps the GitHub API request count low.
//   STALE_AFTER     default 2m  (used only if servers report a last-seen timestamp)
//   TRUST_PROXY     true behind a reverse proxy (default true on Render): the client IP for login rate limiting comes from X-Forwarded-For
//   PROBE_STATUS    default true: ask every listed game server for GET /api/status (live players, version, reachable). Set false to trust the directory only
//   PROBE_TIMEOUT   default 3s per server
//   PROBE_MIN_INTERVAL default 5s. Every page load / API call re-asks the game servers for live players (no directory read involved), at most this often
package main

import (
	"bytes"
	"encoding/base64"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ---------- config ----------

type Config struct {
	Port          string
	GitHubRepo    string
	GitHubFile    string
	GitHubBranch  string
	UpstreamToken string
	AdminToken    string
	AdminFile     string
	CacheTTL      time.Duration
	StaleAfter    time.Duration
	ProbeStatus   bool
	ProbeTimeout  time.Duration
	ProbeMinGap   time.Duration
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envDur(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
		log.Printf("invalid %s=%q, using %s", key, v, def)
	}
	return def
}

func envBool(key string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

func loadConfig() Config {
	upstream := os.Getenv("GITHUB_TOKEN")
	if upstream == "" {
		upstream = os.Getenv("DIRECTORY_TOKEN")
	}
	if upstream == "" {
		upstream = os.Getenv("UPSTREAM_TOKEN")
	}
	return Config{
		Port:          env("PORT", "8888"),
		GitHubRepo:    strings.Trim(env("GITHUB_REPO", ""), "/ "),
		GitHubFile:    strings.TrimLeft(env("GITHUB_FILE", "servers.json"), "/"),
		GitHubBranch:  env("GITHUB_BRANCH", ""),
		UpstreamToken: upstream,
		AdminToken:    os.Getenv("ADMIN_TOKEN"),
		AdminFile:     env("ADMIN_FILE", "admin.json"),
		CacheTTL:      envDur("CACHE_TTL", 10*time.Minute),
		StaleAfter:    envDur("STALE_AFTER", 2*time.Minute),
		ProbeStatus:   !strings.EqualFold(env("PROBE_STATUS", "true"), "false") && env("PROBE_STATUS", "true") != "0",
		ProbeTimeout:  envDur("PROBE_TIMEOUT", 3*time.Second),
		ProbeMinGap:   envDur("PROBE_MIN_INTERVAL", 5*time.Second),
	}
}

// ---------- model ----------

// Server is a normalized view of one directory entry. The upstream schema is
// unknown, so Raw keeps the original object and normalize() maps common field names.
type Server struct {
	ID         string
	Name       string
	Address    string
	Players    int // -1 = unknown
	MaxPlayers int // -1 = unknown
	Version    string
	Region     string
	Online     bool
	LastSeen   string
	ProbeErr   string // why the last /api/status check failed (empty when it worked or was not tried)
	Live       bool // true when the game server itself answered GET /api/status (players / version are then live, not from the directory)
	Raw        map[string]any
}

// AddressURL turns the address into a clickable http(s) link ("" if it cannot be one).
func (s Server) AddressURL() string {
	a := strings.TrimSpace(s.Address)
	if a == "" {
		return ""
	}
	low := strings.ToLower(a)
	switch {
	case strings.HasPrefix(low, "http://"), strings.HasPrefix(low, "https://"):
		return a
	case strings.Contains(a, "://"):
		return ""
	}
	if h, p, err := net.SplitHostPort(a); err == nil {
		switch p {
		case "443":
			return "https://" + h
		case "80":
			return "http://" + h
		}
	}
	return "http://" + a
}

// AddressShown is the address without scheme, path or port, for display only (links and probes still use the full Address).
func (s Server) AddressShown() string {
	a := strings.TrimSpace(s.Address)
	if i := strings.Index(a, "://"); i >= 0 {
		a = a[i+3:]
	}
	if i := strings.IndexAny(a, "/?#"); i >= 0 {
		a = a[:i]
	}
	if h, _, err := net.SplitHostPort(a); err == nil {
		return h
	}
	return a
}

func (s Server) PlayersLabel() string {
	switch {
	case s.Players < 0:
		return "—"
	case s.MaxPlayers > 0:
		return fmt.Sprintf("%d / %d", s.Players, s.MaxPlayers)
	default:
		return strconv.Itoa(s.Players)
	}
}

type publicServer struct {
	Name       string `json:"name"`
	Online     bool   `json:"online"`
	Address    string `json:"address,omitempty"`
	Players    *int   `json:"players,omitempty"`
	MaxPlayers *int   `json:"maxPlayers,omitempty"`
	Version    string `json:"version,omitempty"`
	Region     string `json:"region,omitempty"`
}

func (s Server) public() publicServer {
	p := publicServer{Name: s.Name, Online: s.Online, Address: s.Address, Version: s.Version, Region: s.Region}
	if s.Players >= 0 {
		v := s.Players
		p.Players = &v
	}
	if s.MaxPlayers >= 0 {
		v := s.MaxPlayers
		p.MaxPlayers = &v
	}
	return p
}

// ---------- normalization helpers ----------

func pick(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return ""
}

func num(v any) (int, bool) {
	switch t := v.(type) {
	case float64:
		return int(t), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(t))
		return n, err == nil
	case []any:
		return len(t), true // e.g. a list of connected players
	}
	return 0, false
}

func parseTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case string:
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if tm, err := time.Parse(layout, t); err == nil {
				return tm, true
			}
		}
	case float64:
		if t > 1e12 {
			return time.UnixMilli(int64(t)), true
		}
		if t > 0 {
			return time.Unix(int64(t), 0), true
		}
	}
	return time.Time{}, false
}

func normalize(m map[string]any, now time.Time, stale time.Duration) Server {
	s := Server{Raw: m, Players: -1, MaxPlayers: -1, Online: true}

	s.Name = str(pick(m, "name", "serverName", "server_name", "title", "hostname"))
	addr := str(pick(m, "address", "host", "ip", "url"))
	if port := str(pick(m, "port")); port != "" && addr != "" && !strings.Contains(addr, ":") {
		addr += ":" + port
	}
	s.Address = addr
	if n, ok := num(pick(m, "players", "playerCount", "player_count", "onlinePlayers", "online_players", "currentPlayers")); ok {
		s.Players = n
	}
	if n, ok := num(pick(m, "maxPlayers", "max_players", "capacity", "slots")); ok {
		s.MaxPlayers = n
	}
	s.Version = str(pick(m, "version", "gameVersion", "game_version"))
	s.Region = str(pick(m, "region", "location"))

	if s.Name == "" {
		s.Name = s.Address
	}
	if s.Name == "" {
		s.Name = "(unnamed)"
	}
	s.ID = str(pick(m, "roomId", "room_id", "RoomID", "id", "serverId", "server_id", "uuid"))
	if s.ID == "" {
		s.ID = s.Name + "|" + s.Address
	}

	seen, haveSeen := parseTime(pick(m, "lastSeen", "last_seen", "lastHeartbeat", "last_heartbeat", "heartbeat", "updatedAt", "updated_at"))
	if haveSeen {
		s.LastSeen = seen.UTC().Format(time.RFC3339)
	}

	switch v := pick(m, "online", "isOnline", "is_online").(type) {
	case bool:
		s.Online = v
	default:
		if st := strings.ToLower(str(pick(m, "status", "state"))); st != "" {
			switch st {
			case "online", "ok", "up", "running", "active", "ready":
				s.Online = true
			default:
				s.Online = false
			}
		} else if haveSeen {
			s.Online = now.Sub(seen) <= stale
		}
	}
	return s
}

// extractItems accepts [..], {"servers":[..]}, {"data":[..]}, or {"id1":{..},"id2":{..}}.
func extractItems(payload any) ([]map[string]any, error) {
	var list []any
	switch t := payload.(type) {
	case []any:
		list = t
	case map[string]any:
		found := false
		for _, k := range []string{"servers", "data", "items", "results"} {
			if arr, ok := t[k].([]any); ok {
				list, found = arr, true
				break
			}
		}
		if !found {
			for _, v := range t {
				if _, ok := v.(map[string]any); ok {
					list = append(list, v)
				}
			}
			if len(list) == 0 {
				return nil, errors.New("unrecognized response shape (no server list found)")
			}
		}
	default:
		return nil, errors.New("unrecognized response shape")
	}
	out := make([]map[string]any, 0, len(list))
	for _, it := range list {
		if m, ok := it.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// ---------- live status probe ----------

// statusReply is what a game server answers on GET /api/status (see directory.go in the game).
type statusReply struct {
	Game       string `json:"game"`
	Name       string `json:"name"`
	Version    string `json:"version"`
	Players    *int   `json:"players"`
	MaxPlayers *int   `json:"maxPlayers"`
}

// noRedirectClient never follows redirects: a listed address must not be able to bounce this server to somewhere else.
func noRedirectClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// probeServer asks one listed game server for its live status. On success the server is marked Online and Live, and
// players / max players / version come from the game itself. On failure the directory's own answer is left untouched
// (a LAN-only address is simply not reachable from here, which does not mean the server is down).
func probeServer(ctx context.Context, c *http.Client, sv *Server) {
	a := strings.TrimSpace(sv.Address)
	if a == "" {
		return
	}
	var bases []string
	if strings.Contains(a, "://") {
		if u := sv.AddressURL(); u != "" {
			bases = []string{strings.TrimRight(u, "/")}
		}
	} else {
		bases = []string{"http://" + a, "https://" + a}
		// a hosted server (https) answers on its normal port, not on the port the directory lists
		if h, _, err := net.SplitHostPort(a); err == nil {
			bases = append(bases, "http://"+h, "https://"+h)
		}
	}
	var lastErr string
	for _, base := range bases {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/status", nil)
		if err != nil {
			continue
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "woa-server-list/1.0")
		resp, err := c.Do(req)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Sprintf("%s/api/status returned HTTP %d (is the game server updated to the version with /api/status?)", base, resp.StatusCode)
			continue
		}
		var st statusReply
		if json.Unmarshal(body, &st) != nil || st.Game != "World of Ascension" {
			lastErr = base + "/api/status answered, but not like a World of Ascension server"
			continue
		}
		sv.Online, sv.Live, sv.ProbeErr = true, true, ""
		if st.Players != nil {
			sv.Players = *st.Players
		}
		if st.MaxPlayers != nil && *st.MaxPlayers > 0 {
			sv.MaxPlayers = *st.MaxPlayers
		}
		if st.Version != "" {
			sv.Version = st.Version
		}
		return
	}
	sv.ProbeErr = lastErr
	// A server on a PUBLIC address that does not answer /api/status is offline. (Without this, an entry that was never probed successfully since
	// this list server started, e.g. after a Render restart, kept the "online" default from the directory forever.) A private / LAN address
	// is not reachable from here, so that says nothing and the directory's own answer stays.
	if !isPrivateAddr(a) {
		sv.Online, sv.Live = false, false
	}
}

// isPrivateAddr: true for LAN / loopback / link-local addresses and single-label or .local names, which this list server cannot reach anyway.
func isPrivateAddr(a string) bool {
	h := a
	if i := strings.Index(h, "://"); i >= 0 {
		h = h[i+3:]
	}
	if i := strings.IndexAny(h, "/?#"); i >= 0 {
		h = h[:i]
	}
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	h = strings.Trim(strings.ToLower(h), "[]")
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
	}
	return !strings.Contains(h, ".") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".lan") || strings.HasSuffix(h, ".internal")
}

// probeAll probes every server at the same time and waits (bounded by the per-probe timeout).
func probeAll(ctx context.Context, timeout time.Duration, list []Server) {
	c := noRedirectClient(timeout)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for i := range list {
		wg.Add(1)
		sem <- struct{}{}
		go func(sv *Server) {
			defer wg.Done()
			defer func() { <-sem }()
			pctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			probeServer(pctx, c, sv)
		}(&list[i])
	}
	wg.Wait()
}

// ---------- store ----------

type Store struct {
	cfg    Config
	client *http.Client

	mu          sync.RWMutex
	servers     []Server
	lastRefresh time.Time
	refreshMu   sync.Mutex // one directory read at a time
	probeMu     sync.Mutex // one round of live-status checks at a time
	base        []Server   // the list exactly as the directory gave it (before live-status checks); every probe round starts from this
	gen         int        // changes whenever base is replaced, so an old probe round never overwrites a newer directory read
	lastProbe   time.Time
	lastTry     time.Time  // last attempt, successful or not: a failing directory is not hammered
	lastError   string
	writeToken  string
	pendAdd     map[string]pendingAdd  // roomId -> server just added; shown until the directory list contains it
	pendDel     map[string]time.Time   // roomId -> when deleted; hidden until the directory list drops it
}

func NewStore(cfg Config) *Store {
	s := &Store{
		cfg:    cfg,
		client: &http.Client{Timeout: 10 * time.Second},
		pendAdd: map[string]pendingAdd{},
		pendDel: map[string]time.Time{},
		writeToken: cfg.UpstreamToken,
	}
	return s
}

type pendingAdd struct {
	raw map[string]any
	at  time.Time
}

const pendingTTL = 3 * time.Minute

// applyPending makes a fresh Add or Delete visible at once, even while the directory still returns its old list.
func (s *Store) applyPending(items []map[string]any) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	ids := map[string]bool{}
	out := items[:0:0]
	for _, m := range items {
		id := str(pick(m, "roomId", "room_id", "RoomID", "id"))
		ids[id] = true
		if at, ok := s.pendDel[id]; ok && id != "" {
			if now.Sub(at) < pendingTTL {
				continue // deleted a moment ago, the directory may still list it
			}
			delete(s.pendDel, id)
		}
		if _, ok := s.pendAdd[id]; ok {
			delete(s.pendAdd, id) // the directory has it now
		}
		out = append(out, m)
	}
	for id, at := range s.pendDel {
		if !ids[id] || now.Sub(at) >= pendingTTL {
			delete(s.pendDel, id) // gone from the directory (or too old): stop tracking
		}
	}
	for id, pa := range s.pendAdd {
		if now.Sub(pa.at) >= pendingTTL {
			delete(s.pendAdd, id)
			continue
		}
		out = append(out, pa.raw)
	}
	return out
}

// ---------- GitHub-backed directory ----------
//
// The server list is one JSON file in a GitHub repository:  {"servers":[{"roomId":"...","name":"...","region":"...","host":"...","port":7777,"maxPlayers":50}]}
// Reads and writes go through the GitHub Contents API, so the file is versioned: every Add / Delete is a commit.

func (s *Store) ghURL() string {
	parts := strings.Split(s.cfg.GitHubFile, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "https://api.github.com/repos/" + s.cfg.GitHubRepo + "/contents/" + strings.Join(parts, "/")
}

func (s *Store) ghDo(ctx context.Context, method, rawURL string, body any, tok string) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "woa-server-list/1.0")
	req.Header.Set("Cache-Control", "no-cache")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 5<<20))
	return resp.StatusCode, data, nil
}

// readGitHub returns the server entries and the file's blob sha (needed to update it).
// A missing file is an error for reads, and an empty list for writes (allowMissing), where the first Add creates it.
func (s *Store) readGitHub(ctx context.Context, allowMissing bool) ([]map[string]any, string, error) {
	if s.cfg.GitHubRepo == "" || !strings.Contains(s.cfg.GitHubRepo, "/") {
		return nil, "", errors.New("GITHUB_REPO is not set (use owner/name, e.g. myuser/woa-servers)")
	}
	u := s.ghURL() + "?_=" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if s.cfg.GitHubBranch != "" {
		u += "&ref=" + url.QueryEscape(s.cfg.GitHubBranch)
	}
	code, data, err := s.ghDo(ctx, http.MethodGet, u, nil, s.writeTokenValue())
	if err != nil {
		return nil, "", err
	}
	switch {
	case code == http.StatusOK:
	case code == http.StatusNotFound && allowMissing:
		return nil, "", nil
	case code == http.StatusNotFound:
		return nil, "", fmt.Errorf("GitHub: %s not found in %s (create it with {\"servers\": []}; a private repository also needs GITHUB_TOKEN)", s.cfg.GitHubFile, s.cfg.GitHubRepo)
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return nil, "", fmt.Errorf("GitHub rejected the request (HTTP %d): bad token, missing permission, or rate limit. %s", code, snippet(data))
	default:
		return nil, "", fmt.Errorf("GitHub returned HTTP %d: %s", code, snippet(data))
	}
	var f struct {
		SHA      string `json:"sha"`
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, "", fmt.Errorf("GitHub: unexpected reply: %w", err)
	}
	if f.Encoding != "base64" {
		return nil, "", fmt.Errorf("GitHub: %s is not a regular file under 1 MB", s.cfg.GitHubFile)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.NewReplacer("\n", "", "\r", "").Replace(f.Content))
	if err != nil {
		return nil, "", fmt.Errorf("GitHub: bad file encoding: %w", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, f.SHA, nil
	}
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, "", fmt.Errorf("%s: invalid JSON: %w", s.cfg.GitHubFile, err)
	}
	if m, ok := payload.(map[string]any); ok && len(m) == 0 {
		return nil, f.SHA, nil
	}
	items, err := extractItems(payload)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", s.cfg.GitHubFile, err)
	}
	return items, f.SHA, nil
}

func (s *Store) Refresh(ctx context.Context) error {
	items, _, err := s.readGitHub(ctx, false)
	if err != nil {
		return s.fail(err)
	}

	items = s.applyPending(items)
	now := time.Now()
	list := make([]Server, 0, len(items))
	for _, m := range items {
		list = append(list, normalize(m, now, s.cfg.StaleAfter))
	}
	sort.SliceStable(list, func(i, j int) bool {
		return strings.ToLower(list[i].Name) < strings.ToLower(list[j].Name)
	})
	base := append([]Server(nil), list...) // directory view, before live-status checks
	if s.cfg.ProbeStatus {
		prev := s.liveSet()
		probeAll(ctx, s.cfg.ProbeTimeout, list)
		markDropped(list, prev)
	}

	s.mu.Lock()
	s.base = base
	s.gen++
	s.servers = list
	s.lastRefresh = now
	s.lastProbe = time.Now()
	s.lastError = ""
	s.mu.Unlock()
	return nil
}

// liveSet: ids of the servers that answered the last live-status check.
func (s *Store) liveSet() map[string]bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := map[string]bool{}
	for _, sv := range s.servers {
		if sv.Live && sv.ID != "" {
			m[sv.ID] = true
		}
	}
	return m
}

// markDropped: a server that answered before but does not answer now is offline, even if the (possibly old) directory data still says online.
func markDropped(list []Server, prevLive map[string]bool) {
	for i := range list {
		if !list[i].Live && list[i].ID != "" && prevLive[list[i].ID] {
			list[i].Online = false
		}
	}
}

// Reprobe asks every listed game server for its live status again (players, version, reachable) WITHOUT reading the directory:
// name, address and region stay as the directory last gave them. At most once per ProbeMinGap, and concurrent visitors share one round.
func (s *Store) Reprobe() {
	if !s.cfg.ProbeStatus {
		return
	}
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	s.mu.RLock()
	gen, last := s.gen, s.lastProbe
	base := append([]Server(nil), s.base...)
	s.mu.RUnlock()
	if len(base) == 0 || time.Since(last) < s.cfg.ProbeMinGap {
		return
	}
	prev := s.liveSet()
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.ProbeTimeout+2*time.Second)
	defer cancel()
	probeAll(ctx, s.cfg.ProbeTimeout, base)
	markDropped(base, prev)
	s.mu.Lock()
	if s.gen == gen { // the directory was not re-read meanwhile
		s.servers = base
		s.lastProbe = time.Now()
	}
	s.mu.Unlock()
}

func (s *Store) fail(err error) error {
	s.mu.Lock()
	s.lastError = err.Error()
	s.mu.Unlock()
	log.Printf("refresh failed: %v", err)
	return err
}

// EnsureFresh is called on every page load / API call: the GitHub file is read only when the cached list is older than CacheTTL,
// the game servers are asked for live players every time (at most once per ProbeMinGap).
func (s *Store) EnsureFresh() {
	s.ensureDirectory()
	s.Reprobe()
}

// ensureDirectory reads the directory only when the cached list is older than CacheTTL (0 = only when nothing was ever loaded).
// Concurrent visitors share one read, and a failed read is not retried for 30 seconds.
func (s *Store) ensureDirectory() {
	stale := func() bool {
		s.mu.RLock()
		last, tried := s.lastRefresh, s.lastTry
		s.mu.RUnlock()
		if last.IsZero() {
			return time.Since(tried) >= 30*time.Second
		}
		return s.cfg.CacheTTL > 0 && time.Since(last) >= s.cfg.CacheTTL && time.Since(tried) >= 30*time.Second
	}
	if !stale() {
		return
	}
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	if !stale() { // somebody else refreshed while we waited
		return
	}
	s.mu.Lock()
	s.lastTry = time.Now()
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = s.Refresh(ctx)
}

// Snapshot returns a copy of all servers.
func (s *Store) Snapshot() (all []Server, updated time.Time, lastErr string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	all = make([]Server, len(s.servers))
	for i, sv := range s.servers {
		all[i] = sv
	}
	updated = s.lastRefresh
	if s.lastProbe.After(updated) {
		updated = s.lastProbe
	}
	return all, updated, s.lastError
}

func (s *Store) PublicList() ([]Server, time.Time) {
	all, updated, _ := s.Snapshot()
	sort.SliceStable(all, func(i, j int) bool { return all[i].Online && !all[j].Online })
	return all, updated
}

// ---------- directory writes (add / delete) ----------

type NewServer struct {
	RoomID     string
	Name       string
	Region     string
	Host       string
	Port       int
	MaxPlayers int
}

func snippet(b []byte) string {
	t := strings.TrimSpace(string(b))
	if len(t) > 200 {
		t = t[:200] + "..."
	}
	return t
}

func (s *Store) SetWriteToken(t string) {
	s.mu.Lock()
	s.writeToken = t
	s.mu.Unlock()
}

func (s *Store) writeTokenValue() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.writeToken
}

func (s *Store) WritesEnabled() bool { return s.writeTokenValue() != "" }

// updateGitHub does read-modify-write on the list file and commits the result. It retries when somebody else committed in between.
func (s *Store) updateGitHub(ctx context.Context, message string, mutate func([]map[string]any) ([]map[string]any, error)) error {
	tok := s.writeTokenValue()
	if tok == "" {
		return errors.New("writes disabled: no GitHub token set")
	}
	for attempt := 0; attempt < 3; attempt++ {
		items, sha, err := s.readGitHub(ctx, true)
		if err != nil {
			return err
		}
		items, err = mutate(items)
		if err != nil {
			return err
		}
		if items == nil {
			items = []map[string]any{}
		}
		out, err := json.MarshalIndent(map[string]any{"servers": items}, "", "  ")
		if err != nil {
			return err
		}
		body := map[string]any{
			"message": message,
			"content": base64.StdEncoding.EncodeToString(append(out, '\n')),
		}
		if sha != "" {
			body["sha"] = sha
		}
		if s.cfg.GitHubBranch != "" {
			body["branch"] = s.cfg.GitHubBranch
		}
		code, data, err := s.ghDo(ctx, http.MethodPut, s.ghURL(), body, tok)
		if err != nil {
			return err
		}
		switch {
		case code >= 200 && code < 300:
			return nil
		case code == http.StatusConflict || code == http.StatusUnprocessableEntity:
			continue // file changed since we read it: read again and retry
		case code == http.StatusUnauthorized || code == http.StatusForbidden:
			return fmt.Errorf("GitHub rejected the token (HTTP %d): it needs Contents read and write on %s. %s", code, s.cfg.GitHubRepo, snippet(data))
		case code == http.StatusNotFound:
			return fmt.Errorf("GitHub: repository or branch not found, or the token cannot see %s (HTTP 404)", s.cfg.GitHubRepo)
		default:
			return fmt.Errorf("GitHub returned HTTP %d: %s", code, snippet(data))
		}
	}
	return errors.New("GitHub: the file kept changing while saving, try again")
}

func (s *Store) AddServer(ctx context.Context, n NewServer) error {
	body := map[string]any{
		"roomId":     n.RoomID,
		"name":       n.Name,
		"region":     n.Region,
		"host":       n.Host,
		"port":       n.Port,
		"maxPlayers": n.MaxPlayers,
	}
	err := s.updateGitHub(ctx, "Add server "+n.Name, func(items []map[string]any) ([]map[string]any, error) {
		out := items[:0:0]
		for _, m := range items {
			if str(pick(m, "roomId", "room_id", "RoomID", "id")) != n.RoomID {
				out = append(out, m) // same room id = replace
			}
		}
		return append(out, body), nil
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.pendDel, n.RoomID)
	raw := map[string]any{} // numbers as float64, exactly like JSON read from the file, so normalize() reads them the same way
	for k, v := range body {
		raw[k] = v
	}
	raw["port"], raw["maxPlayers"] = float64(n.Port), float64(n.MaxPlayers)
	s.pendAdd[n.RoomID] = pendingAdd{raw: raw, at: time.Now()}
	s.mu.Unlock()
	_ = s.Refresh(ctx)
	return nil
}

func (s *Store) DeleteServer(ctx context.Context, roomID string) error {
	err := s.updateGitHub(ctx, "Remove server "+roomID, func(items []map[string]any) ([]map[string]any, error) {
		out := items[:0:0]
		for _, m := range items {
			if str(pick(m, "roomId", "room_id", "RoomID", "id")) != roomID {
				out = append(out, m)
			}
		}
		if len(out) == len(items) {
			return nil, errors.New("that server is not in the GitHub file (already removed?)")
		}
		return out, nil
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.pendAdd, roomID)
	s.pendDel[roomID] = time.Now()
	s.mu.Unlock()
	_ = s.Refresh(ctx)
	return nil
}

// roomIDFor finds the directory room ID for a listed server's internal ID.
func (s *Store) roomIDFor(id string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sv := range s.servers {
		if sv.ID == id {
			room := str(pick(sv.Raw, "roomId", "room_id", "RoomID", "id"))
			return room, room != ""
		}
	}
	return "", false
}

// ---------- templates ----------

var authTmpl = template.Must(template.New("auth").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>WoA Admin</title>
<style>
 body{font-family:system-ui,sans-serif;max-width:380px;margin:12vh auto;padding:0 1rem;background:#0f1117;color:#e6e6e6}
 .sub{color:#8b93a7} .err{background:#3a1d1d;border:1px solid #7a2e2e;padding:.6rem;border-radius:6px}
 input{width:100%;box-sizing:border-box;margin:.35rem 0 .8rem;background:#1a1f2e;color:#e6e6e6;border:1px solid #343b52;border-radius:6px;padding:.55rem}
 button{width:100%;background:#2b5cd6;color:#fff;border:0;border-radius:6px;padding:.6rem;cursor:pointer;font-size:1rem}
</style></head><body>
<h1>World of Ascension</h1>
{{if eq .Mode "blocked"}}
<p class="err">The admin password has not been created yet.</p>
<p class="sub">For safety it can only be created from the computer running this server. Open this page there at http://localhost, or start the server with an ADMIN_TOKEN environment variable.</p>
{{else if eq .Mode "setup"}}
<h2>Create admin password</h2>
<p class="sub">First-time setup. You will use this password to sign in to the admin page.</p>
{{if .Error}}<p class="err">{{.Error}}</p>{{end}}
<form method="post" action="/admin/setup">
 <label class="sub">Password (8+ characters)</label>
 <input type="password" name="password" autocomplete="new-password" minlength="8" autofocus required>
 <label class="sub">Confirm password</label>
 <input type="password" name="confirm" autocomplete="new-password" minlength="8" required>
 <button>Create password</button>
</form>
{{else}}
<h2>Admin sign in</h2>
{{if .Error}}<p class="err">{{.Error}}</p>{{end}}
<form method="post" action="/admin/login">
 <label class="sub">Password</label>
 <input type="password" name="password" autocomplete="current-password" autofocus required>
 <button>Sign in</button>
</form>
{{end}}
</body></html>`))

var publicTmpl = template.Must(template.New("public").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>World of Ascension — Online Servers</title>
<style>
 body{font-family:system-ui,sans-serif;max-width:860px;margin:2rem auto;padding:0 1rem;background:#0f1117;color:#e6e6e6}
 h1{margin-bottom:.2rem} .sub{color:#8b93a7;margin-top:0}
 table{width:100%;border-collapse:collapse;margin-top:1rem}
 th,td{text-align:left;padding:.6rem .5rem;border-bottom:1px solid #232838}
 th{color:#8b93a7;font-weight:600;font-size:.85rem;text-transform:uppercase}
 code{background:#1a1f2e;padding:.1rem .35rem;border-radius:4px} a{color:#7aa7ff} .on{color:#5ad17a} .off{color:#e0626b} tr.down td{opacity:.6}
</style></head><body>
<h1>World of Ascension</h1>
<p class="sub">{{.OnlineCount}} online of {{len .Servers}} server{{if ne (len .Servers) 1}}s{{end}}{{if not .Updated.IsZero}} · updated {{.Updated.Format "15:04:05 MST"}}{{end}}</p>
{{if .Servers}}
<table><thead><tr><th>Server</th><th>Address</th><th>Players</th><th>Region</th><th>Version</th><th>Status</th></tr></thead><tbody>
{{range .Servers}}<tr{{if not .Online}} class="down"{{end}}><td>{{.Name}}</td><td>{{if .Address}}{{if and .Online .AddressURL}}<a href="{{.AddressURL}}" target="_blank" rel="noopener noreferrer"><code>{{.AddressShown}}</code></a>{{else}}<code>{{.AddressShown}}</code>{{end}}{{end}}</td><td>{{.PlayersLabel}}</td><td>{{.Region}}</td><td>{{.Version}}</td><td>{{if .Online}}<span class="on">&#9679; Online</span>{{else}}<span class="off">&#9679; Offline</span>{{end}}</td></tr>
{{end}}</tbody></table>
{{else}}<p>No servers are listed right now.</p>{{end}}
</body></html>`))

var adminTmpl = template.Must(template.New("admin").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>WoA Admin</title>
<style>
 body{font-family:system-ui,sans-serif;max-width:1100px;margin:2rem auto;padding:0 1rem;background:#0f1117;color:#e6e6e6}
 .sub{color:#8b93a7} .err{background:#3a1d1d;border:1px solid #7a2e2e;padding:.6rem;border-radius:6px}
 table{width:100%;border-collapse:collapse;margin-top:1rem}
 th,td{text-align:left;padding:.5rem;border-bottom:1px solid #232838;font-size:.92rem}
 th{color:#8b93a7;font-size:.8rem;text-transform:uppercase}
 .on{color:#5ad17a} .off{color:#e0626b}
 .msg{background:#1d2a3a;border:1px solid #2e4a7a;padding:.6rem;border-radius:6px}
 .add{display:flex;gap:.5rem;flex-wrap:wrap;margin-top:.6rem}
 input{background:#1a1f2e;color:#e6e6e6;border:1px solid #343b52;border-radius:6px;padding:.35rem .5rem}
 summary{cursor:pointer;margin-top:1rem}
 button{background:#232838;color:#e6e6e6;border:1px solid #343b52;border-radius:6px;padding:.25rem .6rem;cursor:pointer}
 form{display:inline;margin:0}
</style></head><body>
<h1>World of Ascension — Admin</h1>
<p class="sub">{{len .Servers}} total · {{.Online}} online{{if not .Updated.IsZero}} · refreshed {{.Updated.Format "15:04:05 MST"}}{{end}}
 <form method="post" action="/admin/refresh"><button>Refresh now</button></form>
 · <a href="/api/admin/servers" style="color:#7aa7ff">raw JSON</a> · <a href="/" style="color:#7aa7ff">public page</a>
 <form method="post" action="/admin/logout"><button>Log out</button></form></p>
{{if .Msg}}<p class="msg">{{.Msg}}</p>{{end}}
{{if .Err}}<p class="err">Last directory error: {{.Err}}</p>{{end}}
<details {{if not .WritesEnabled}}open{{end}}>
<summary>GitHub token (enables Add and Delete)</summary>
<p class="sub">{{if .WritesEnabled}}A token is set.{{else}}No token set, so Add and Delete are disabled.{{end}}</p>
<form method="post" action="/admin/token" class="add">
 <input type="password" name="token" placeholder="GitHub token (ghp_... or github_pat_...)" autocomplete="off" required>
 <label class="sub"><input type="checkbox" name="remember" value="1"> remember on this server (saved in admin.json)</label>
 <button>Save token</button>
</form>
{{if .WritesEnabled}}<form method="post" action="/admin/token/clear" style="margin-top:.5rem"><button>Remove token</button></form>{{end}}
</details>
<details {{if .WritesEnabled}}open{{end}}>
<summary>Add a server to the directory</summary>
{{if .WritesEnabled}}
<form method="post" action="/admin/add" class="add">
 <input name="roomId" placeholder="Room ID (e.g. eu-1)" required pattern="[a-z0-9\-]{1,64}" title="lowercase letters, digits and - only">
 <input name="name" placeholder="Name" required>
 <input name="region" placeholder="Region (e.g. eu)">
 <input name="host" placeholder="Host / domain (e.g. play.example.com)" required size="32">
 <input name="maxPlayers" type="number" min="0" placeholder="Max players">
 <button>Add</button>
</form>
{{else}}<p class="sub">Save a GitHub token above to enable Add and Delete.</p>{{end}}
</details>
<table><thead><tr><th>Name</th><th>Address</th><th>Players</th><th>Region</th><th>Version</th><th>Status</th><th></th></tr></thead><tbody>
{{range .Servers}}<tr>
<td>{{.Name}}</td><td>{{if .AddressURL}}<a href="{{.AddressURL}}" target="_blank" rel="noopener noreferrer" style="color:#7aa7ff">{{.AddressShown}}</a>{{else}}{{.AddressShown}}{{end}}</td><td>{{.PlayersLabel}}</td><td>{{.Region}}</td><td>{{.Version}}</td>
<td>{{if .Online}}<span class="on">online</span>{{else}}<span class="off">offline</span>{{end}}{{if .ProbeErr}} · <span class="sub" title="{{.ProbeErr}}">no live status (hover)</span>{{end}}</td>
<td>{{if $.WritesEnabled}}<form method="post" action="/admin/delete" onsubmit="return confirm('Remove this server from the GitHub list?')"><input type="hidden" name="id" value="{{.ID}}"><button>Delete</button></form>{{end}}</td>
</tr>{{end}}</tbody></table>
</body></html>`))

// ---------- http ----------

type App struct {
	cfg   Config
	store *Store
	auth  *AdminAuth
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func (a *App) handlePublicPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	a.store.EnsureFresh()
	list, updated := a.store.PublicList()
	w.Header().Set("Cache-Control", "no-cache")
	online := 0
	for _, sv := range list {
		if sv.Online {
			online++
		}
	}
	_ = publicTmpl.Execute(w, map[string]any{"Servers": list, "Updated": updated, "OnlineCount": online})
}

func (a *App) handlePublicAPI(w http.ResponseWriter, r *http.Request) {
	a.store.EnsureFresh()
	list, updated := a.store.PublicList()
	out := make([]publicServer, 0, len(list))
	online := 0
	for _, s := range list {
		out = append(out, s.public())
		if s.Online {
			online++
		}
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, http.StatusOK, map[string]any{
		"updatedAt":   updated,
		"count":       len(out),
		"onlineCount": online,
		"servers":     out,
	})
}

func hash(s string) [32]byte { return sha256.Sum256([]byte(s)) }

const (
	sessionCookie = "woa_admin"
	sessionTTL    = 12 * time.Hour
	passwordIters = 200000
)

type adminFile struct {
	Salt     string `json:"salt"`
	Hash     string `json:"hash"`
	Iters    int    `json:"iters"`
	DirToken string `json:"directoryToken,omitempty"`
}

type failState struct {
	count int
	first time.Time
	until time.Time
}

// AdminAuth holds the admin password (as a salted hash), login sessions and login rate limits.
type AdminAuth struct {
	mu       sync.Mutex
	file     string
	envToken string
	hash     string
	salt     string
	iters    int
	dirToken string
	sessions map[string]time.Time
	fails    map[string]*failState
}

func derive(pw string, salt []byte, iters int) []byte {
	h := sha256.Sum256(append(append([]byte{}, salt...), pw...))
	for i := 1; i < iters; i++ {
		h = sha256.Sum256(append(h[:], salt...))
	}
	return h[:]
}

func newAdminAuth(file, envToken string) *AdminAuth {
	a := &AdminAuth{
		file:     file,
		envToken: envToken,
		sessions: map[string]time.Time{},
		fails:    map[string]*failState{},
	}
	if file != "" {
		if b, err := os.ReadFile(file); err == nil {
			var f adminFile
			if json.Unmarshal(b, &f) == nil {
				a.hash, a.salt, a.iters, a.dirToken = f.Hash, f.Salt, f.Iters, f.DirToken
			}
		}
	}
	return a
}

func (a *AdminAuth) saveLocked() {
	if a.file == "" {
		return
	}
	b, _ := json.MarshalIndent(adminFile{Salt: a.salt, Hash: a.hash, Iters: a.iters, DirToken: a.dirToken}, "", "  ")
	if err := os.WriteFile(a.file, b, 0o600); err != nil {
		log.Printf("could not save %s: %v", a.file, err)
	}
}

func (a *AdminAuth) Configured() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.envToken != "" || a.hash != ""
}

func (a *AdminAuth) SetPassword(pw string) {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.salt = hex.EncodeToString(salt)
	a.iters = passwordIters
	a.hash = hex.EncodeToString(derive(pw, salt, a.iters))
	a.saveLocked()
}

func (a *AdminAuth) Verify(pw string) bool {
	a.mu.Lock()
	env, hx, sx, iters := a.envToken, a.hash, a.salt, a.iters
	a.mu.Unlock()
	if env != "" {
		x, y := hash(env), hash(pw)
		return subtle.ConstantTimeCompare(x[:], y[:]) == 1
	}
	if hx == "" || iters <= 0 {
		return false
	}
	salt, err1 := hex.DecodeString(sx)
	want, err2 := hex.DecodeString(hx)
	if err1 != nil || err2 != nil {
		return false
	}
	return subtle.ConstantTimeCompare(derive(pw, salt, iters), want) == 1
}

func (a *AdminAuth) DirToken() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.dirToken
}

// SetDirToken remembers the directory token on disk only when persist is true.
func (a *AdminAuth) SetDirToken(tok string, persist bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if persist {
		a.dirToken = tok
	} else {
		a.dirToken = ""
	}
	a.saveLocked()
}

func (a *AdminAuth) NewSession() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for k, exp := range a.sessions {
		if now.After(exp) {
			delete(a.sessions, k)
		}
	}
	a.sessions[id] = now.Add(sessionTTL)
	return id
}

func (a *AdminAuth) ValidSession(id string) bool {
	if id == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.sessions[id]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(a.sessions, id)
		return false
	}
	return true
}

func (a *AdminAuth) EndSession(id string) {
	a.mu.Lock()
	delete(a.sessions, id)
	a.mu.Unlock()
}

func (a *AdminAuth) Blocked(ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.fails[ip]
	return f != nil && time.Now().Before(f.until)
}

func (a *AdminAuth) Fail(ip string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	f := a.fails[ip]
	if f == nil || now.Sub(f.first) > 10*time.Minute {
		f = &failState{first: now}
		a.fails[ip] = f
	}
	f.count++
	if f.count >= 5 {
		f.until = now.Add(10 * time.Minute)
	}
}

func (a *AdminAuth) Succeed(ip string) {
	a.mu.Lock()
	delete(a.fails, ip)
	a.mu.Unlock()
}

var trustProxy bool

// remoteIP is the address of the TCP peer (behind a proxy: the proxy itself).
func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// clientIP is used for login rate limiting. Behind a proxy (TRUST_PROXY) every request comes from the proxy, so the real
// client is read from X-Forwarded-For; without it one visitor's failed logins would lock everybody out.
func clientIP(r *http.Request) string {
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first := strings.TrimSpace(strings.Split(xff, ",")[0])
			if net.ParseIP(first) != nil {
				return first
			}
		}
	}
	return remoteIP(r)
}

// isLoopback decides who may create the first admin password. It deliberately ignores X-Forwarded-For, which anyone can fake.
func isLoopback(r *http.Request) bool {
	ip := net.ParseIP(remoteIP(r))
	return ip != nil && ip.IsLoopback()
}

// sameOrigin blocks cross-site form posts.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // non-browser clients (curl) don't send Origin
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host == r.Host
}

func (a *App) startSession(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    a.auth.NewSession(),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		MaxAge:   int(sessionTTL.Seconds()),
	})
}

func (a *App) admin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authed, viaToken := false, false

		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			ip := clientIP(r)
			if a.auth.Blocked(ip) {
				http.Error(w, "too many failed attempts", http.StatusTooManyRequests)
				return
			}
			if a.auth.Verify(strings.TrimPrefix(h, "Bearer ")) {
				authed, viaToken = true, true
				a.auth.Succeed(ip)
			} else {
				a.auth.Fail(ip)
			}
		}
		if !authed {
			if c, err := r.Cookie(sessionCookie); err == nil && a.auth.ValidSession(c.Value) {
				authed = true
			}
		}
		if !authed {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if a.auth.Configured() {
				http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
			} else {
				http.Redirect(w, r, "/admin/setup", http.StatusSeeOther)
			}
			return
		}
		if r.Method == http.MethodPost && !viaToken && !sameOrigin(r) {
			http.Error(w, "cross-origin request blocked", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r)
	}
}

func (a *App) renderAuth(w http.ResponseWriter, status int, mode, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = authTmpl.Execute(w, map[string]any{"Mode": mode, "Error": errMsg})
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !a.auth.Configured() {
		http.Redirect(w, r, "/admin/setup", http.StatusSeeOther)
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.renderAuth(w, http.StatusOK, "login", "")
	case http.MethodPost:
		if !sameOrigin(r) {
			http.Error(w, "cross-origin request blocked", http.StatusForbidden)
			return
		}
		ip := clientIP(r)
		if a.auth.Blocked(ip) {
			a.renderAuth(w, http.StatusTooManyRequests, "login", "Too many failed attempts. Try again in 10 minutes.")
			return
		}
		if err := r.ParseForm(); err != nil {
			a.renderAuth(w, http.StatusBadRequest, "login", "Bad request.")
			return
		}
		if !a.auth.Verify(r.FormValue("password")) {
			a.auth.Fail(ip)
			a.renderAuth(w, http.StatusUnauthorized, "login", "Wrong password.")
			return
		}
		a.auth.Succeed(ip)
		a.startSession(w, r)
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *App) handleSetup(w http.ResponseWriter, r *http.Request) {
	if a.auth.Configured() {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return
	}
	if !isLoopback(r) {
		a.renderAuth(w, http.StatusForbidden, "blocked", "")
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.renderAuth(w, http.StatusOK, "setup", "")
	case http.MethodPost:
		if !sameOrigin(r) {
			http.Error(w, "cross-origin request blocked", http.StatusForbidden)
			return
		}
		if err := r.ParseForm(); err != nil {
			a.renderAuth(w, http.StatusBadRequest, "setup", "Bad request.")
			return
		}
		pw := r.FormValue("password")
		switch {
		case len(pw) < 8:
			a.renderAuth(w, http.StatusBadRequest, "setup", "Use at least 8 characters.")
			return
		case pw != r.FormValue("confirm"):
			a.renderAuth(w, http.StatusBadRequest, "setup", "Passwords do not match.")
			return
		}
		a.auth.SetPassword(pw)
		a.startSession(w, r)
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		a.auth.EndSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

func (a *App) handleSetToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	tok := strings.TrimSpace(r.FormValue("token"))
	if tok == "" {
		a.respond(w, r, http.StatusBadRequest, errors.New("enter a GitHub token"), "")
		return
	}
	remember := r.FormValue("remember") == "1"
	a.store.SetWriteToken(tok)
	a.auth.SetDirToken(tok, remember)
	msg := "GitHub token saved for this session. Add and Delete are enabled."
	if remember {
		msg = "GitHub token saved and remembered on this server. Add and Delete are enabled."
	}
	a.respond(w, r, 0, nil, msg)
}

func (a *App) handleClearToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	a.store.SetWriteToken("")
	a.auth.SetDirToken("", false)
	a.respond(w, r, 0, nil, "GitHub token removed. Add and Delete are disabled.")
}

func (a *App) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	a.store.EnsureFresh()
	all, updated, lastErr := a.store.Snapshot()
	online := 0
	for _, s := range all {
		if s.Online {
			online++
		}
	}
	_ = adminTmpl.Execute(w, map[string]any{
		"Servers": all, "Updated": updated, "Err": lastErr,
		"Online": online,
		"Msg": r.URL.Query().Get("msg"), "WritesEnabled": a.store.WritesEnabled(),
	})
}

func (a *App) handleAdminAPI(w http.ResponseWriter, r *http.Request) {
	a.store.EnsureFresh()
	all, updated, lastErr := a.store.Snapshot()
	type adminServer struct {
		ID         string         `json:"id"`
		Name       string         `json:"name"`
		Address    string         `json:"address"`
		Players    int            `json:"players"`
		MaxPlayers int            `json:"maxPlayers"`
		Version    string         `json:"version"`
		Region     string         `json:"region"`
		Online     bool           `json:"online"`
		Live       bool           `json:"live"`
		ProbeError string         `json:"probeError,omitempty"`
		LastSeen   string         `json:"lastSeen,omitempty"`
		Raw        map[string]any `json:"raw"`
	}
	out := make([]adminServer, 0, len(all))
	for _, s := range all {
		out = append(out, adminServer{s.ID, s.Name, s.Address, s.Players, s.MaxPlayers, s.Version, s.Region, s.Online, s.Live, s.ProbeErr, s.LastSeen, s.Raw})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"updatedAt": updated, "lastError": lastErr, "count": len(out), "servers": out,
	})
}

func (a *App) done(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (a *App) handleRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := a.store.Refresh(ctx); err != nil && strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	a.done(w, r)
}

func validRoomID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-':
		default:
			return false
		}
	}
	return true
}

// splitHostPort accepts "play.example.com", "play.example.com:8080", "https://play.example.com/" and returns host + port.
// With no port given it uses def, or 443 when def is 0 (hosted servers are https on the normal port).
func splitHostPort(h string, def int) (string, int) {
	h = strings.TrimSpace(h)
	port := def
	switch {
	case strings.HasPrefix(strings.ToLower(h), "https://"):
		h, port = h[8:], 443
	case strings.HasPrefix(strings.ToLower(h), "http://"):
		h, port = h[7:], 80
	}
	if i := strings.IndexAny(h, "/?#"); i >= 0 {
		h = h[:i]
	}
	if host, ps, err := net.SplitHostPort(h); err == nil {
		if p, e := strconv.Atoi(ps); e == nil {
			h, port = host, p
		} else {
			h, port = host, -1
		}
	}
	if port == 0 {
		port = 443
	}
	return h, port
}

func parseNewServer(r *http.Request) (NewServer, error) {
	var n NewServer
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var in struct {
			RoomID     string `json:"roomId"`
			Name       string `json:"name"`
			Region     string `json:"region"`
			Host       string `json:"host"`
			Port       int    `json:"port"`
			MaxPlayers int    `json:"maxPlayers"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
			return n, errors.New("invalid JSON body")
		}
		n = NewServer{in.RoomID, in.Name, in.Region, in.Host, in.Port, in.MaxPlayers}
	} else {
		if err := r.ParseForm(); err != nil {
			return n, err
		}
		n.RoomID = r.FormValue("roomId")
		n.Name = r.FormValue("name")
		n.Region = r.FormValue("region")
		n.Host = r.FormValue("host")
		if v := strings.TrimSpace(r.FormValue("port")); v != "" {
			p, err := strconv.Atoi(v)
			if err != nil {
				return n, errors.New("port must be a number")
			}
			n.Port = p
		}
		if v := strings.TrimSpace(r.FormValue("maxPlayers")); v != "" {
			m, err := strconv.Atoi(v)
			if err != nil {
				return n, errors.New("max players must be a number")
			}
			n.MaxPlayers = m
		}
	}
	n.RoomID = strings.TrimSpace(n.RoomID)
	n.Name = strings.TrimSpace(n.Name)
	n.Region = strings.TrimSpace(n.Region)
	n.Host = strings.TrimSpace(n.Host)

	n.RoomID = strings.ToLower(strings.TrimSpace(n.RoomID))
	n.Host, n.Port = splitHostPort(n.Host, n.Port)

	switch {
	case !validRoomID(n.RoomID):
		return n, errors.New("room ID is required (letters, digits, - _ . only, max 64 characters)")
	case n.Name == "":
		return n, errors.New("name is required")
	case n.Host == "":
		return n, errors.New("host / domain is required")
	case n.Port < 1 || n.Port > 65535:
		return n, errors.New("invalid port in the host (use host or host:port)")
	case n.MaxPlayers < 0 || n.MaxPlayers > 100000:
		return n, errors.New("max players must be between 0 and 100000")
	}
	return n, nil
}

// respond answers JSON for /api/ routes and redirects back to /admin with a message for form posts.
func (a *App) respond(w http.ResponseWriter, r *http.Request, errStatus int, err error, okMsg string) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		if err != nil {
			writeJSON(w, errStatus, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": okMsg})
		return
	}
	msg := okMsg
	if err != nil {
		msg = "Error: " + err.Error()
	}
	http.Redirect(w, r, "/admin?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (a *App) handleAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	n, err := parseNewServer(r)
	if err != nil {
		a.respond(w, r, http.StatusBadRequest, err, "")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := a.store.AddServer(ctx, n); err != nil {
		a.respond(w, r, http.StatusBadGateway, err, "")
		return
	}
	a.respond(w, r, 0, nil, "Added "+n.RoomID+" to the directory.")
}

func (a *App) handleDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	id := r.FormValue("id")
	roomID, ok := a.store.roomIDFor(id)
	if !ok {
		a.respond(w, r, http.StatusNotFound, errors.New("server not found, or it has no room ID"), "")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := a.store.DeleteServer(ctx, roomID); err != nil {
		a.respond(w, r, http.StatusBadGateway, err, "")
		return
	}
	a.respond(w, r, 0, nil, "Deleted "+roomID+" from the directory.")
}

func main() {
	cfg := loadConfig()
	trustProxy = envBool("TRUST_PROXY", os.Getenv("RENDER") != "")
	store := NewStore(cfg)
	auth := newAdminAuth(cfg.AdminFile, cfg.AdminToken)
	if store.writeTokenValue() == "" && auth.DirToken() != "" {
		store.SetWriteToken(auth.DirToken())
	}
	if os.Getenv("RENDER") != "" {
		switch {
		case cfg.AdminToken == "" && !auth.Configured():
			log.Printf("WARNING: no ADMIN_TOKEN set. On Render the first-run password page cannot be used (it only works from localhost), so /admin is unreachable. Set ADMIN_TOKEN in the service's Environment.")
		case cfg.AdminToken != "" && len(cfg.AdminToken) < 12:
			log.Printf("WARNING: ADMIN_TOKEN is short (%d chars). It is the admin password of a public website: use 16+ random characters.", len(cfg.AdminToken))
		}
	}
	if !auth.Configured() {
		log.Printf("Admin password not set yet: open http://localhost:%s/admin on this computer to create it", cfg.Port)
	}
	app := &App{cfg: cfg, store: store, auth: auth}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mux := http.NewServeMux()
	mux.HandleFunc("/", app.handlePublicPage)
	mux.HandleFunc("/api/servers", app.handlePublicAPI)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("/admin/login", app.handleLogin)
	mux.HandleFunc("/admin/setup", app.handleSetup)
	mux.HandleFunc("/admin/logout", app.admin(app.handleLogout))
	mux.HandleFunc("/admin/token", app.admin(app.handleSetToken))
	mux.HandleFunc("/admin/token/clear", app.admin(app.handleClearToken))
	mux.HandleFunc("/admin", app.admin(app.handleAdminPage))
	mux.HandleFunc("/api/admin/servers", app.admin(app.handleAdminAPI))
	mux.HandleFunc("/admin/refresh", app.admin(app.handleRefresh))
	mux.HandleFunc("/api/admin/refresh", app.admin(app.handleRefresh))
	mux.HandleFunc("/admin/add", app.admin(app.handleAdd))
	mux.HandleFunc("/api/admin/add", app.admin(app.handleAdd))
	mux.HandleFunc("/admin/delete", app.admin(app.handleDelete))
	mux.HandleFunc("/api/admin/delete", app.admin(app.handleDelete))

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("listening on :%s, directory=github:%s/%s", cfg.Port, cfg.GitHubRepo, cfg.GitHubFile)
	if cfg.GitHubRepo == "" {
		log.Printf("WARNING: GITHUB_REPO is not set (owner/name). The server list cannot be loaded until it is.")
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
