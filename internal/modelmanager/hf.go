package modelmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

var (
	repoRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}/[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	segmentRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,199}$`)
	shardRe   = regexp.MustCompile(`-(\d{5})-of-(\d{5})(\.(?i:gguf))$`)
	shaRe     = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

func validRepo(repo string) bool {
	return repoRe.MatchString(repo) && !strings.Contains(repo, "..")
}

// validRepoPath accepts a file path inside a repo: segments of safe characters.
func validRepoPath(p string) bool {
	if p == "" || len(p) > 400 || strings.Count(p, "/") > 5 {
		return false
	}
	for _, s := range strings.Split(p, "/") {
		if !segmentRe.MatchString(s) || s == "." || s == ".." || strings.HasPrefix(s, "..") {
			return false
		}
	}
	return true
}

type hfClient struct {
	base  string // https://huggingface.co
	token func() string
	http  *http.Client
}

func (c *hfClient) get(ctx context.Context, rawURL string, hdr map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "llama-swap-model-manager")
	if t := c.token(); t != "" {
		req.Header.Set("Authorization", "Bearer "+t)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	ctx, cancel := context.WithCancel(req.Context())
	timer := time.AfterFunc(60*time.Second, cancel)
	resp, err := c.http.Do(req.WithContext(ctx))
	if err != nil {
		timer.Stop()
		cancel()
		return nil, err
	}
	resp.Body = &idleBody{resp.Body, timer, cancel}
	return resp, nil
}

func (c *hfClient) getJSON(ctx context.Context, rawURL string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := c.get(ctx, rawURL, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hugging face: HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
}

type SearchResult struct {
	ID           string    `json:"id"`
	Downloads    int64     `json:"downloads"`
	Likes        int64     `json:"likes"`
	LastModified time.Time `json:"lastModified"`
}

func (c *hfClient) search(ctx context.Context, q, sortBy string) ([]SearchResult, error) {
	if sortBy != "lastModified" && sortBy != "likes" {
		sortBy = "downloads"
	}
	v := url.Values{"search": {q}, "filter": {"gguf"}, "sort": {sortBy}, "direction": {"-1"}, "limit": {"40"}}
	var out []SearchResult
	err := c.getJSON(ctx, c.base+"/api/models?"+v.Encode(), &out)
	return out, err
}

// Quant groups the files that make one loadable model: all shards of a split
// GGUF, ordered, with their total size.
type Quant struct {
	Name   string   `json:"name"`
	Files  []string `json:"files"`
	Size   int64    `json:"size"`
	MMProj bool     `json:"mmproj"`
}

type RepoInfo struct {
	Repo   string            `json:"repo"`
	SHA    string            `json:"sha"`
	Quants []Quant           `json:"quants"`
	Sizes  map[string]int64  `json:"-"`
	SHA256 map[string]string `json:"-"`
}

func (c *hfClient) repoInfo(ctx context.Context, repo string) (*RepoInfo, error) {
	if !validRepo(repo) {
		return nil, errors.New("invalid repo id")
	}
	var raw struct {
		SHA      string `json:"sha"`
		Siblings []struct {
			Name string `json:"rfilename"`
			Size int64  `json:"size"`
			LFS  *struct {
				SHA256 string `json:"sha256"`
			} `json:"lfs"`
		} `json:"siblings"`
	}
	if err := c.getJSON(ctx, c.base+"/api/models/"+repo+"?blobs=true", &raw); err != nil {
		return nil, err
	}
	if !shaRe.MatchString(raw.SHA) {
		return nil, errors.New("hugging face returned no revision")
	}
	info := &RepoInfo{Repo: repo, SHA: raw.SHA, Sizes: map[string]int64{}, SHA256: map[string]string{}}
	groups := map[string]*Quant{}
	for _, s := range raw.Siblings {
		if !strings.HasSuffix(strings.ToLower(s.Name), ".gguf") || !validRepoPath(s.Name) {
			continue
		}
		if s.Size <= 0 || s.Size > 1<<50 {
			continue
		}
		info.Sizes[s.Name] = s.Size
		if s.LFS != nil {
			info.SHA256[s.Name] = s.LFS.SHA256
		}
		key := s.Name
		split := shardRe.MatchString(key)
		if split {
			key = shardRe.ReplaceAllString(key, "$3")
		}
		label := key[:len(key)-len(".gguf")]
		if split {
			key += ":split:" + shardRe.FindStringSubmatch(s.Name)[2]
		}
		g := groups[key]
		if g == nil {
			g = &Quant{Name: label, MMProj: strings.Contains(strings.ToLower(path.Base(s.Name)), "mmproj")}
			groups[key] = g
		}
		g.Files = append(g.Files, s.Name)
		g.Size += s.Size
	}
	// Only complete file sets are listed, and only they decide whether a
	// split set needs its shard count in the name to stay distinct.
	var complete []*Quant
	families := map[string]int{}
	for _, g := range groups {
		sort.Strings(g.Files)
		if m := shardRe.FindStringSubmatch(g.Files[0]); m != nil && fmt.Sprintf("%05d", len(g.Files)) != m[2] {
			continue
		}
		expected, err := shardPaths(g.Files[0])
		if err != nil || !slices.Equal(expected, g.Files) {
			continue
		}
		complete = append(complete, g)
		families[g.Name]++
	}
	for _, g := range complete {
		if match := shardRe.FindStringSubmatch(g.Files[0]); match != nil && families[g.Name] > 1 {
			g.Name += " (split " + match[2] + ")"
		}
		info.Quants = append(info.Quants, *g)
	}
	sort.Slice(info.Quants, func(i, j int) bool {
		if info.Quants[i].MMProj != info.Quants[j].MMProj {
			return !info.Quants[i].MMProj
		}
		return info.Quants[i].Size < info.Quants[j].Size
	})
	return info, nil
}

func (c *hfClient) fileURL(repo, sha, file string) string {
	return c.base + "/" + repo + "/resolve/" + sha + "/" + file
}

// rangeReader reads a remote file sequentially with growing Range requests,
// so parsing a GGUF header downloads only the header.
type rangeReader struct {
	ctx   context.Context
	c     *hfClient
	url   string
	pos   int64
	buf   []byte
	chunk int64
	limit int64
	size  int64 // the file size the caller expects; 0 skips the check
}

func (r *rangeReader) Read(p []byte) (int, error) {
	if len(r.buf) == 0 {
		if r.pos >= r.limit {
			return 0, errors.New("GGUF header larger than read limit")
		}
		end := min(r.pos+r.chunk, r.limit) - 1
		resp, err := r.c.get(r.ctx, r.url, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", r.pos, end)})
		if err != nil {
			return 0, err
		}
		if resp.StatusCode != http.StatusPartialContent {
			resp.Body.Close()
			return 0, fmt.Errorf("range request: HTTP %d", resp.StatusCode)
		}
		r.buf, err = io.ReadAll(io.LimitReader(resp.Body, end-r.pos+1))
		resp.Body.Close()
		if err != nil {
			return 0, err
		}
		// The body must be the requested bytes; a range ending early at EOF is fine.
		var from, to, total int64
		if _, err := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &from, &to, &total); err != nil ||
			from != r.pos || to > end || to < from || int64(len(r.buf)) != to-from+1 || (r.size > 0 && total != r.size) {
			return 0, fmt.Errorf("range request: unexpected Content-Range %q", resp.Header.Get("Content-Range"))
		}
		if len(r.buf) == 0 {
			return 0, io.EOF
		}
		r.pos += int64(len(r.buf))
		if r.chunk < 16<<20 {
			r.chunk *= 2
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (c *hfClient) remoteHeader(ctx context.Context, repo, sha, file string, size int64) (*ggufHeader, error) {
	rr := &rangeReader{ctx: ctx, c: c, url: c.fileURL(repo, sha, file), chunk: 1 << 20, limit: 128 << 20, size: size}
	return parseGGUFHeader(rr, size)
}

type idleBody struct {
	io.ReadCloser
	timer  *time.Timer
	cancel context.CancelFunc
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.timer.Reset(time.Minute)
	}
	return n, err
}
func (b *idleBody) Close() error { b.timer.Stop(); b.cancel(); return b.ReadCloser.Close() }
