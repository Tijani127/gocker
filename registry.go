package gocker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const manifestAccept = "application/vnd.oci.image.index.v1+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.docker.distribution.manifest.v2+json"

// Platform describes the os/architecture pair of a manifest.
type Platform struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Variant      string `json:"variant,omitempty"`
}

// Descriptor is one entry of a manifest list.
type Descriptor struct {
	MediaType string    `json:"mediaType"`
	Digest    string    `json:"digest"`
	Size      int64     `json:"size"`
	Platform  *Platform `json:"platform,omitempty"`
}

// Manifest is a single-platform manifest or an index/manifest list.
type Manifest struct {
	MediaType string       `json:"mediaType"`
	Config    Descriptor   `json:"config"`
	Layers    []Descriptor `json:"layers"`
	Manifests []Descriptor `json:"manifests"`
}

type registryClient struct {
	ref   Ref
	http  *http.Client
	token string
	out   io.Writer
}

func newRegistryClient(ref Ref, out io.Writer) *registryClient {
	return &registryClient{
		ref:  ref,
		http: &http.Client{Timeout: 15 * time.Minute},
		out:  out,
	}
}

func (c *registryClient) url(path string) string {
	return "https://" + c.ref.Host() + path
}

var challengeRe = regexp.MustCompile(`([a-zA-Z]+)="([^"]*)"`)

// do sends the request, transparently solving a Bearer auth challenge once.
func (c *registryClient) do(req *http.Request) (*http.Response, error) {
	req.Header.Set("User-Agent", "gocker/0.2")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}

	challenge := resp.Header.Get("WWW-Authenticate")
	resp.Body.Close()
	if c.token != "" || challenge == "" {
		return nil, fmt.Errorf("unauthorized (challenge %q)", challenge)
	}
	if err := c.authorize(challenge); err != nil {
		return nil, err
	}
	return c.do(req.Clone(context.Background()))
}

func (c *registryClient) authorize(challenge string) error {
	params := map[string]string{}
	for _, m := range challengeRe.FindAllStringSubmatch(challenge, -1) {
		params[strings.ToLower(m[1])] = m[2]
	}

	realm := params["realm"]
	if realm == "" {
		// Basic auth or something we can't handle.
		return fmt.Errorf("unsupported auth challenge: %s", challenge)
	}

	u, err := url.Parse(realm)
	if err != nil {
		return err
	}
	q := u.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	scope := params["scope"]
	if scope == "" {
		scope = "repository:" + c.ref.Repo + ":pull"
	}
	q.Set("scope", scope)
	u.RawQuery = q.Encode()

	resp, err := c.http.Get(u.String())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("token request failed: %s", resp.Status)
	}

	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return err
	}
	c.token = tok.Token
	if c.token == "" {
		c.token = tok.AccessToken
	}
	if c.token == "" {
		return fmt.Errorf("registry returned an empty token")
	}
	return nil
}

// fetchManifest resolves an index/manifest list down to a single platform
// manifest. Linux/amd64 is preferred because that is what the Engine runs;
// Windows manifests are accepted so those images can still be pulled and
// inspected (running one is refused by the OS gate).
func (c *registryClient) fetchManifest() (*Manifest, error) {
	m, err := c.fetchManifestRef(c.ref.Tag)
	if err != nil {
		return nil, err
	}
	if len(m.Manifests) == 0 {
		return m, nil
	}

	d := pickPlatform(m.Manifests)
	if d == nil {
		return nil, fmt.Errorf("no usable image in manifest list (want linux/amd64; available: %s)", describePlatforms(m.Manifests))
	}
	return c.fetchManifestRef(d.Digest)
}

func (c *registryClient) fetchManifestRef(ref string) (*Manifest, error) {
	req, err := http.NewRequest(http.MethodGet, c.url("/v2/"+c.ref.Repo+"/manifests/"+ref), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", manifestAccept)

	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 400))
		return nil, fmt.Errorf("fetch manifest %s: %s: %s", ref, resp.Status, strings.TrimSpace(string(body)))
	}

	var m Manifest
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

// pickPlatform returns the manifest to use: linux/amd64 first, then
// windows/amd64, then any linux entry for this architecture, then any Windows
// entry.
func pickPlatform(descs []Descriptor) *Descriptor {
	rank := func(p *Platform) int {
		if p == nil {
			return 100
		}
		arch := p.Architecture
		switch {
		case p.OS == "linux" && arch == "amd64":
			return 0
		case p.OS == "windows" && arch == "amd64":
			return 1
		case p.OS == "linux" && arch == "":
			return 2
		case p.OS == "windows":
			return 3
		case p.OS == "linux":
			return 4
		}
		return 5
	}
	best := -1
	bestRank := 100
	for i := range descs {
		r := rank(descs[i].Platform)
		if r < bestRank {
			best, bestRank = i, r
		}
	}
	if best < 0 {
		return nil
	}
	return &descs[best]
}

func describePlatforms(descs []Descriptor) string {
	var parts []string
	for _, d := range descs {
		if d.Platform == nil {
			continue
		}
		p := d.Platform.OS + "/" + d.Platform.Architecture
		if d.Platform.Variant != "" {
			p += "/" + d.Platform.Variant
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return "none advertised"
	}
	return strings.Join(parts, ", ")
}

func blobPath(root, digest string) string {
	algo, hexDigest, ok := strings.Cut(digest, ":")
	if !ok {
		algo, hexDigest = "sha256", digest
	}
	return filepath.Join(root, "blobs", algo, hexDigest)
}

// downloadBlob fetches and sha256-verifies a content-addressed blob.
func (c *registryClient) downloadBlob(digest, dst string) error {
	if algo, _, _ := strings.Cut(digest, ":"); algo != "sha256" {
		return fmt.Errorf("unsupported blob digest algorithm %q", algo)
	}
	if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}

	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodGet, c.url("/v2/"+c.ref.Repo+"/blobs/"+digest), nil)
	if err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("fetch blob %s: %s", shortDigest(digest), resp.Status)
	}

	h := sha256.New()
	body := io.Reader(resp.Body)
	if c.out != nil && resp.ContentLength > 0 {
		body = &progressReader{r: resp.Body, out: c.out, label: shortDigest(digest), total: resp.ContentLength}
	}
	if _, err := io.Copy(io.MultiWriter(f, h), body); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}

	got := "sha256:" + hex.EncodeToString(h.Sum(nil))
	if got != digest {
		os.Remove(tmp)
		return fmt.Errorf("digest mismatch for %s: got %s", shortDigest(digest), shortDigest(got))
	}
	return os.Rename(tmp, dst)
}

// progressReader prints a download percentage at most every 3 seconds.
type progressReader struct {
	r       io.Reader
	out     io.Writer
	label   string
	total   int64
	read    int64
	last    time.Time
	lastPct int64
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.read += int64(n)
	now := time.Now()
	if now.Sub(p.last) >= 3*time.Second {
		p.last = now
		pct := p.read * 100 / p.total
		fmt.Fprintf(p.out, "    %s: %d%% (%s / %s)\n", p.label, pct, humanSize(p.read), humanSize(p.total))
		p.lastPct = pct
	}
	return n, err
}
