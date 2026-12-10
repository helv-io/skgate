package suggest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/helv-io/skgate/internal/timefmt"
)

// Limits on what is read and later shown to the model.
const (
	maxFile  = 48 << 10
	maxTotal = 160 << 10
)

// File is one fetched document.
type File struct{ Name, Text string }

// Context is what the model gets to see about a source.
type Context struct {
	Kind    Kind   // git, npm or pypi (resolved)
	Name    string // package name or owner/repo
	Version string // latest or requested version, when the registry says
	Files   []File
	Tree    []string // git: the repository paths (folders end in /), for the model to explore
	read    func(ctx context.Context, name string, max int) (string, bool)
}

// Summary lists the fetched files with their sizes, for logs.
func (c Context) Summary() string {
	var l []string
	for _, f := range c.Files {
		l = append(l, fmt.Sprintf("%s(%d)", f.Name, len(f.Text)))
	}
	return strings.Join(l, ",")
}

// Fetcher reads READMEs and manifests server-side. Redirects are never followed (so a token cannot be
// carried to another host) and link-local addresses are refused.
type Fetcher struct {
	Client       *http.Client
	NPM          string // registry base, default https://registry.npmjs.org
	PyPI         string // default https://pypi.org
	GitHubAPI    string // default https://api.github.com
	BitbucketAPI string // default https://api.bitbucket.org
	// GitHubToken is sent to github.com when the upstream has no token of its own (GITHUB_TOKEN). It lifts
	// the anonymous rate limit; an upstream's own token always wins.
	GitHubToken string
}

// NewFetcher returns a Fetcher with the public registries.
func NewFetcher() *Fetcher {
	d := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, addr string, _ syscall.RawConn) error {
		host, _, _ := net.SplitHostPort(addr)
		if ip := net.ParseIP(host); ip != nil && (ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()) {
			return errors.New("address not allowed")
		}
		return nil
	}}
	tr := &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 15 * time.Second, Proxy: http.ProxyFromEnvironment}
	return &Fetcher{Client: &http.Client{Transport: tr, Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		NPM: "https://registry.npmjs.org", PyPI: "https://pypi.org", GitHubAPI: "https://api.github.com", BitbucketAPI: "https://api.bitbucket.org"}
}

// get returns the status and up to max bytes. Errors never contain the request headers.
func (f *Fetcher) get(ctx context.Context, u string, hdr map[string]string, max int) (int, []byte, error) {
	st, b, _, err := f.getH(ctx, u, hdr, max)
	return st, b, err
}

// getH is get that also returns the response headers.
func (f *Fetcher) getH(ctx context.Context, u string, hdr map[string]string, max int) (int, []byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", "skgate")
	resp, err := f.Client.Do(req)
	if err != nil {
		host := ""
		if pu, e := url.Parse(u); e == nil {
			host = pu.Host
		}
		return 0, nil, nil, fmt.Errorf("cannot reach %s", host)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, int64(max)))
	return resp.StatusCode, b, resp.Header, nil
}

// Fetch reads the source. token is used for git hosts only and travels in request headers.
func (f *Fetcher) Fetch(ctx context.Context, s Source, token string) (Context, error) {
	switch s.Kind {
	case KindGit:
		return f.fetchGit(ctx, s, token)
	case KindNPM:
		return f.fetchNPM(ctx, s)
	case KindPyPI:
		return f.fetchPyPI(ctx, s)
	case KindPackage:
		c, err := f.fetchNPM(ctx, Source{Kind: KindNPM, Name: s.Name})
		if err == nil {
			return c, nil
		}
		if c2, err2 := f.fetchPyPI(ctx, Source{Kind: KindPyPI, Name: s.Name}); err2 == nil {
			return c2, nil
		}
		return Context{}, fmt.Errorf("%q was not found on npm or PyPI", s.Name)
	}
	return Context{}, errors.New("unsupported source")
}

func clip(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	return strings.ToValidUTF8(string(b), "")
}

type budget struct{ left int }

func (c *Context) add(b *budget, name string, text string) {
	if text = strings.TrimSpace(text); text == "" || b.left <= 0 {
		return
	}
	if len(text) > maxFile {
		text = text[:maxFile]
	}
	if len(text) > b.left {
		text = text[:b.left]
	}
	b.left -= len(text)
	c.Files = append(c.Files, File{Name: name, Text: strings.ToValidUTF8(text, "")})
}

func (f *Fetcher) fetchNPM(ctx context.Context, s Source) (Context, error) {
	ver := s.Version
	if ver == "" {
		ver = "latest"
	}
	name := strings.Replace(s.Name, "/", "%2F", 1)
	st, body, err := f.get(ctx, f.NPM+"/"+name+"/"+url.PathEscape(ver), map[string]string{"Accept": "application/json"}, 2<<20)
	if err != nil {
		return Context{}, err
	}
	if st != 200 {
		return Context{}, fmt.Errorf("npm: %s not found (HTTP %d)", s.Name, st)
	}
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return Context{}, errors.New("npm: unreadable response")
	}
	c := Context{Kind: KindNPM, Name: s.Name}
	c.Version, _ = m["version"].(string)
	readme, _ := m["readme"].(string)
	repo := ""
	switch r := m["repository"].(type) {
	case map[string]any:
		repo, _ = r["url"].(string)
	case string:
		repo = r
	}
	keep := map[string]any{}
	for _, k := range []string{"name", "version", "description", "bin", "main", "type", "engines", "mcpName", "repository"} {
		if v, ok := m[k]; ok {
			keep[k] = v
		}
	}
	if sc, ok := m["scripts"].(map[string]any); ok {
		ks := map[string]any{}
		for _, k := range []string{"start", "build", "prepare"} {
			if v, ok := sc[k]; ok {
				ks[k] = v
			}
		}
		keep["scripts"] = ks
	}
	mb, _ := json.MarshalIndent(keep, "", " ")
	b := &budget{maxTotal}
	c.add(b, "package.json (npm registry)", string(mb))
	if len(strings.TrimSpace(readme)) < 200 && repo != "" { // the registry often lacks a real README
		if rs, err := ParseSource(strings.TrimPrefix(strings.TrimSuffix(repo, ".git"), "git+")); err == nil && rs.Kind == KindGit {
			if gc, err := f.fetchGit(ctx, rs, ""); err == nil {
				for _, fl := range gc.Files {
					c.add(b, fl.Name, fl.Text)
				}
				return c, nil
			}
		}
	}
	c.add(b, "README (npm registry)", readme)
	return c, nil
}

func (f *Fetcher) fetchPyPI(ctx context.Context, s Source) (Context, error) {
	u := f.PyPI + "/pypi/" + url.PathEscape(s.Name)
	if s.Version != "" {
		u += "/" + url.PathEscape(s.Version)
	}
	st, body, err := f.get(ctx, u+"/json", map[string]string{"Accept": "application/json"}, 4<<20)
	if err != nil {
		return Context{}, err
	}
	if st != 200 {
		return Context{}, fmt.Errorf("PyPI: %s not found (HTTP %d)", s.Name, st)
	}
	var m struct {
		Info struct {
			Name, Version, Summary, Description string
			RequiresPython                      string            `json:"requires_python"`
			RequiresDist                        []string          `json:"requires_dist"`
			ProjectURLs                         map[string]string `json:"project_urls"`
		} `json:"info"`
	}
	if json.Unmarshal(body, &m) != nil || m.Info.Name == "" {
		return Context{}, errors.New("PyPI: unreadable response")
	}
	c := Context{Kind: KindPyPI, Name: s.Name, Version: m.Info.Version}
	meta := fmt.Sprintf("name: %s\nversion: %s\nsummary: %s\nrequires_python: %s\n", m.Info.Name, m.Info.Version, m.Info.Summary, m.Info.RequiresPython)
	for i, d := range m.Info.RequiresDist {
		if i >= 30 {
			break
		}
		meta += "requires: " + d + "\n"
	}
	b := &budget{maxTotal}
	c.add(b, "metadata (PyPI)", meta)
	c.add(b, "README (PyPI)", m.Info.Description)
	return c, nil
}

var readmeNames = []string{"README.md", "readme.md", "README.rst", "README.txt", "README"}
var manifestNames = []string{"package.json", "tsconfig.json", "deno.json", "pyproject.toml", "server.json", "smithery.yaml", "requirements.txt", "Cargo.toml", "go.mod", "Dockerfile"}

// forge describes how to read raw files from a git host.
type forge struct {
	url     func(path string) string
	headers map[string]string
	list    func(dir string) string // directory listing, to find .NET projects
	// whole is the whole-tree listing of the forge (one request, or a few pages), nil when it has none. page counts
	// from 1; the answer is parsed by parseWhole.
	whole func(page int) string
}

func (f *Fetcher) forgeFor(s Source, token string) forge {
	ref := s.Ref
	if ref == "" {
		ref = "HEAD"
	}
	full := func(p string) string {
		if s.Subdir != "" {
			return s.Subdir + "/" + p
		}
		return p
	}
	esc := func(p string) string { return strings.ReplaceAll(url.PathEscape(p), "%2F", "/") }
	switch {
	case s.Host == "github.com":
		h := map[string]string{"Accept": "application/vnd.github.raw+json"}
		if token != "" {
			h["Authorization"] = "Bearer " + token
		}
		contents := func(p string) string {
			return f.GitHubAPI + "/repos/" + s.Path + "/contents/" + esc(full(p)) + "?ref=" + url.QueryEscape(ref)
		}
		return forge{url: contents, headers: h, list: func(d string) string { return strings.Replace(contents(d), "/contents/?", "/contents?", 1) },
			whole: func(page int) string {
				if page > 1 {
					return ""
				}
				return f.GitHubAPI + "/repos/" + s.Path + "/git/trees/" + esc(ref) + "?recursive=1"
			}}
	case strings.Contains(s.Host, "gitlab"):
		h := map[string]string{}
		if token != "" {
			h["PRIVATE-TOKEN"] = token
		}
		return forge{url: func(p string) string {
			return "https://" + s.Host + "/api/v4/projects/" + url.PathEscape(s.Path) + "/repository/files/" + url.PathEscape(full(p)) + "/raw?ref=" + url.QueryEscape(ref)
		}, headers: h, list: func(d string) string {
			return "https://" + s.Host + "/api/v4/projects/" + url.PathEscape(s.Path) + "/repository/tree?path=" + url.QueryEscape(strings.TrimSuffix(full(d), "/")) + "&ref=" + url.QueryEscape(ref)
		}, whole: func(page int) string {
			return "https://" + s.Host + "/api/v4/projects/" + url.PathEscape(s.Path) + "/repository/tree?recursive=true&per_page=100&page=" + strconv.Itoa(page) + "&ref=" + url.QueryEscape(ref)
		}}
	case s.Host == "bitbucket.org":
		h := map[string]string{}
		if token != "" {
			h["Authorization"] = "Bearer " + token
		}
		src := func(p string) string {
			return f.BitbucketAPI + "/2.0/repositories/" + s.Path + "/src/" + url.PathEscape(ref) + "/" + esc(full(p))
		}
		return forge{url: src, headers: h, list: src}
	}
	h := map[string]string{}
	if token != "" {
		h["Authorization"] = "token " + token
	}
	return forge{url: func(p string) string { // Gitea, Forgejo and compatible
		return "https://" + s.Host + "/api/v1/repos/" + s.Path + "/raw/" + esc(full(p)) + "?ref=" + url.QueryEscape(ref)
	}, headers: h, list: func(d string) string {
		return "https://" + s.Host + "/api/v1/repos/" + s.Path + "/contents/" + esc(full(d)) + "?ref=" + url.QueryEscape(ref)
	}, whole: func(page int) string {
		return "https://" + s.Host + "/api/v1/repos/" + s.Path + "/git/trees/" + esc(ref) + "?recursive=true&per_page=1000&page=" + strconv.Itoa(page)
	}}
}

// errSharedTokenRefused marks a 401 for the shared GitHubToken (revoked or expired).
var errSharedTokenRefused = errors.New("the shared GitHub token was refused")

func (f *Fetcher) fetchGit(ctx context.Context, s Source, token string) (Context, error) {
	if token == "" && s.Host == "github.com" && f.GitHubToken != "" {
		c, err := f.fetchGitAs(ctx, s, f.GitHubToken, true)
		if !errors.Is(err, errSharedTokenRefused) {
			return c, err
		}
		// A bad shared token must not break public repositories: read them anonymously.
	}
	return f.fetchGitAs(ctx, s, token, false)
}

// fetchGitAs reads the repository with token; shared tells that it is the server's, not the upstream's.
func (f *Fetcher) fetchGitAs(ctx context.Context, s Source, token string, shared bool) (Context, error) {
	fg := f.forgeFor(s, token)
	c := Context{Kind: KindGit, Name: s.Path}
	b := &budget{maxTotal}
	reached, denied, status := false, false, 0
	note := func(st int) { // the strongest answer seen: a refusal beats a miss
		if st == 401 || st == 403 {
			denied = true
			if status != 401 {
				status = st
			}
		} else if st != 200 && (status == 0 || st == 404 && !denied) {
			status = st
		}
	}
	for _, n := range readmeNames {
		st, body, h, err := f.getH(ctx, fg.url(n), fg.headers, maxFile)
		if err != nil {
			return Context{}, err
		}
		if err := rateLimited(s, st, h, token != ""); err != nil {
			return Context{}, err
		}
		if st == 200 {
			reached = true
			c.add(b, n, trimReadme(clip(body, maxFile)))
			break
		}
		if st == 401 && shared {
			return Context{}, errSharedTokenRefused
		}
		note(st)
	}
	for _, n := range manifestNames {
		st, body, h, err := f.getH(ctx, fg.url(n), fg.headers, maxFile)
		if err != nil {
			return Context{}, err
		}
		if err := rateLimited(s, st, h, token != ""); err != nil {
			return Context{}, err
		}
		if st == 200 {
			reached = true
			c.add(b, n, clip(body, maxFile))
		}
		note(st)
	}
	if reached {
		f.dotnetProjects(ctx, fg, &c, b)
		c.Tree = f.tree(ctx, fg, s.Subdir)
		c.read = func(ctx context.Context, name string, max int) (string, bool) {
			st, body, err := f.get(ctx, fg.url(name), fg.headers, max)
			if err != nil || st != 200 || bytes.IndexByte(body, 0) >= 0 {
				return "", false
			}
			return string(body), true
		}
	}
	if !reached {
		own := token != "" && !shared // the upstream's own token
		// Private repositories answer 404 to strangers on GitHub and Gitea, so a miss may need a token too.
		return Context{}, &AuthError{Host: s.Host, Status: status, Refused: own, Denied: denied}
	}
	return c, nil
}

// rateLimited turns GitHub's "limit used up" 403 into a message with the time it resets (server time zone).
// Without any token the message also names GITHUB_TOKEN, which raises the limit.
func rateLimited(s Source, status int, h http.Header, hasToken bool) error {
	if s.Host != "github.com" || status != http.StatusForbidden || h.Get("X-RateLimit-Remaining") != "0" {
		return nil
	}
	msg := "GitHub rate limit reached, try again later"
	if n, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && n > 0 {
		msg = "GitHub rate limit reached, try again at " + timefmt.Minute(time.Unix(n, 0))
	}
	if !hasToken {
		msg += " or set GITHUB_TOKEN"
	}
	return errors.New(msg)
}

var (
	reImage    = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	reBadge    = regexp.MustCompile(`\[\s*(?:!\[[^\]]*\]\([^)]*\)\s*)+\]\([^)]*\)`)
	reHTMLImg  = regexp.MustCompile(`(?is)<(?:img|picture|source|svg)\b[^>]*>(?:.*?</(?:picture|svg)>)?`)
	reComment  = regexp.MustCompile(`(?s)<!--.*?-->`)
	reBlank    = regexp.MustCompile(`\n{3,}`)
	reRefImage = regexp.MustCompile(`(?m)^\[[^\]]+\]:\s*\S+\.(?:svg|png|gif|jpe?g)\S*\s*$`)
)

// maxReadme bounds the README sent to the model; the setup instructions come first in practice.
const maxReadme = 16 << 10

// trimReadme drops what only costs tokens: badges, images, HTML comments and blank runs, then caps the size.
func trimReadme(s string) string {
	s = reComment.ReplaceAllString(s, "")
	s = reBadge.ReplaceAllString(s, "")
	s = reImage.ReplaceAllString(s, "")
	s = reHTMLImg.ReplaceAllString(s, "")
	s = reRefImage.ReplaceAllString(s, "")
	s = reBlank.ReplaceAllString(strings.TrimSpace(s), "\n\n")
	if len(s) > maxReadme {
		s = strings.ToValidUTF8(s[:maxReadme], "") + "\n[README truncated]"
	}
	return s
}

// dirEntries lists file names of a directory from the usual forge shapes (GitHub, Gitea and GitLab return an
// array of objects with name; Bitbucket wraps them as values with path).
func dirEntries(b []byte) []string {
	var arr []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	if json.Unmarshal(b, &arr) == nil {
		var out []string
		for _, e := range arr {
			if e.Type == "" || e.Type == "file" || e.Type == "blob" {
				out = append(out, e.Name)
			}
		}
		return out
	}
	var bb struct {
		Values []struct {
			Path string `json:"path"`
			Type string `json:"type"`
		} `json:"values"`
	}
	if json.Unmarshal(b, &bb) == nil {
		var out []string
		for _, v := range bb.Values {
			if v.Type == "commit_file" {
				out = append(out, path.Base(v.Path))
			}
		}
		return out
	}
	return nil
}

var reSlnProject = regexp.MustCompile(`(?m)^Project\("[^"]*"\)\s*=\s*"[^"]*",\s*"([^"]+\.csproj)"`)

// dotnetProjects finds .NET projects at the repository root (a .csproj, or the .csproj files a .sln lists) and
// adds them to the documents, so the model sees the target framework and the output type.
func (f *Fetcher) dotnetProjects(ctx context.Context, fg forge, c *Context, b *budget) {
	if fg.list == nil {
		return
	}
	st, body, err := f.get(ctx, fg.list(""), fg.headers, 256<<10)
	if err != nil || st != 200 {
		return
	}
	var sln string
	var csproj []string
	for _, n := range dirEntries(body) {
		switch {
		case strings.HasSuffix(n, ".sln"):
			if sln == "" {
				sln = n
			}
		case strings.HasSuffix(n, ".csproj"):
			csproj = append(csproj, n)
		}
	}
	if sln != "" {
		if st, sb, err := f.get(ctx, fg.url(sln), fg.headers, maxFile); err == nil && st == 200 {
			for _, m := range reSlnProject.FindAllStringSubmatch(string(sb), -1) {
				p := strings.ReplaceAll(m[1], "\\", "/")
				if !strings.Contains(strings.ToLower(p), "test") {
					csproj = append(csproj, p)
				}
			}
		}
	}
	for i, p := range csproj {
		if i >= 2 {
			break
		}
		if st, pb, err := f.get(ctx, fg.url(p), fg.headers, maxFile); err == nil && st == 200 {
			c.add(b, p, clip(pb, 4<<10))
		}
	}
}

// AuthError tells that the repository could not be read and a token may help: the host asked for sign-in
// (Denied, 401/403) or hid the repository (404). Refused means the token that was sent did not work.
type AuthError struct {
	Host    string
	Status  int
	Refused bool
	Denied  bool
}

func (e *AuthError) Error() string {
	switch {
	case !e.Refused && e.Denied:
		return "the repository needs authentication: add an access token"
	case !e.Refused:
		return "no README or manifest found, private repositories need an access token"
	case e.Denied:
		return "the access token was refused by the host"
	}
	return "no README or manifest found, check the URL, ref and token"
}

// Hint is one line on the token to paste for this host.
func (e *AuthError) Hint() string {
	switch {
	case e.Host == "github.com":
		return "A GitHub token that can read this repository"
	case strings.Contains(e.Host, "gitlab"):
		return "A GitLab token that can read this repository"
	case e.Host == "bitbucket.org":
		return "A Bitbucket access token that can read this repository"
	}
	return "A token from " + e.Host + " that can read this repository"
}

// Exploration safety limits. They are generous on purpose: the model decides what is relevant, these only keep a
// suggestion from running away (huge monorepos, slow hosts).
const (
	treeEntries = 5000             // paths listed
	treeLists   = 200              // directory listings
	treeTime    = 30 * time.Second // to list the tree
)

// treeSkip are folders never listed: dependencies, build output and VCS data, never the project's own settings.
var treeSkip = map[string]bool{".git": true, "node_modules": true, "vendor": true, ".venv": true, "venv": true,
	"__pycache__": true, "dist": true, "build": true, "target": true, ".next": true, ".cache": true}

var reSecretFile = regexp.MustCompile(`(?i)(^|/)(\.env(\.[^/]*)?|[^/]*\.(pem|key|p12|pfx|jks|keystore)|id_(rsa|dsa|ecdsa|ed25519)|\.npmrc|\.pypirc|\.netrc|credentials(\.json)?|secrets?\.(ya?ml|json|toml))$`)
var reSample = regexp.MustCompile(`(?i)(example|sample|template|dist|default)`)
var reBinary = regexp.MustCompile(`(?i)\.(png|jpe?g|gif|webp|ico|svg|pdf|zip|gz|tgz|bz2|xz|7z|tar|jar|war|exe|dll|so|dylib|bin|wasm|woff2?|ttf|otf|eot|mp[34]|mov|avi|lock|db|sqlite)$`)

// Readable tells whether the model may read a file of the repository: never real env or secret files (a sample such
// as .env.example is fine) and never binaries.
func Readable(name string) bool {
	if reBinary.MatchString(name) {
		return false
	}
	if reSecretFile.MatchString(name) && !reSample.MatchString(path.Base(name)) {
		return false
	}
	return true
}

// tree lists the repository files, breadth first, within the safety limits.
func (f *Fetcher) tree(ctx context.Context, fg forge, subdir string) []string {
	ctx, cancel := context.WithTimeout(ctx, treeTime)
	defer cancel()
	if out, ok := f.wholeTree(ctx, fg, subdir); ok {
		return out
	}
	if fg.list == nil {
		return nil
	}
	var out []string
	queue, lists := []string{""}, 0
	for len(queue) > 0 && lists < treeLists && len(out) < treeEntries && ctx.Err() == nil {
		dir := queue[0]
		queue = queue[1:]
		lists++
		st, body, err := f.get(ctx, fg.list(dir), fg.headers, 1<<20)
		if err != nil || st != 200 {
			continue
		}
		files, dirs := dirEntriesAll(body)
		join := func(n string) string {
			if dir == "" {
				return n
			}
			return dir + "/" + n
		}
		for _, n := range files {
			out = append(out, join(n))
		}
		for _, d := range dirs {
			if !treeSkip[strings.ToLower(d)] {
				out = append(out, join(d)+"/")
				queue = append(queue, join(d))
			}
		}
	}
	if len(out) > treeEntries {
		out = out[:treeEntries]
	}
	return out
}

// dirEntriesAll is dirEntries with the folder names as well.
func dirEntriesAll(b []byte) (files, dirs []string) {
	var arr []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	if json.Unmarshal(b, &arr) == nil {
		for _, e := range arr {
			switch e.Type {
			case "", "file", "blob":
				files = append(files, e.Name)
			case "dir", "tree":
				dirs = append(dirs, e.Name)
			}
		}
		return
	}
	var bb struct {
		Values []struct {
			Path string `json:"path"`
			Type string `json:"type"`
		} `json:"values"`
	}
	if json.Unmarshal(b, &bb) == nil {
		for _, v := range bb.Values {
			switch v.Type {
			case "commit_file":
				files = append(files, path.Base(v.Path))
			case "commit_directory":
				dirs = append(dirs, path.Base(v.Path))
			}
		}
	}
	return
}

// wholePages bounds the pages of a paginated whole-tree listing (GitLab answers 100 entries a page).
const wholePages = treeEntries / 100

// wholeTree lists the repository in one request (GitHub, Gitea) or a few pages (GitLab), relative to subdir, with
// the same folders skipped as the walk. ok is false when the forge has no such listing, refuses it, or cut it short
// (GitHub's truncated), so the caller walks folder by folder instead.
func (f *Fetcher) wholeTree(ctx context.Context, fg forge, subdir string) (out []string, ok bool) {
	if fg.whole == nil {
		return nil, false
	}
	prefix := strings.Trim(subdir, "/")
	if prefix != "" {
		prefix += "/"
	}
	for page := 1; page <= wholePages; page++ {
		u := fg.whole(page)
		if u == "" {
			break
		}
		st, body, h, err := f.getH(ctx, u, fg.headers, 8<<20)
		if err != nil || st != 200 {
			return nil, false
		}
		entries, truncated, paged, err := parseWhole(body)
		if err != nil || (truncated && !paged) {
			return nil, false
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.path, prefix) || e.path == strings.TrimSuffix(prefix, "/") {
				continue
			}
			rel := strings.TrimPrefix(e.path, prefix)
			if skippedPath(rel) {
				continue
			}
			if e.dir {
				rel += "/"
			}
			out = append(out, rel)
			if len(out) >= treeEntries {
				return out, true
			}
		}
		more := false
		switch {
		case paged: // Gitea: truncated means another page
			more = truncated
		case h.Get("X-Next-Page") != "": // GitLab
			more = true
		}
		if !more {
			return out, true
		}
	}
	return out, true
}

type wholeEntry struct {
	path string
	dir  bool
}

// parseWhole reads a whole-tree answer: GitHub and Gitea send {tree:[{path,type}],truncated} (Gitea adds page),
// GitLab a bare array of {path,type}. paged tells that truncated means "more pages" (Gitea), not "cut off" (GitHub).
func parseWhole(b []byte) (entries []wholeEntry, truncated, paged bool, err error) {
	type item struct {
		Path string `json:"path"`
		Type string `json:"type"`
	}
	add := func(items []item) {
		for _, it := range items {
			switch it.Type {
			case "blob":
				entries = append(entries, wholeEntry{it.Path, false})
			case "tree":
				entries = append(entries, wholeEntry{it.Path, true})
			}
		}
	}
	var arr []item
	if json.Unmarshal(b, &arr) == nil {
		add(arr)
		return entries, false, false, nil
	}
	var obj struct {
		Tree      []item `json:"tree"`
		Truncated bool   `json:"truncated"`
		Page      int    `json:"page"`
	}
	if err := json.Unmarshal(b, &obj); err != nil {
		return nil, false, false, err
	}
	add(obj.Tree)
	return entries, obj.Truncated, obj.Page > 0, nil
}

// skippedPath tells whether a path lies in a folder the tree never lists (dependencies, build output, VCS data).
func skippedPath(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if treeSkip[strings.ToLower(seg)] {
			return true
		}
	}
	return false
}
